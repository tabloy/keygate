package service

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/tabloy/keygate/internal/model"
	"github.com/tabloy/keygate/internal/store"
	"github.com/tabloy/keygate/pkg/apperr"
)

func TestQuotaLimit(t *testing.T) {
	for _, tc := range []struct {
		value   string
		want    int64
		wantErr bool
	}{
		{"100", 100, false},
		{"0", 0, false},
		{"unlimited", 0, true},
		{"1,000", 0, true},
		{"", 0, true},
		{"-5", 0, true},
		{"-0", 0, false},
		{"+7", 7, false},
	} {
		got, err := quotaLimit(&model.Entitlement{Feature: "api_calls", Value: tc.value})
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("quotaLimit(%q) = %d, %v; want %d, error %v", tc.value, got, err, tc.want, tc.wantErr)
		}
	}
}

// Verify answers and offline tokens leave out a quota that cannot be
// read, as the entitlements check reports it off, and keep the rest.
func TestFeatureValuesLeaveOutUnreadableQuota(t *testing.T) {
	got := featureValues([]*model.Entitlement{
		{Feature: "api_calls", ValueType: "quota", Value: "unlimited"},
		{Feature: "seats", ValueType: "quota", Value: "-1"},
		{Feature: "exports", ValueType: "quota", Value: "50"},
		{Feature: "sso", ValueType: "bool", Value: "true"},
		{Feature: "tier", ValueType: "string", Value: "gold"},
	})
	if _, ok := got["seats"]; ok {
		t.Fatalf("negative quota sent: %v", got)
	}
	if _, ok := got["api_calls"]; ok {
		t.Fatalf("unreadable quota sent: %v", got)
	}
	if got["exports"] != "50" || got["sso"] != true || got["tier"] != "gold" {
		t.Fatalf("features = %v, want exports 50, sso true, tier gold", got)
	}
}

// A quota whose value is not a number (free text before v0.1.6, or a
// direct database write) must not read as unlimited. It turns off that
// feature alone: the check still answers for the license's other
// features, while recording usage against it and reading its status
// fail.
func TestUnreadableQuotaValue(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("skipping integration test: TEST_DATABASE_URL not set")
	}
	s, err := store.New(dsn)
	if err != nil {
		t.Skipf("skipping integration test: %v", err)
	}
	defer s.Close()
	if err := s.RunMigrations("../../db/migrations"); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	ctx := context.Background()
	suffix := time.Now().Format("150405.000000")

	prod := &model.Product{Name: "Bad Quota", Slug: "bad-quota-" + suffix, Type: "desktop"}
	if err := s.CreateProduct(ctx, prod); err != nil {
		t.Fatal(err)
	}
	plan := &model.Plan{ProductID: prod.ID, Name: "Base", Slug: "bad-quota-" + suffix, LicenseType: "perpetual", LicenseModel: "standard"}
	if err := s.CreatePlan(ctx, plan); err != nil {
		t.Fatal(err)
	}
	// Straight to the store, past the admin API's validation, as a value
	// saved before v0.1.6 would be.
	for _, e := range []*model.Entitlement{
		{PlanID: plan.ID, Feature: "api_calls", ValueType: "quota", Value: "unlimited", QuotaPeriod: "monthly"},
		{PlanID: plan.ID, Feature: "exports", ValueType: "quota", Value: "50", QuotaPeriod: "monthly"},
		{PlanID: plan.ID, Feature: "sso", ValueType: "bool", Value: "true"},
	} {
		if err := s.CreateEntitlement(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	key := "KG-BADQ-" + suffix
	lic := &model.License{ProductID: prod.ID, PlanID: plan.ID, Email: "bad-quota-" + suffix + "@example.com", LicenseKey: key, Status: model.StatusActive}
	if err := s.CreateLicense(ctx, lic); err != nil {
		t.Fatal(err)
	}

	es := NewEntitlementService(s, slog.Default())
	res, err := es.Check(ctx, CheckInput{LicenseKey: key})
	if err != nil {
		t.Fatalf("Check = %v, want an answer for the other features", err)
	}
	if f := res.Features["api_calls"]; f.Enabled || f.Limit != nil || f.Remaining != nil {
		t.Fatalf("api_calls = %+v, want it off with no limit or remaining", f)
	}
	if f := res.Features["exports"]; !f.Enabled || f.Limit == nil || *f.Limit != 50 {
		t.Fatalf("exports = %+v, want on with limit 50", f)
	}
	if f := res.Features["sso"]; !f.Enabled {
		t.Fatalf("sso = %+v, want on", f)
	}

	wh := NewWebhookService(s, slog.Default(), 10*time.Second, 5, false)
	us := NewUsageService(s, wh, nil, slog.Default(), 0.8)
	var ae *apperr.AppError
	if _, err := us.RecordUsage(ctx, RecordUsageInput{LicenseKey: key, Feature: "api_calls", Quantity: 1}); !errors.As(err, &ae) || ae.Status != http.StatusInternalServerError {
		t.Fatalf("RecordUsage = %v, want a 500", err)
	}
	if _, err := us.GetQuotaStatus(ctx, key, "api_calls", ""); !errors.As(err, &ae) || ae.Status != http.StatusInternalServerError {
		t.Fatalf("GetQuotaStatus = %v, want a 500", err)
	}
	// Nothing was counted against it.
	var n int
	if err := s.DB.NewRaw("SELECT count(*) FROM usage_counters WHERE license_id = ?", lic.ID).Scan(ctx, &n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("usage counters = %d, want none", n)
	}
	// The healthy quota still records.
	if _, err := us.RecordUsage(ctx, RecordUsageInput{LicenseKey: key, Feature: "exports", Quantity: 1}); err != nil {
		t.Fatalf("RecordUsage on a readable quota = %v", err)
	}
}
