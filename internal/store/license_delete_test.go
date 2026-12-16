package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/tabloy/keygate/internal/model"
	"github.com/tabloy/keygate/internal/store"
)

// A revoked license with nothing holding it back is deleted along with
// every row that points at it.
func TestDeleteLicense_RemovesEverythingReferencingIt(t *testing.T) {
	s := setupTestDB(t)
	defer s.Close()
	ctx := context.Background()

	lic := newLicenseOn(t, s, ctx, "subscription", model.StatusRevoked, nil)
	if err := s.CheckOutFloating(ctx, &model.FloatingSession{
		LicenseID: lic.ID, Identifier: "m1", ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatalf("checkout floating: %v", err)
	}

	productID, err := s.DeleteLicense(ctx, lic.ID)
	if err != nil {
		t.Fatalf("DeleteLicense: %v", err)
	}
	if productID != lic.ProductID {
		t.Fatalf("product id = %q, want %q", productID, lic.ProductID)
	}

	var exists bool
	if err := s.DB.NewRaw("SELECT EXISTS (SELECT 1 FROM licenses WHERE id = ?)", lic.ID).Scan(ctx, &exists); err != nil {
		t.Fatal(err)
	}
	if exists {
		t.Fatal("license row still exists")
	}
	for _, table := range []string{"subscriptions", "floating_sessions"} {
		var n int
		if err := s.DB.NewRaw("SELECT count(*) FROM "+table+" WHERE license_id = ?", lic.ID).Scan(ctx, &n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Errorf("%s: %d rows left referencing the deleted license", table, n)
		}
	}
}

func TestDeleteLicense_RefusesAnActiveOne(t *testing.T) {
	s := setupTestDB(t)
	defer s.Close()
	ctx := context.Background()

	lic := newLicenseOn(t, s, ctx, "subscription", model.StatusActive, nil)
	if _, err := s.DeleteLicense(ctx, lic.ID); !errors.Is(err, store.ErrLicenseNotRevoked) {
		t.Fatalf("err = %v, want ErrLicenseNotRevoked", err)
	}
	if st, _ := licenseState(t, s, ctx, lic.ID); st != model.StatusActive {
		t.Fatalf("license status changed to %q after a refused delete", st)
	}
}

func TestDeleteLicense_RefusesOneWithAPaymentLink(t *testing.T) {
	s := setupTestDB(t)
	defer s.Close()
	ctx := context.Background()

	lic := newLicenseOn(t, s, ctx, "subscription", model.StatusRevoked, nil)
	if _, err := s.DB.NewUpdate().Model((*model.License)(nil)).
		Set("stripe_customer_id = ?", "cus_123").
		Where("id = ?", lic.ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteLicense(ctx, lic.ID); !errors.Is(err, store.ErrLicenseNotDeletable) {
		t.Fatalf("err = %v, want ErrLicenseNotDeletable", err)
	}
}

func TestDeleteLicense_RefusesOneWithAPendingUpgrade(t *testing.T) {
	s := setupTestDB(t)
	defer s.Close()
	ctx := context.Background()

	lic := newLicenseOn(t, s, ctx, "subscription", model.StatusExpired, nil)
	up := &model.LicenseUpgrade{
		LicenseID: lic.ID, State: model.UpgradePending,
		StripeCheckoutSessionID: "cs_test_" + lic.ID,
	}
	if err := store.CreateLicenseUpgradeIn(ctx, s.DB, up); err != nil {
		t.Fatalf("insert pending upgrade: %v", err)
	}
	if _, err := s.DeleteLicense(ctx, lic.ID); !errors.Is(err, store.ErrLicenseNotDeletable) {
		t.Fatalf("err = %v, want ErrLicenseNotDeletable", err)
	}
}

func TestDeleteLicense_NotFound(t *testing.T) {
	s := setupTestDB(t)
	defer s.Close()
	ctx := context.Background()

	if _, err := s.DeleteLicense(ctx, "does-not-exist"); !errors.Is(err, store.ErrLicenseNotFound) {
		t.Fatalf("err = %v, want ErrLicenseNotFound", err)
	}
}

// A second delete of an already-deleted license is a clean not-found,
// not an error from assuming the row is still there.
func TestDeleteLicense_Twice(t *testing.T) {
	s := setupTestDB(t)
	defer s.Close()
	ctx := context.Background()

	lic := newLicenseOn(t, s, ctx, "subscription", model.StatusRevoked, nil)
	if _, err := s.DeleteLicense(ctx, lic.ID); err != nil {
		t.Fatalf("first delete: %v", err)
	}
	if _, err := s.DeleteLicense(ctx, lic.ID); !errors.Is(err, store.ErrLicenseNotFound) {
		t.Fatalf("second delete err = %v, want ErrLicenseNotFound", err)
	}
}
