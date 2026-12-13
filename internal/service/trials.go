package service

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/tabloy/keygate/internal/model"
	"github.com/tabloy/keygate/internal/store"
	"github.com/tabloy/keygate/pkg/apperr"
)

func trialUnavailable() *apperr.AppError {
	return apperr.New(403, "TRIAL_UNAVAILABLE", "trial is not available")
}

func trialAlreadyUsed() *apperr.AppError {
	return apperr.New(409, "TRIAL_ALREADY_USED", "the device has already used its trial for this product")
}

func trialCapReached() *apperr.AppError {
	return apperr.New(429, "SIGNUP_LIMIT_REACHED",
		"this plan has taken all the sign-ups it accepts today; try again tomorrow")
}

func trialError(err error) error {
	switch {
	case errors.Is(err, store.ErrTrialClaimExists):
		return trialAlreadyUsed()
	case errors.Is(err, store.ErrSignupCapReached):
		return trialCapReached()
	case errors.Is(err, store.ErrTrialUnavailable), errors.Is(err, store.ErrPlanChanged), errors.Is(err, sql.ErrNoRows):
		return trialUnavailable()
	default:
		return apperr.Internal(err)
	}
}

// StartTrial starts a keyless trial of plan on the device, or, when the
// device already has one, returns it again (same license, same end
// date). A device whose trial is over, or went to a license with an
// owner, gets TRIAL_ALREADY_USED: an anonymous request never recovers
// someone's licence.
func (s *LicenseService) StartTrial(ctx context.Context, planID, identifier, ip string) (*ActivateResult, error) {
	plan, err := s.store.FindPlanByID(ctx, planID)
	if err != nil {
		return nil, trialError(err)
	}
	product, err := s.store.FindProductByID(ctx, plan.ProductID)
	if err != nil {
		return nil, trialError(err)
	}
	offered := product.KeylessTrials && product.DeviceTrialEnforcement &&
		model.ProductSupports(product.Type, model.CapActivations)
	// A device that cannot have (or have back) a keyless trial. Where the
	// product does not offer them, that is all the caller learns: whether
	// the device used a trial is not told to anyone who asks.
	refused := func() error {
		if offered {
			return trialAlreadyUsed()
		}
		return trialUnavailable()
	}
	hash := store.TrialDeviceHash(product.ID, identifier)
	claim, err := s.store.FindTrialClaim(ctx, product.ID, hash)
	created := false
	if errors.Is(err, sql.ErrNoRows) {
		// The product's settings and the plan decide new trials only; a
		// running one goes on by its own license until its end date,
		// whatever changes after it was issued.
		if !offered || !store.KeylessTrialPlan(plan) {
			return nil, trialUnavailable()
		}
		key, keyErr := s.store.NewLicenseKey(ctx, product.ID)
		if keyErr != nil {
			return nil, apperr.Internal(keyErr)
		}
		claim, created, err = s.store.ClaimTrial(ctx, hash, &model.License{
			ProductID: product.ID, PlanID: plan.ID, LicenseKey: key,
			Status: model.StatusTrialing, UpdatesTermsSet: true,
		}, plan)
	}
	if err != nil {
		return nil, trialError(err)
	}
	if claim.LicenseID == nil {
		return nil, refused() // its license was deleted
	}
	lic, err := s.store.FindLicenseByID(ctx, *claim.LicenseID)
	if err != nil {
		return nil, trialError(err)
	}
	if lic.SignupSource != model.SignupSourceKeyless || lic.Email != "" || lic.UserID != "" || lic.Plan == nil || lic.Plan.LicenseType != "trial" ||
		lic.Status != model.StatusTrialing || lic.ValidUntil == nil || !time.Now().Before(*lic.ValidUntil) {
		return nil, refused()
	}
	// Issued: told now, not after the activation below, which may fail
	// and leave the next request to finish it (as a restore).
	if created {
		s.store.Audit(ctx, &model.AuditLog{
			Entity: "license", EntityID: lic.ID, Action: "created",
			ActorType: model.SignupSourceKeyless, IPAddress: ip,
			Changes: map[string]any{"plan_id": lic.PlanID, "signup_source": lic.SignupSource},
		})
		if s.webhook != nil {
			s.webhook.Dispatch(ctx, lic.ProductID, model.EventLicenseCreated, map[string]any{
				"license_id": lic.ID, "email": "", "plan_id": lic.PlanID, "signup_source": lic.SignupSource,
			})
		}
	}
	key := s.store.DecryptLicenseKey(lic)
	if key == "" {
		return nil, trialUnavailable()
	}
	result, err := s.Activate(ctx, ActivateInput{LicenseKey: key, Identifier: identifier,
		IdentifierType: "device", ProductID: product.ID, IPAddress: ip})
	if err != nil {
		return nil, err
	}
	if created {
		result.Status = "activated"
	}
	result.TrialExpiresAt = lic.ValidUntil
	return result, nil
}
