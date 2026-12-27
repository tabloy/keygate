package service

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tabloy/keygate/internal/model"
	"github.com/tabloy/keygate/internal/store"
)

// A quota warning has only one crossing in a period. It must therefore be
// durable before RecordUsage returns: a direct SMTP attempt that fails cannot
// be recovered by later usage, because later usage starts above the threshold.
func TestQuotaWarningIsQueuedOnceAtThresholdCrossing(t *testing.T) {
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
	suffix := strings.ReplaceAll(time.Now().Format("150405.000000"), ".", "")
	product := &model.Product{Name: "Quota Mail", Slug: "quota-mail-" + suffix, Type: "desktop"}
	if err := s.CreateProduct(ctx, product); err != nil {
		t.Fatal(err)
	}
	plan := &model.Plan{ProductID: product.ID, Name: "Base", Slug: "quota-mail-" + suffix, LicenseType: "perpetual", LicenseModel: "standard"}
	if err := s.CreatePlan(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateEntitlement(ctx, &model.Entitlement{PlanID: plan.ID, Feature: "api_calls", ValueType: "quota", Value: "10", QuotaPeriod: "monthly"}); err != nil {
		t.Fatal(err)
	}
	email := "quota-mail-" + suffix + "@example.com"
	license := &model.License{ProductID: product.ID, PlanID: plan.ID, Email: email, LicenseKey: "KG-QMAIL-" + suffix, Status: model.StatusActive}
	if err := s.CreateLicense(ctx, license); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = s.DB.NewRaw("DELETE FROM email_queue WHERE to_addr = ?", email).Exec(context.Background())
	})

	emailService := NewEmailService("", "", "", "", "", slog.Default(), s)
	webhookService := NewWebhookService(s, slog.Default(), time.Second, 1, true)
	usage := NewUsageService(s, webhookService, emailService, slog.Default(), 0.8)

	if _, err := usage.RecordUsage(ctx, RecordUsageInput{LicenseKey: license.LicenseKey, Feature: "api_calls", Quantity: 8}); err != nil {
		t.Fatalf("cross threshold: %v", err)
	}
	assertQueued := func(want int) {
		t.Helper()
		var count int
		if err := s.DB.NewRaw("SELECT count(*) FROM email_queue WHERE to_addr = ? AND status = 'pending'", email).Scan(ctx, &count); err != nil {
			t.Fatal(err)
		}
		if count != want {
			t.Fatalf("pending quota warnings = %d, want %d", count, want)
		}
	}
	assertQueued(1)

	if _, err := usage.RecordUsage(ctx, RecordUsageInput{LicenseKey: license.LicenseKey, Feature: "api_calls", Quantity: 1}); err != nil {
		t.Fatalf("usage above threshold: %v", err)
	}
	assertQueued(1)
}

// A caller that gives up must not lose the warning either. RecordUsage writes
// the quota counter before it notifies, so a client that disconnects after
// that commit cancels the request context the notification would otherwise
// inherit — and the row is lost just as permanently as an SMTP failure would
// lose it, because later usage starts above the threshold and cannot recreate
// the crossing.
func TestQuotaWarningIsQueuedWhenTheCallerContextIsCancelled(t *testing.T) {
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
	suffix := strings.ReplaceAll(time.Now().Format("150405.000000"), ".", "")
	email := "quota-cancel-" + suffix + "@example.com"
	t.Cleanup(func() {
		_, _ = s.DB.NewRaw("DELETE FROM email_queue WHERE to_addr = ?", email).Exec(context.Background())
	})
	emailService := NewEmailService("", "", "", "", "", slog.Default(), s)

	gone, cancel := context.WithCancel(ctx)
	cancel()
	if err := emailService.QueueQuotaWarning(gone, email, "Quota Mail", "api_calls", 8, 10, 80); err != nil {
		t.Fatalf("queue with a cancelled context: %v", err)
	}

	var count int
	if err := s.DB.NewRaw("SELECT count(*) FROM email_queue WHERE to_addr = ? AND status = 'pending'", email).Scan(ctx, &count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("pending quota warnings = %d, want 1", count)
	}
}
