package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/tabloy/keygate/internal/model"
	"github.com/tabloy/keygate/internal/store"
)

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
		LicenseType: "trial", LicenseModel: "standard", TrialDays: 7, MaxActivations: 1, Active: true, SignupDailyCap: 1,
	}
	if err := s.CreatePlan(ctx, plan); err != nil {
		t.Fatal(err)
	}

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
			expires := time.Now().Add(7 * 24 * time.Hour)
			key, err := s.NewLicenseKey(ctx, product.ID)
			if err != nil {
				results <- result{err: err}
				return
			}
			claim, created, err := s.ClaimTrial(ctx, "device-hash", &model.License{
				ProductID: product.ID, PlanID: plan.ID, LicenseKey: key,
				Status: "trialing", ValidUntil: &expires,
			}, plan, &model.Activation{Identifier: "device", IdentifierType: "device"})
			results <- result{claim: claim, created: created, err: err}
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first.err != nil || second.err != nil {
		t.Fatalf("start trial: %v, %v", first.err, second.err)
	}
	if first.created == second.created || first.claim.ID != second.claim.ID ||
		!first.claim.ExpiresAt.Equal(second.claim.ExpiresAt) {
		t.Fatalf("expected one issuance and a shared claim: %+v, %+v", first, second)
	}
	if first.claim.LicenseID == nil || second.claim.LicenseID == nil ||
		*first.claim.LicenseID != *second.claim.LicenseID {
		t.Fatal("both calls should return the same license")
	}
	licenseID := *first.claim.LicenseID
	if _, err := s.FindActivation(ctx, licenseID, "device"); err != nil {
		t.Fatalf("trial activation: %v", err)
	}
	if _, err := s.DB.NewRaw("DELETE FROM licenses WHERE id = ?", licenseID).Exec(ctx); err != nil {
		t.Fatalf("delete trial license: %v", err)
	}
	retained, err := s.FindTrialClaim(ctx, product.ID, "device-hash")
	if err != nil || retained.ID != first.claim.ID || retained.LicenseID != nil {
		t.Fatalf("expected retained claim with no license: %+v, %v", retained, err)
	}
}
