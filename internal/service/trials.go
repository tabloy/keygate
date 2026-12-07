package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"strconv"
	"time"

	"github.com/tabloy/keygate/internal/license"
	"github.com/tabloy/keygate/internal/model"
	"github.com/tabloy/keygate/internal/store"
	"github.com/tabloy/keygate/pkg/apperr"
)

func (s *LicenseService) SetTrialDeviceSecret(secret string) {
	s.trialDeviceSecret = []byte(secret)
}

func (s *LicenseService) trialHash(productID, identifier string) string {
	mac := hmac.New(sha256.New, s.trialDeviceSecret)
	mac.Write([]byte("keygate/trial-device/v1:" + strconv.Itoa(len(productID)) + ":" + productID + identifier))
	return hex.EncodeToString(mac.Sum(nil))
}

func trialUnavailable() *apperr.AppError {
	return apperr.New(403, "TRIAL_UNAVAILABLE", "trial is not available")
}

func trialError(err error) error {
	switch {
	case errors.Is(err, store.ErrTrialClaimExists):
		return apperr.New(409, "TRIAL_ALREADY_USED", "the device has already claimed a trial for this product")
	case errors.Is(err, store.ErrTrialUnavailable), errors.Is(err, store.ErrPlanChanged), errors.Is(err, sql.ErrNoRows):
		return trialUnavailable()
	case errors.Is(err, store.ErrSignupCapReached):
		return apperr.New(429, "TRIAL_CAP_REACHED", "the daily trial limit has been reached")
	default:
		return apperr.Internal(err)
	}
}

func (s *LicenseService) StartTrial(ctx context.Context, planID, identifier, ip string) (*ActivateResult, error) {
	if len(s.trialDeviceSecret) == 0 {
		return nil, trialUnavailable()
	}
	plan, err := s.store.FindPlanByID(ctx, planID)
	if err != nil {
		return nil, trialError(err)
	}
	product, err := s.store.FindProductByID(ctx, plan.ProductID)
	if err != nil {
		return nil, trialError(err)
	}
	if !product.KeylessTrials || !product.DeviceTrialEnforcement || !model.ProductSupports(product.Type, model.CapActivations) ||
		!plan.Active || plan.LicenseType != "trial" || plan.LicenseModel == "floating" ||
		plan.TrialDays <= 0 || plan.StripePriceID != "" || plan.InitialUpdatesUntil(time.Now()) != nil {
		return nil, trialUnavailable()
	}
	hash := s.trialHash(product.ID, identifier)
	claim, err := s.store.FindTrialClaim(ctx, product.ID, hash)
	created := false
	if errors.Is(err, sql.ErrNoRows) {
		key, keyErr := s.store.NewLicenseKey(ctx, product.ID)
		if keyErr != nil {
			return nil, apperr.Internal(keyErr)
		}
		claim, created, err = s.store.ClaimTrial(ctx, hash, &model.License{
			ProductID: product.ID, PlanID: plan.ID, LicenseKey: key,
			Status: model.StatusTrialing, UpdatesTermsSet: true,
		}, plan, &model.Activation{Identifier: identifier, IdentifierType: "device", IPAddress: ip})
	}
	if err != nil {
		return nil, trialError(err)
	}
	if !time.Now().Before(claim.ExpiresAt) {
		return nil, trialError(store.ErrTrialClaimExists)
	}
	if claim.LicenseID == nil {
		return nil, trialUnavailable()
	}
	lic, err := s.store.FindLicenseByID(ctx, *claim.LicenseID)
	if err != nil {
		return nil, trialError(err)
	}
	// An anonymous restore can only recover anonymous trial access.
	if lic.Email != "" || lic.UserID != "" || lic.Plan == nil || lic.Plan.LicenseType != "trial" ||
		lic.Status != model.StatusTrialing || lic.Plan.LicenseModel == "floating" || lic.ValidUntil == nil {
		return nil, trialUnavailable()
	}
	key := s.store.DecryptLicenseKey(lic)
	if key == "" {
		return nil, trialUnavailable()
	}
	result, err := s.Activate(ctx, ActivateInput{LicenseKey: key, Identifier: identifier,
		ProductID: product.ID, IPAddress: ip, publicTrialExpiry: &claim.ExpiresAt})
	if err != nil {
		return nil, err
	}
	if created {
		result.Status = "activated"
	}
	result.TrialExpiresAt = &claim.ExpiresAt
	return result, nil
}

func (s *LicenseService) activatePendingTrial(ctx context.Context, lic *model.License, in ActivateInput) error {
	if len(s.trialDeviceSecret) == 0 || lic.Plan == nil || in.IdentifierType != "device" || lic.KeySeat != nil {
		return trialUnavailable()
	}
	act := &model.Activation{LicenseID: lic.ID, Identifier: in.Identifier, IdentifierType: "device",
		Label: in.Label, IPAddress: in.IPAddress}
	err := s.store.ActivatePendingTrial(ctx, lic, s.trialHash(lic.ProductID, in.Identifier), license.HashKey(in.LicenseKey), act)
	if err != nil {
		return trialError(err)
	}
	return nil
}

func (s *LicenseService) checkTrialDevice(ctx context.Context, lic *model.License, identifier string) error {
	if lic.Plan == nil || lic.Plan.LicenseType != "trial" {
		return nil
	}
	allowed, err := s.store.TrialDeviceAllowed(ctx, lic.ID, s.trialHash(lic.ProductID, identifier))
	if err != nil {
		return apperr.Internal(err)
	}
	if !allowed {
		return trialUnavailable()
	}
	return nil
}
