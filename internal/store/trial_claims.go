package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/uptrace/bun"

	"github.com/tabloy/keygate/internal/model"
)

var ErrTrialClaimExists = errors.New("an active trial claim already exists")
var ErrTrialUnavailable = errors.New("device trial is unavailable")

type TrialClaim struct {
	ID        string    `json:"id"`
	LicenseID *string   `json:"license_id"`
	ExpiresAt time.Time `json:"expires_at"`
}

// FindTrialClaim reads the active claim on the same database used for writes.
// A claim with a nil LicenseID still consumes the device's trial.
func (s *Store) FindTrialClaim(ctx context.Context, productID, deviceHash string) (*TrialClaim, error) {
	claim := new(TrialClaim)
	err := s.DB.NewRaw(`
		SELECT id, license_id, expires_at FROM trial_claims
		WHERE product_id = ? AND device_hash = ? AND reset_at IS NULL
	`, productID, deviceHash).Scan(ctx, claim)
	return claim, err
}

// ClaimTrial returns the active claim and whether this call issued it.
// The caller supplies a product-scoped device hash and a prepared trial
// license and activation. The license, activation, and claim commit together.
func (s *Store) ClaimTrial(ctx context.Context, deviceHash string, l *model.License, plan *model.Plan, activation *model.Activation) (*TrialClaim, bool, error) {
	if deviceHash == "" || l == nil || plan == nil || activation == nil ||
		plan.LicenseType != "trial" || plan.ID != l.PlanID ||
		plan.ProductID != l.ProductID {
		return nil, false, errors.New("invalid trial claim")
	}

	existing, err := s.FindTrialClaim(ctx, l.ProductID, deviceHash)
	if err == nil {
		return existing, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, false, err
	}

	currentPlan := *plan
	claim := &TrialClaim{ID: newID()}
	err = s.createLicenseWithSubscription(ctx, l, &currentPlan, func(ctx context.Context, tx bun.Tx) error {
		if err := ensureDeviceTrialIn(ctx, tx, &currentPlan, true); err != nil {
			return err
		}
		started, err := ledgerStamp(ctx, tx)
		if err != nil {
			return err
		}
		claim.ExpiresAt = started.Add(time.Duration(plan.TrialDays) * 24 * time.Hour)
		l.ValidFrom = started
		l.ValidUntil = &claim.ExpiresAt
		return reserveTrialIn(ctx, tx, claim, &currentPlan, deviceHash)
	}, func(ctx context.Context, tx bun.Tx) error {
		device := *activation
		device.LicenseID = l.ID
		if err := createActivationIn(ctx, tx, &device); err != nil {
			return err
		}
		return tx.NewRaw(`
			UPDATE trial_claims SET license_id = ? WHERE id = ? RETURNING id, license_id, expires_at
		`, l.ID, claim.ID).Scan(ctx, claim)
	})
	if errors.Is(err, ErrTrialClaimExists) {
		// The insert waits for the competing transaction. A new read on
		// the primary sees its committed claim, including the license link.
		existing, err := s.FindTrialClaim(ctx, l.ProductID, deviceHash)
		return existing, false, err
	}
	if err != nil {
		return nil, false, err
	}
	return claim, true, nil
}

func ensureDeviceTrialIn(ctx context.Context, tx bun.Tx, plan *model.Plan, keyless bool) error {
	var enabled bool
	var public bool
	var productType string
	err := tx.NewRaw("SELECT device_trial_enforcement, keyless_trials, type FROM products WHERE id = ? FOR SHARE", plan.ProductID).
		Scan(ctx, &enabled, &public, &productType)
	if err != nil {
		return err
	}
	// Pending email licenses already carry the enrollment policy that
	// was enabled when they were issued. A later opt-out only affects
	// new signups and keyless requests.
	if (keyless && (!enabled || !public)) || !model.ProductSupports(productType, model.CapActivations) {
		return ErrTrialUnavailable
	}
	var current model.Plan
	err = tx.NewSelect().Model(&current).Where("id = ?", plan.ID).For("SHARE").Scan(ctx)
	if err != nil {
		return err
	}
	if current.ProductID != plan.ProductID || !current.Active || current.LicenseType != "trial" ||
		current.LicenseModel == "floating" || current.TrialDays <= 0 || current.TrialDays != plan.TrialDays ||
		current.StripePriceID != "" || current.InitialUpdatesUntil(time.Now()) != nil {
		return ErrTrialUnavailable
	}
	plan.SignupDailyCap = current.SignupDailyCap
	return nil
}

func reserveTrialIn(ctx context.Context, tx bun.Tx, claim *TrialClaim, plan *model.Plan, deviceHash string) error {
	err := tx.NewRaw(`
		INSERT INTO trial_claims (id, product_id, device_hash, expires_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT (product_id, device_hash) WHERE reset_at IS NULL DO NOTHING
		RETURNING id
	`, claim.ID, plan.ProductID, deviceHash, claim.ExpiresAt).Scan(ctx, &claim.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrTrialClaimExists
	}
	if err != nil {
		return err
	}
	var count int
	err = tx.NewRaw(`
		INSERT INTO trial_daily_issuance (plan_id, day, count)
		VALUES (?, (now() AT TIME ZONE 'UTC')::date, 1)
		ON CONFLICT (plan_id, day) DO UPDATE SET count = trial_daily_issuance.count + 1
		WHERE ? = 0 OR trial_daily_issuance.count < ?
		RETURNING count
	`, plan.ID, plan.SignupDailyCap, plan.SignupDailyCap).Scan(ctx, &count)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrSignupCapReached
	}
	return err
}

