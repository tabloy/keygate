package handler

import (
	"crypto/ed25519"
	"errors"
	"log/slog"
	"net/http"
	"testing"

	"github.com/tabloy/keygate/internal/model"
	"github.com/tabloy/keygate/internal/service"
	"github.com/tabloy/keygate/pkg/apperr"
)

func TestDeviceTrialSignupSharesEligibilityAndIgnoresCapOnRestore(t *testing.T) {
	f := newSignupFixture(t, func(p *model.Plan) {
		p.LicenseType = "trial"
		p.TrialDays = 14
		p.SignupDailyCap = 1
	})
	f.h.Config.TrialDeviceSecret = "a-stable-test-secret-for-device-trials"
	if _, err := f.s.DB.NewRaw("UPDATE products SET device_trial_enforcement = true, keyless_trials = true WHERE id = ?", f.plan.ProductID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	_, privateKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	svc := service.NewLicenseService(f.s, privateKey, slog.Default(), nil, nil)
	svc.SetTrialDeviceSecret(f.h.Config.TrialDeviceSecret)

	first, err := svc.StartTrial(f.ctx, f.plan.ID, "device-a", "")
	if err != nil {
		t.Fatal(err)
	}
	second, err := svc.StartTrial(f.ctx, f.plan.ID, "device-a", "")
	if err != nil || second.LicenseID != first.LicenseID || !second.TrialExpiresAt.Equal(*first.TrialExpiresAt) {
		t.Fatalf("expected restoration at the cap: %+v %v", second, err)
	}

	email := "trial-" + f.plan.CheckoutID + "@example.com"
	w, out := f.verify(email, f.code(email), false)
	if w.Code != http.StatusCreated || dataField(out, "license_status") != model.StatusTrialPending {
		t.Fatalf("expected a pending license, got %d: %s", w.Code, w.Body)
	}
	pending := f.licences(email)[0]
	if pending.ValidUntil != nil || service.LicenseUsable(&pending) == nil {
		t.Fatalf("pending trial started before activation: %+v", pending)
	}
	key := f.s.DecryptLicenseKey(&pending)
	_, err = svc.Activate(f.ctx, service.ActivateInput{LicenseKey: key, Identifier: "device-a"})
	var appErr *apperr.AppError
	if !errors.As(err, &appErr) || appErr.Code != "TRIAL_ALREADY_USED" {
		t.Fatalf("switching signup flow should not grant a trial: %v", err)
	}
	_, err = svc.Activate(f.ctx, service.ActivateInput{LicenseKey: key, Identifier: "device-b"})
	if !errors.As(err, &appErr) || appErr.Code != "TRIAL_CAP_REACHED" {
		t.Fatalf("the cap should apply to both signup methods: %v", err)
	}
	if _, err := f.s.DB.NewRaw("UPDATE plans SET signup_daily_cap = 2 WHERE id = ?", f.plan.ID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	activated, err := svc.Activate(f.ctx, service.ActivateInput{LicenseKey: key, Identifier: "device-b"})
	if err != nil || activated.LicenseID != pending.ID {
		t.Fatalf("expected activation on an eligible device: %+v %v", activated, err)
	}
	_, err = svc.StartTrial(f.ctx, f.plan.ID, "device-b", "")
	if !errors.As(err, &appErr) || appErr.Code != "TRIAL_UNAVAILABLE" {
		t.Fatalf("anonymous requests must not recover an email trial: %v", err)
	}

	var claimID string
	if err := f.s.DB.NewRaw("SELECT id FROM trial_claims WHERE license_id = ?", pending.ID).Scan(f.ctx, &claimID); err != nil {
		t.Fatal(err)
	}
	if err := f.s.ResetTrialClaim(f.ctx, f.plan.ProductID, claimID, "admin-test"); err != nil {
		t.Fatal(err)
	}
	w, out = f.verify(email, f.code(email), false)
	if w.Code != http.StatusCreated || dataField(out, "license_status") != model.StatusTrialPending ||
		dataField(out, "license_id") == pending.ID {
		t.Fatalf("expected a new pending license after reset, got %d: %s", w.Code, w.Body)
	}
}

func TestTrialSignupWithDeviceEnforcementDisabledKeepsImmediateTrial(t *testing.T) {
	f := newSignupFixture(t, func(p *model.Plan) {
		p.LicenseType = "trial"
		p.TrialDays = 14
	})
	email := "legacy-trial-" + f.plan.CheckoutID + "@example.com"
	w, out := f.verify(email, f.code(email), false)
	if w.Code != http.StatusCreated || dataField(out, "license_status") != model.StatusTrialing {
		t.Fatalf("expected immediate trial, got %d: %s", w.Code, w.Body)
	}
	licenses := f.licences(email)
	if len(licenses) != 1 || licenses[0].ValidUntil == nil {
		t.Fatalf("expected one trial with an expiration date: %+v", licenses)
	}
}
