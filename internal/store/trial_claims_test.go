package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/uptrace/bun"

	"github.com/tabloy/keygate/internal/model"
	"github.com/tabloy/keygate/internal/store"
)

// Two keyless requests for one device at once issue one trial, and the
// device's claim outlives its license.
func TestTrialClaimSurvivesConcurrentStartsAndLicenseDeletion(t *testing.T) {
	s := setupTestDB(t)
	defer s.Close()
	ctx := context.Background()
	product := &model.Product{Name: "Trial", Slug: "trial-" + time.Now().Format("150405.000000000"), Type: "desktop", DeviceTrialEnforcement: true, KeylessTrials: true}
	if err := s.CreateProduct(ctx, product); err != nil {
		t.Fatal(err)
	}
	plan := &model.Plan{
		ProductID: product.ID, Name: "Trial", Slug: "trial",
		LicenseType: "trial", LicenseModel: "standard", TrialDays: 7, MaxActivations: 1, Active: true, SelfSignup: true,
	}
	if err := s.CreatePlan(ctx, plan); err != nil {
		t.Fatal(err)
	}
	hash := store.TrialDeviceHash(product.ID, "device")

	type result struct {
		claim   *store.TrialClaim
		created bool
		err     error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	for i := 0; i < 2; i++ {
		go func() {
			<-start
			key, err := s.NewLicenseKey(ctx, product.ID)
			if err != nil {
				results <- result{err: err}
				return
			}
			claim, created, err := s.ClaimTrial(ctx, hash, &model.License{
				ProductID: product.ID, PlanID: plan.ID, LicenseKey: key, Status: "trialing",
			}, plan)
			results <- result{claim: claim, created: created, err: err}
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first.err != nil || second.err != nil {
		t.Fatalf("start trial: %v, %v", first.err, second.err)
	}
	if first.created == second.created || first.claim.ID != second.claim.ID ||
		first.claim.LicenseID == nil || second.claim.LicenseID == nil || *first.claim.LicenseID != *second.claim.LicenseID {
		t.Fatalf("expected one issuance and a shared claim: %+v, %+v", first, second)
	}
	licenseID := *first.claim.LicenseID
	var licenses int
	if err := s.DB.NewRaw("SELECT count(*) FROM licenses WHERE product_id = ?", product.ID).Scan(ctx, &licenses); err != nil || licenses != 1 {
		t.Fatalf("expected one license, got %d (%v)", licenses, err)
	}
	if _, err := s.DB.NewRaw("DELETE FROM licenses WHERE id = ?", licenseID).Exec(ctx); err != nil {
		t.Fatalf("delete trial license: %v", err)
	}
	retained, err := s.FindTrialClaim(ctx, product.ID, hash)
	if err != nil || retained.ID != first.claim.ID || retained.LicenseID != nil {
		t.Fatalf("expected retained claim with no license: %+v, %v", retained, err)
	}
}

// A NUL byte is dropped when an activation is stored, so it does not make
// another device.
func TestTrialDeviceHashIgnoresNUL(t *testing.T) {
	if store.TrialDeviceHash("p", "q\x00r") != store.TrialDeviceHash("p", "qr") {
		t.Fatal("q\\0r and qr are one device")
	}
}

func trialProduct(t *testing.T, s *store.Store) (*model.Product, *model.Plan, func(email string) *model.License) {
	t.Helper()
	ctx := context.Background()
	product := &model.Product{Name: "Trial", Slug: "tp-" + time.Now().Format("150405.000000000"), Type: "desktop"}
	if err := s.CreateProduct(ctx, product); err != nil {
		t.Fatal(err)
	}
	plan := &model.Plan{ProductID: product.ID, Name: "Trial", Slug: "trial", LicenseType: "trial", LicenseModel: "standard", TrialDays: 7, MaxActivations: 3, Active: true, SelfSignup: true}
	if err := s.CreatePlan(ctx, plan); err != nil {
		t.Fatal(err)
	}
	return product, plan, func(email string) *model.License {
		key, err := s.NewLicenseKey(ctx, product.ID)
		if err != nil {
			t.Fatal(err)
		}
		lic := &model.License{ProductID: product.ID, PlanID: plan.ID, LicenseKey: key, Status: "trialing", Email: email}
		if err := s.CreateLicense(ctx, lic); err != nil {
			t.Fatal(err)
		}
		return lic
	}
}

// A plan with keyless trials on it, in any status, does not become floating.
func TestKeylessTrialsBlockFloatingPlan(t *testing.T) {
	s := setupTestDB(t)
	defer s.Close()
	ctx := context.Background()
	product, plan, _ := trialProduct(t, s)
	if _, err := s.DB.NewRaw("UPDATE products SET device_trial_enforcement = true, keyless_trials = true WHERE id = ?", product.ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	guard := func() error {
		return s.RunInTx(ctx, func(ctx context.Context, tx bun.Tx) error { return store.GuardKeylessTrialsIn(ctx, tx, plan.ID) })
	}
	if err := guard(); err != nil {
		t.Fatalf("no keyless trial yet: %v", err)
	}
	key, err := s.NewLicenseKey(ctx, product.ID)
	if err != nil {
		t.Fatal(err)
	}
	claim, _, err := s.ClaimTrial(ctx, store.TrialDeviceHash(product.ID, "pc"), &model.License{ProductID: product.ID, PlanID: plan.ID, LicenseKey: key, Status: "trialing"}, plan)
	if err != nil {
		t.Fatal(err)
	}
	if err := guard(); !errors.Is(err, store.ErrPlanHasKeylessTrials) {
		t.Fatalf("a running keyless trial should block it: %v", err)
	}
	// Suspended or ended, it can come back (reinstated, extended): it
	// still blocks.
	if _, err := s.DB.NewRaw("UPDATE licenses SET status = 'suspended', valid_until = now() - interval '1 minute' WHERE id = ?", *claim.LicenseID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := guard(); !errors.Is(err, store.ErrPlanHasKeylessTrials) {
		t.Fatalf("a suspended or ended keyless trial should still block it: %v", err)
	}
}