// ActivatePendingTrial starts the clock only once the verified email's
// license is presented by the application with its device identifier.
func (s *Store) ActivatePendingTrial(ctx context.Context, lic *model.License, deviceHash, keyHash string, act *model.Activation) error {
	plan := *lic.Plan
	return RunInTx(ctx, s.DB, func(ctx context.Context, tx bun.Tx) error {
		if err := LockReferencedRowsIn(ctx, tx, plan.ID, plan.ProductID); err != nil {
			return err
		}
		if err := ensureDeviceTrialIn(ctx, tx, &plan, false); err != nil {
			return err
		}
		var status string
		err := tx.NewRaw("SELECT status FROM licenses WHERE id = ? AND plan_id = ? AND key_hash = ? FOR UPDATE", lic.ID, plan.ID, keyHash).Scan(ctx, &status)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrTrialUnavailable
		}
		if err != nil {
			return err
		}
		if status == model.StatusTrialing {
			var matches bool
			err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM trial_claims
				WHERE license_id = ? AND device_hash = ? AND reset_at IS NULL)`, lic.ID, deviceHash).Scan(ctx, &matches)
			if err == nil && !matches {
				return ErrTrialClaimExists
			}
			return err
		}
		if status != model.StatusTrialPending {
			return ErrTrialUnavailable
		}
		started, err := ledgerStamp(ctx, tx)
		if err != nil {
			return err
		}
		expires := started.Add(time.Duration(plan.TrialDays) * 24 * time.Hour)
		claim := &TrialClaim{ID: newID(), ExpiresAt: expires}
		if err := reserveTrialIn(ctx, tx, claim, &plan, deviceHash); err != nil {
			return err
		}
		if _, err := tx.NewRaw("UPDATE licenses SET status = ?, valid_until = ?, valid_from = ?, updated_at = ? WHERE id = ?",
			model.StatusTrialing, expires, started, started, lic.ID).Exec(ctx); err != nil {
			return err
		}
		sub := &model.Subscription{ID: newID(), LicenseID: lic.ID, PlanID: plan.ID,
			Status: model.StatusTrialing, TrialStart: &started, TrialEnd: &expires}
		if _, err := tx.NewInsert().Model(sub).Exec(ctx); err != nil {
			return err
		}
		if err := createActivationIn(ctx, tx, act); err != nil {
			return err
		}
		_, err = tx.NewRaw("UPDATE trial_claims SET license_id = ? WHERE id = ?", lic.ID, claim.ID).Exec(ctx)
		return err
	})
}

func (s *Store) TrialDeviceAllowed(ctx context.Context, licenseID, deviceHash string) (bool, error) {
	var allowed bool
	err := s.DB.NewRaw(`
		SELECT NOT EXISTS (SELECT 1 FROM trial_claims WHERE license_id = ?)
		    OR EXISTS (SELECT 1 FROM trial_claims
		               WHERE license_id = ? AND device_hash = ? AND reset_at IS NULL)
	`, licenseID, licenseID, deviceHash).Scan(ctx, &allowed)
	return allowed, err
}

func (s *Store) ResetTrialClaim(ctx context.Context, productID, claimID, adminID string) error {
	return RunInTx(ctx, s.DB, func(ctx context.Context, tx bun.Tx) error {
		var claim TrialClaim
		if err := tx.NewRaw(`UPDATE trial_claims SET reset_at = now(), reset_by = ?
			WHERE id = ? AND product_id = ? AND reset_at IS NULL
			RETURNING id, license_id, expires_at`, adminID, claimID, productID).Scan(ctx, &claim); err != nil {
			return err
		}
		if claim.LicenseID == nil {
			return nil
		}
		// Keep the old email license and its history, while allowing a
		// verified address to claim again after an explicit admin reset.
		var status string
		err := tx.NewRaw(`UPDATE licenses
			SET status = CASE WHEN status = ? THEN ? ELSE status END,
			    signup_source = CASE WHEN signup_source = ? THEN 'self_signup_reset' ELSE signup_source END,
			    updated_at = now()
			WHERE id = ? AND EXISTS (
				SELECT 1 FROM plans WHERE plans.id = licenses.plan_id AND plans.license_type = 'trial'
			) RETURNING status`, model.StatusTrialing, model.StatusRevoked, model.SignupSourceSelf, *claim.LicenseID).Scan(ctx, &status)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil || status != model.StatusRevoked {
			return err
		}
		if _, err := tx.NewDelete().Model((*model.Activation)(nil)).Where("license_id = ?", *claim.LicenseID).Exec(ctx); err != nil {
			return err
		}
		return syncSubscriptionStatus(ctx, tx, *claim.LicenseID, model.StatusRevoked)
	})
}

type TrialClaimSummary struct {
	ID        string    `json:"id"`
	LicenseID *string   `json:"license_id"`
	ExpiresAt time.Time `json:"expires_at"`
	CreatedAt time.Time `json:"created_at"`
	ResetAt   *time.Time `json:"reset_at"`
	ResetBy   *string `json:"reset_by"`
}

func (s *Store) ListTrialClaims(ctx context.Context, productID string, offset, limit int) ([]TrialClaimSummary, error) {
	claims := make([]TrialClaimSummary, 0)
	err := s.DB.NewRaw(`SELECT id, license_id, expires_at, created_at, reset_at, reset_by
		FROM trial_claims WHERE product_id = ? ORDER BY created_at DESC, id DESC
		LIMIT ? OFFSET ?`, productID, limit, offset).Scan(ctx, &claims)
	return claims, err
}
