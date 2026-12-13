package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/uptrace/bun"

	"github.com/tabloy/keygate/internal/model"
)

// ErrTrialClaimExists: the device already used its trial for this
// product, on another license.
var ErrTrialClaimExists = errors.New("the device already used its trial for this product")

// ErrPlanHasKeylessTrials: a keyless trial would end up on a floating
// plan (the plan made floating, or the license moved to one). Its app
// holds no key to check out with.
var ErrPlanHasKeylessTrials = errors.New("keyless trials cannot be on a floating plan")

// GuardKeylessTrialsIn refuses, under the plan's row lock (which a
// keyless trial's issue and a license's move to the plan wait on), to
// make the plan floating while any keyless trial is on it, whatever its
// status: a suspended or ended one can be reinstated or extended.
func GuardKeylessTrialsIn(ctx context.Context, tx bun.Tx, planID string) error {
	if err := LockPlanIn(ctx, tx, planID); err != nil {
		return err
	}
	var any bool
	if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM licenses WHERE plan_id = ? AND signup_source = ?)`,
		planID, model.SignupSourceKeyless).Scan(ctx, &any); err != nil {
		return err
	}
	if any {
		return ErrPlanHasKeylessTrials
	}
	return nil
}

// ErrTrialUnavailable: the product or plan does not offer the trial.
var ErrTrialUnavailable = errors.New("device trial is unavailable")

// TrialClaim is a device's use of its one trial of a product. It outlives
// the license (license_id becomes NULL when that is deleted), so deleting
// or converting a trial does not hand the device a new one; only an
// admin reset does.
type TrialClaim struct {
	ID        string  `json:"id"`
	LicenseID *string `json:"license_id"`
}

// TrialDeviceHash is how a device is kept in the trial ledger: a hash of
// the product and the activation identifier, so the ledger does not keep
// raw identifiers after the license and its activations are gone.
func TrialDeviceHash(productID, identifier string) string {
	// As stored: NUL bytes are dropped when an activation is written.
	identifier = strings.ReplaceAll(identifier, "\x00", "")
	sum := sha256.Sum256([]byte("keygate/trial-device/v1:" + strconv.Itoa(len(productID)) + ":" + productID + identifier))
	return hex.EncodeToString(sum[:])
}

// FindTrialClaim returns the device's current claim on the product.
func (s *Store) FindTrialClaim(ctx context.Context, productID, deviceHash string) (*TrialClaim, error) {
	claim := new(TrialClaim)
	err := s.DB.NewRaw(`
		SELECT id, license_id FROM trial_claims
		WHERE product_id = ? AND device_hash = ? AND reset_at IS NULL
	`, productID, deviceHash).Scan(ctx, claim)
	return claim, err
}

// claimTrialDeviceIn records the device in the trial ledger when it
// starts using licenseID, a free trial license of a product that allows
// one trial per device: on the transaction of an activation (see
// activateWithinLimit) or of a floating checkout (see checkOutFloating).
// A trial Stripe bills (a card taken up front, so the license has a
// subscription) is a purchase and takes nothing. A device whose trial went to another license is refused with
// ErrTrialClaimExists; the license that holds the claim may use the
// device again.
func claimTrialDeviceIn(ctx context.Context, tx bun.Tx, licenseID, identifier string) error {
	var row struct {
		ProductID string `bun:"product_id"`
		Enforced  bool   `bun:"enforced"`
		Trial     bool   `bun:"trial"`
	}
	err := tx.NewRaw(`
		SELECT l.product_id, p.device_trial_enforcement AS enforced,
		       COALESCE(pl.license_type = 'trial', false)
		           AND COALESCE(l.stripe_subscription_id, '') = '' AS trial
		FROM licenses l
		JOIN products p ON p.id = l.product_id
		LEFT JOIN plans pl ON pl.id = l.plan_id
		WHERE l.id = ?`, licenseID).Scan(ctx, &row)
	if err != nil || !row.Enforced || !row.Trial {
		return err
	}
	return claimDeviceIn(ctx, tx, row.ProductID, TrialDeviceHash(row.ProductID, identifier), licenseID)
}

// claimDeviceIn gives the device's trial to licenseID, or confirms that
// licenseID already holds it.
func claimDeviceIn(ctx context.Context, tx bun.Tx, productID, deviceHash, licenseID string) error {
	var id string
	err := tx.NewRaw(`
		INSERT INTO trial_claims (id, product_id, device_hash, license_id)
		VALUES (?, ?, ?, ?)
		ON CONFLICT (product_id, device_hash) WHERE reset_at IS NULL DO NOTHING
		RETURNING id`, newID(), productID, deviceHash, licenseID).Scan(ctx, &id)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// Taken: a new statement sees the committed claim it waited for.
	var holder sql.NullString
	err = tx.NewRaw(`SELECT license_id FROM trial_claims
		WHERE product_id = ? AND device_hash = ? AND reset_at IS NULL`, productID, deviceHash).Scan(ctx, &holder)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrTrialClaimExists // reset between the two statements: the next request succeeds
	}
	if err != nil {
		return err
	}
	if !holder.Valid || holder.String != licenseID {
		return ErrTrialClaimExists
	}
	return nil
}

// ClaimTrial issues a keyless trial: the license and the device's claim
// commit together. The caller then activates the license on the device
// (LicenseService.Activate), which sends what any activation sends; if
// that fails, the next request for the device activates it. When the
// device already has a claim, nothing is written and that claim is
// returned with created false.
func (s *Store) ClaimTrial(ctx context.Context, deviceHash string, l *model.License, plan *model.Plan) (*TrialClaim, bool, error) {
	if deviceHash == "" || l == nil || plan == nil ||
		plan.LicenseType != "trial" || plan.ID != l.PlanID || plan.ProductID != l.ProductID {
		return nil, false, errors.New("invalid trial claim")
	}
	now := time.Now()
	until := now.Add(time.Duration(plan.TrialDays) * 24 * time.Hour)
	l.ValidFrom, l.ValidUntil = now, &until
	l.SignupSource = model.SignupSourceKeyless
	// Pinned the same way CreateSelfSignupLicense pins it: an admin
	// moving this trial to another plan later (ChangeLicensePlan) must
	// not move which plan's signup_daily_cap it already spent.
	l.SignupPlanID = l.PlanID
	currentPlan := *plan
	err := s.createLicenseWithSubscription(ctx, l, &currentPlan, func(ctx context.Context, tx bun.Tx) error {
		return ensureKeylessTrialIn(ctx, tx, &currentPlan)
	}, func(ctx context.Context, tx bun.Tx) error {
		return claimDeviceIn(ctx, tx, l.ProductID, deviceHash, l.ID)
	})
	if errors.Is(err, ErrTrialClaimExists) {
		// Another request for the same device won; return its claim.
		existing, err := s.FindTrialClaim(ctx, l.ProductID, deviceHash)
		return existing, false, err
	}
	if err != nil {
		return nil, false, err
	}
	claim, err := s.FindTrialClaim(ctx, l.ProductID, deviceHash)
	return claim, err == nil, err
}

// ensureKeylessTrialIn checks, under share locks, that the product still
// offers keyless trials and the plan is still a free trial plan, so a
// settings change racing a request is honoured. A keyless trial plan is
// also a self sign-up plan (KeylessTrialPlan requires SelfSignup), so it
// also enforces the plan's signup_daily_cap: without this, a keyless
// trial would be unlimited and would skip the cap a self sign-up on the
// same plan is held to.
func ensureKeylessTrialIn(ctx context.Context, tx bun.Tx, plan *model.Plan) error {
	var enforced, keyless bool
	var productType string
	err := tx.NewRaw("SELECT device_trial_enforcement, keyless_trials, type FROM products WHERE id = ? FOR SHARE", plan.ProductID).
		Scan(ctx, &enforced, &keyless, &productType)
	if err != nil {
		return err
	}
	if !enforced || !keyless || !model.ProductSupports(productType, model.CapActivations) {
		return ErrTrialUnavailable
	}
	// Claims on the product's self sign-up plans queue here too, so the
	// count below sees every self sign-up and keyless trial claim that
	// committed before this one, and this one spends the same budget
	// they do.
	if _, err := tx.NewRaw("SELECT pg_advisory_xact_lock(hashtext(?))", "self_signup:"+plan.ProductID).Exec(ctx); err != nil {
		return err
	}
	var current model.Plan
	if err := tx.NewSelect().Model(&current).Where("id = ?", plan.ID).For("SHARE").Scan(ctx); err != nil {
		return err
	}
	if !KeylessTrialPlan(&current) || current.ProductID != plan.ProductID {
		return ErrTrialUnavailable
	}
	if current.SignupDailyCap > 0 {
		n, err := countPlanSignupsToday(ctx, tx, current.ID)
		if err != nil {
			return err
		}
		if n >= current.SignupDailyCap {
			return ErrSignupCapReached
		}
	}
	return nil
}

// KeylessTrialPlan reports whether plan can be handed out without an
// account: an active, free, standard trial plan for at least one device,
// offered to the public (self sign-up on), with no update period and no
// fallback plan. A keyless trial ends when it ends: its holder has no key
// to go on using a fallback plan with.
func KeylessTrialPlan(plan *model.Plan) bool {
	return plan.Active && plan.SelfSignup && plan.LicenseType == "trial" && plan.LicenseModel != "floating" &&
		plan.TrialDays > 0 && plan.MaxActivations > 0 && plan.StripePriceID == "" &&
		plan.TrialFallbackPlanID == "" && plan.InitialUpdatesUntil(time.Now()) == nil
}

// ResetTrialClaim frees the device's trial so it can start another one.
// The license that held it is left as it is (it runs out on its own, or
// an admin revokes it).
func (s *Store) ResetTrialClaim(ctx context.Context, productID, claimID, adminID string) error {
	res, err := s.DB.NewRaw(`UPDATE trial_claims SET reset_at = now(), reset_by = ?
		WHERE id = ? AND product_id = ? AND reset_at IS NULL`, adminID, claimID, productID).Exec(ctx)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

type TrialClaimSummary struct {
	ID        string     `json:"id"`
	LicenseID *string    `json:"license_id"`
	CreatedAt time.Time  `json:"created_at"`
	ResetAt   *time.Time `json:"reset_at"`
	ResetBy   *string    `json:"reset_by"`
}

// ListTrialClaims lists the product's trial history, newest first, and
// how many there are; with deviceHash (TrialDeviceHash of an identifier)
// only that device's.
func (s *Store) ListTrialClaims(ctx context.Context, productID, deviceHash string, p Page) ([]TrialClaimSummary, int, error) {
	const where = `product_id = ? AND (? = '' OR device_hash = ?)`
	var total int
	if err := s.DB.NewRaw(`SELECT count(*) FROM trial_claims WHERE `+where,
		productID, deviceHash, deviceHash).Scan(ctx, &total); err != nil {
		return nil, 0, err
	}
	claims := make([]TrialClaimSummary, 0)
	err := s.DB.NewRaw(`SELECT id, license_id, created_at, reset_at, reset_by
		FROM trial_claims WHERE `+where+`
		ORDER BY created_at DESC, id DESC
		LIMIT ? OFFSET ?`, productID, deviceHash, deviceHash, p.Limit, p.Offset).Scan(ctx, &claims)
	return claims, total, err
}

// ProductsWithTrialClaims reports which of the products have a trial
// history.
func (s *Store) ProductsWithTrialClaims(ctx context.Context, productIDs []string) (map[string]bool, error) {
	out := make(map[string]bool, len(productIDs))
	if len(productIDs) == 0 {
		return out, nil
	}
	var ids []string
	if err := s.DB.NewRaw(`SELECT DISTINCT product_id FROM trial_claims WHERE product_id IN (?)`,
		bun.In(productIDs)).Scan(ctx, &ids); err != nil {
		return nil, err
	}
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}
