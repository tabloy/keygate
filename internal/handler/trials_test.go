package handler

import (
	"crypto/ed25519"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/tabloy/keygate/internal/model"
	"github.com/tabloy/keygate/internal/service"
	"github.com/tabloy/keygate/internal/store"
	"github.com/tabloy/keygate/pkg/apperr"
)

func trialService(t *testing.T, f *signupFixture) *service.LicenseService {
	t.Helper()
	_, privateKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return service.NewLicenseService(f.s, privateKey, slog.Default(), nil, nil)
}

func wantCode(t *testing.T, err error, code, what string) {
	t.Helper()
	var appErr *apperr.AppError
	if !errors.As(err, &appErr) || appErr.Code != code {
		t.Fatalf("%s: want %s, got %v", what, code, err)
	}
}

// One trial per device, whichever way it started: a keyless trial and an
// email trial share the ledger, checked when a trial license is
// activated.
func TestDeviceTrialsShareOneLedger(t *testing.T) {
	f := newSignupFixture(t, func(p *model.Plan) {
		p.LicenseType = "trial"
		p.TrialDays = 14
		p.MaxActivations = 2
	})
	if _, err := f.s.DB.NewRaw("UPDATE products SET device_trial_enforcement = true, keyless_trials = true WHERE id = ?", f.plan.ProductID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	svc := trialService(t, f)

	// Keyless: the first request issues, a repeat returns the same trial.
	first, err := svc.StartTrial(f.ctx, f.plan.ID, "device-a", "")
	if err != nil || first.Status != "activated" || first.Token == "" || first.TrialExpiresAt == nil ||
		first.TrialExpiresAt.Sub(time.Now()) < 13*24*time.Hour {
		t.Fatalf("keyless trial: %+v %v", first, err)
	}
	again, err := svc.StartTrial(f.ctx, f.plan.ID, "device-a", "")
	if err != nil || again.LicenseID != first.LicenseID || again.Status != "already_activated" ||
		!again.TrialExpiresAt.Equal(*first.TrialExpiresAt) {
		t.Fatalf("repeat keyless request should return the same trial: %+v %v", again, err)
	}

	// Email sign-up is unchanged: the trial starts at once.
	email := "trial-" + f.plan.CheckoutID + "@example.com"
	if w, _ := f.verify(email, f.code(email), false); w.Code != http.StatusCreated {
		t.Fatalf("email sign-up: %d %s", w.Code, w.Body)
	}
	lic := f.licences(email)[0]
	if lic.Status != model.StatusTrialing || lic.ValidUntil == nil {
		t.Fatalf("email trial should start at once: %+v", lic)
	}
	key := f.s.DecryptLicenseKey(&lic)

	// ...but it cannot run on a device that already had its trial.
	_, err = svc.Activate(f.ctx, service.ActivateInput{LicenseKey: key, Identifier: "device-a", IdentifierType: "device"})
	wantCode(t, err, "TRIAL_ALREADY_USED", "email trial on a keyless device")
	if n, _ := f.s.CountActivations(f.ctx, lic.ID); n != 0 {
		t.Fatalf("a refused activation left %d activations", n)
	}
	// A fresh device takes its trial with this license, and the license
	// may hold a second device of its own.
	for _, dev := range []string{"device-b", "device-c"} {
		if _, err := svc.Activate(f.ctx, service.ActivateInput{LicenseKey: key, Identifier: dev, IdentifierType: "device"}); err != nil {
			t.Fatalf("email trial on %s: %v", dev, err)
		}
	}
	if _, err := svc.Activate(f.ctx, service.ActivateInput{LicenseKey: key, Identifier: "device-b", IdentifierType: "device"}); err != nil {
		t.Fatalf("activating again on the license's own device: %v", err)
	}
	// An anonymous request never recovers the email license.
	_, err = svc.StartTrial(f.ctx, f.plan.ID, "device-b", "")
	wantCode(t, err, "TRIAL_ALREADY_USED", "keyless request on an email-trial device")

	// A trial that ran out is not restarted.
	ended, err := svc.StartTrial(f.ctx, f.plan.ID, "device-d", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.DB.NewRaw("UPDATE licenses SET valid_until = now() - interval '1 minute' WHERE id = ?", ended.LicenseID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	_, err = svc.StartTrial(f.ctx, f.plan.ID, "device-d", "")
	wantCode(t, err, "TRIAL_ALREADY_USED", "keyless request after the trial ended")

	// Deleting the license keeps the device's trial used.
	if _, err := f.s.DB.NewRaw("DELETE FROM licenses WHERE id = ?", ended.LicenseID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	_, err = svc.StartTrial(f.ctx, f.plan.ID, "device-d", "")
	wantCode(t, err, "TRIAL_ALREADY_USED", "keyless request after the license was deleted")

	// An admin reset gives the device a new trial.
	claim, err := f.s.FindTrialClaim(f.ctx, f.plan.ProductID, store.TrialDeviceHash(f.plan.ProductID, "device-a"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.ResetTrialClaim(f.ctx, f.plan.ProductID, claim.ID, "admin-test"); err != nil {
		t.Fatal(err)
	}
	if err := f.s.ResetTrialClaim(f.ctx, f.plan.ProductID, claim.ID, "admin-test"); err == nil {
		t.Fatal("resetting a claim twice should report it missing")
	}
	fresh, err := svc.StartTrial(f.ctx, f.plan.ID, "device-a", "")
	if err != nil || fresh.Status != "activated" || fresh.LicenseID == first.LicenseID {
		t.Fatalf("after a reset the device should get a new trial: %+v %v", fresh, err)
	}

	// Keyless trials switched off: no new ones, while a running one goes
	// on to its end date (its app has no key to verify with otherwise).
	if _, err := f.s.DB.NewRaw("UPDATE products SET keyless_trials = false WHERE id = ?", f.plan.ProductID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	_, err = svc.StartTrial(f.ctx, f.plan.ID, "device-e", "")
	wantCode(t, err, "TRIAL_UNAVAILABLE", "keyless trials switched off")
	if again, err := svc.StartTrial(f.ctx, f.plan.ID, "device-a", ""); err != nil || again.LicenseID != fresh.LicenseID {
		t.Fatalf("a running keyless trial goes on after the switch: %+v %v", again, err)
	}
	// Nor after the device limit itself is switched off.
	if _, err := f.s.DB.NewRaw("UPDATE products SET device_trial_enforcement = false WHERE id = ?", f.plan.ProductID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	if again, err := svc.StartTrial(f.ctx, f.plan.ID, "device-a", ""); err != nil || again.LicenseID != fresh.LicenseID {
		t.Fatalf("a running keyless trial goes on with no device limit: %+v %v", again, err)
	}
}

// Without the product setting nothing changes: the same device may run
// trials of two email licenses.
func TestTrialsWithoutDeviceEnforcementAreUnchanged(t *testing.T) {
	f := newSignupFixture(t, func(p *model.Plan) {
		p.LicenseType = "trial"
		p.TrialDays = 14
	})
	svc := trialService(t, f)
	for _, who := range []string{"one", "two"} {
		email := who + "-" + f.plan.CheckoutID + "@example.com"
		if w, _ := f.verify(email, f.code(email), false); w.Code != http.StatusCreated {
			t.Fatalf("sign-up: %d %s", w.Code, w.Body)
		}
		lic := f.licences(email)[0]
		if lic.Status != model.StatusTrialing || lic.ValidUntil == nil {
			t.Fatalf("expected an immediate trial: %+v", lic)
		}
		if _, err := svc.Activate(f.ctx, service.ActivateInput{LicenseKey: f.s.DecryptLicenseKey(&lic), Identifier: "same-pc", IdentifierType: "device"}); err != nil {
			t.Fatalf("activation without device enforcement: %v", err)
		}
	}
	_, err := svc.StartTrial(f.ctx, f.plan.ID, "same-pc", "")
	wantCode(t, err, "TRIAL_UNAVAILABLE", "keyless trial on a product without it")
}

// A keyless trial plan is also a self sign-up plan, and the two share
// one signup_daily_cap: a keyless trial spends the same budget as a
// self sign-up, and a self sign-up sees a keyless trial's spend.
func TestKeylessTrialsShareTheSelfSignupCap(t *testing.T) {
	f := newSignupFixture(t, func(p *model.Plan) {
		p.LicenseType = "trial"
		p.TrialDays = 14
		p.MaxActivations = 1
		p.SignupDailyCap = 1
	})
	if _, err := f.s.DB.NewRaw("UPDATE products SET device_trial_enforcement = true, keyless_trials = true WHERE id = ?", f.plan.ProductID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	svc := trialService(t, f)

	// A keyless trial takes the plan's one sign-up for today...
	if _, err := svc.StartTrial(f.ctx, f.plan.ID, "device-a", ""); err != nil {
		t.Fatalf("first keyless trial should be let through: %v", err)
	}
	// ...so a self sign-up on the same plan is refused, not given a
	// second, unlimited budget.
	email := "capped-" + f.plan.CheckoutID + "@example.com"
	w, _ := f.verify(email, f.code(email), false)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("self sign-up after a keyless trial filled the cap: %d %s", w.Code, w.Body)
	}

	// The same device's repeat request still returns its own trial: the
	// cap gates new sign-ups, not a device going on with the one it has.
	if again, err := svc.StartTrial(f.ctx, f.plan.ID, "device-a", ""); err != nil || again.Status != "already_activated" {
		t.Fatalf("a device's own trial should go on past the cap: %+v %v", again, err)
	}

	// With the cap reached by a self sign-up instead, a fresh device's
	// keyless trial is refused the same way.
	f2 := newSignupFixture(t, func(p *model.Plan) {
		p.LicenseType = "trial"
		p.TrialDays = 14
		p.MaxActivations = 1
		p.SignupDailyCap = 1
	})
	if _, err := f2.s.DB.NewRaw("UPDATE products SET device_trial_enforcement = true, keyless_trials = true WHERE id = ?", f2.plan.ProductID).Exec(f2.ctx); err != nil {
		t.Fatal(err)
	}
	svc2 := trialService(t, f2)
	email2 := "first-" + f2.plan.CheckoutID + "@example.com"
	if w, _ := f2.verify(email2, f2.code(email2), false); w.Code != http.StatusCreated {
		t.Fatalf("self sign-up: %d %s", w.Code, w.Body)
	}
	_, err := svc2.StartTrial(f2.ctx, f2.plan.ID, "device-z", "")
	wantCode(t, err, "SIGNUP_LIMIT_REACHED", "keyless trial after a self sign-up filled the cap")
}

// A keyless trial's spend against its plan's signup_daily_cap must stay
// where it was claimed, the same way CreateSelfSignupLicense already
// pins a self sign-up's: an admin moving the license to another plan
// (ChangeLicensePlan, simulated here with a direct update since only
// the pinning the store enforces is under test) must not move which
// plan's cap already paid for it.
func TestKeylessTrialCapStaysWithTheClaimingPlan(t *testing.T) {
	f := newSignupFixture(t, func(p *model.Plan) {
		p.LicenseType = "trial"
		p.TrialDays = 14
		p.MaxActivations = 1
		p.SignupDailyCap = 1
	})
	if _, err := f.s.DB.NewRaw("UPDATE products SET device_trial_enforcement = true, keyless_trials = true WHERE id = ?", f.plan.ProductID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	svc := trialService(t, f)

	otherPlan := &model.Plan{
		ProductID: f.plan.ProductID, Name: "Other", Slug: "other-" + f.plan.CheckoutID,
		LicenseType: "subscription", BillingInterval: "month", LicenseModel: "standard",
		MaxActivations: 1, SignupDailyCap: 1,
	}
	if err := f.s.CreatePlan(f.ctx, otherPlan); err != nil {
		t.Fatal(err)
	}

	result, err := svc.StartTrial(f.ctx, f.plan.ID, "device-a", "")
	if err != nil {
		t.Fatalf("keyless trial: %v", err)
	}

	// Move the license to otherPlan directly, as ChangeLicensePlan
	// would: only plan_id changes, not signup_plan_id.
	if _, err := f.s.DB.NewRaw("UPDATE licenses SET plan_id = ? WHERE id = ?", otherPlan.ID, result.LicenseID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}

	n, err := f.s.CountSelfSignupsToday(f.ctx, f.plan.ID)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("original plan's count after the move = %d, want 1 (the trial stays pinned there)", n)
	}
	n, err = f.s.CountSelfSignupsToday(f.ctx, otherPlan.ID)
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("other plan's count after the move = %d, want 0 (the moved trial must not count against it)", n)
	}

	// The original plan's cap is still spent: a second device cannot
	// claim a trial on it today.
	_, err = svc.StartTrial(f.ctx, f.plan.ID, "device-b", "")
	wantCode(t, err, "SIGNUP_LIMIT_REACHED", "a second device's trial after the first moved away")
}

// ensureKeylessTrialIn and CreateSelfSignupLicense serialize on the same
// per-product advisory lock and count claims with the same query, so a
// cap of one spent by whichever of the two commits first must refuse
// every other concurrent attempt of either kind, not just the ones of
// its own kind.
func TestKeylessTrialAndSelfSignupRaceTheSameCap(t *testing.T) {
	skipNearUTCMidnight(t)
	f := newSignupFixture(t, func(p *model.Plan) {
		p.LicenseType = "trial"
		p.TrialDays = 14
		p.MaxActivations = 1
		p.SignupDailyCap = 1
	})
	if _, err := f.s.DB.NewRaw("UPDATE products SET device_trial_enforcement = true, keyless_trials = true WHERE id = ?", f.plan.ProductID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	svc := trialService(t, f)

	const n = 6
	errs := make([]error, n)
	keyless := make([]bool, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		keyless[i] = i%2 == 0
		go func(i int) {
			defer wg.Done()
			<-start
			if keyless[i] {
				_, err := svc.StartTrial(f.ctx, f.plan.ID, "device-race-"+string(rune('a'+i)), "")
				errs[i] = err
			} else {
				errs[i] = f.s.CreateSelfSignupLicense(f.ctx, &model.License{
					ProductID: f.plan.ProductID, PlanID: f.plan.ID,
					Email:      "race-" + f.plan.CheckoutID + "-" + string(rune('a'+i)) + "@example.com",
					LicenseKey: "KG-RACE-" + f.plan.CheckoutID + "-" + string(rune('a'+i)),
					Status:     model.StatusActive, UpdatesTermsSet: true,
				}, f.plan)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	created := 0
	for i, err := range errs {
		if err == nil {
			created++
			continue
		}
		if keyless[i] {
			var appErr *apperr.AppError
			if errors.As(err, &appErr) && (appErr.Code == "SIGNUP_LIMIT_REACHED" || appErr.Code == "TRIAL_UNAVAILABLE") {
				continue
			}
			t.Fatalf("unexpected keyless trial error: %v", err)
		}
		if !errors.Is(err, store.ErrSignupCapReached) {
			t.Fatalf("unexpected self sign-up error: %v", err)
		}
	}
	n2, err := f.s.CountSelfSignupsToday(f.ctx, f.plan.ID)
	if err != nil {
		t.Fatal(err)
	}
	if created != 1 || n2 != 1 {
		t.Fatalf("created %d, counted %d (%v), want 1 and 1 across the mix of kinds", created, n2, err)
	}
}

// Edges: a limit switched on later, floating trials, keyless trials on a
// plan with a fallback, and the first keyless activation's events.
func TestDeviceTrialEdges(t *testing.T) {
	f := newSignupFixture(t, func(p *model.Plan) {
		p.LicenseType = "trial"
		p.TrialDays = 14
		p.MaxActivations = 2
	})
	svc := trialService(t, f)
	email := "early-" + f.plan.CheckoutID + "@example.com"
	if w, _ := f.verify(email, f.code(email), false); w.Code != http.StatusCreated {
		t.Fatalf("email sign-up: %d %s", w.Code, w.Body)
	}
	lic := f.licences(email)[0]
	key := f.s.DecryptLicenseKey(&lic)
	if _, err := svc.Activate(f.ctx, service.ActivateInput{LicenseKey: key, Identifier: "old-pc", IdentifierType: "device"}); err != nil {
		t.Fatal(err)
	}

	// 1. Switched on later: the limit counts uses from then on, so the
	// earlier trial's device is not in the ledger and keeps working.
	if _, err := f.s.DB.NewRaw("UPDATE products SET device_trial_enforcement = true, keyless_trials = true WHERE id = ?", f.plan.ProductID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.FindTrialClaim(f.ctx, f.plan.ProductID, store.TrialDeviceHash(f.plan.ProductID, "old-pc")); err == nil {
		t.Fatal("switching the limit on should not record earlier uses")
	}
	if _, err := svc.Activate(f.ctx, service.ActivateInput{LicenseKey: key, Identifier: "old-pc", IdentifierType: "device"}); err != nil {
		t.Fatalf("the earlier trial keeps its device: %v", err)
	}

	// A plan not offered to the public (self sign-up off) is not handed out.
	if _, err := f.s.DB.NewRaw("UPDATE plans SET self_signup = false WHERE id = ?", f.plan.ID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	_, err := svc.StartTrial(f.ctx, f.plan.ID, "private-pc", "")
	wantCode(t, err, "TRIAL_UNAVAILABLE", "keyless trial on a plan without self sign-up")
	if _, err := f.s.DB.NewRaw("UPDATE plans SET self_signup = true WHERE id = ?", f.plan.ID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}

	// A trial Stripe bills is a purchase: it runs on a device whose free
	// trial is used.
	billed := "billed-" + f.plan.CheckoutID + "@example.com"
	if w, _ := f.verify(billed, f.code(billed), false); w.Code != http.StatusCreated {
		t.Fatalf("sign-up: %d %s", w.Code, w.Body)
	}
	paid := f.licences(billed)[0]
	if _, err := f.s.DB.NewRaw("UPDATE licenses SET stripe_subscription_id = ?, payment_provider = 'stripe' WHERE id = ?", "sub_"+paid.ID, paid.ID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Activate(f.ctx, service.ActivateInput{LicenseKey: key, Identifier: "used-pc", IdentifierType: "device"}); err != nil {
		t.Fatal(err) // the free trial takes used-pc's trial
	}
	if _, err := svc.Activate(f.ctx, service.ActivateInput{LicenseKey: f.s.DecryptLicenseKey(&paid), Identifier: "used-pc", IdentifierType: "device"}); err != nil {
		t.Fatalf("a Stripe-billed trial on a used device: %v", err)
	}
	// A trial on a plan with a Stripe price but issued without a
	// subscription (by an admin) is free, so it counts.
	if _, err := f.s.DB.NewRaw("UPDATE plans SET self_signup = false, stripe_price_id = 'price_test' WHERE id = ?", f.plan.ID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	adminKey, err := f.s.NewLicenseKey(f.ctx, f.plan.ProductID)
	if err != nil {
		t.Fatal(err)
	}
	issued := &model.License{ProductID: f.plan.ProductID, PlanID: f.plan.ID, LicenseKey: adminKey, Status: model.StatusTrialing, Email: "issued-" + f.plan.CheckoutID + "@example.com"}
	if err := f.s.CreateLicense(f.ctx, issued); err != nil {
		t.Fatal(err)
	}
	_, err = svc.Activate(f.ctx, service.ActivateInput{LicenseKey: adminKey, Identifier: "used-pc", IdentifierType: "device"})
	wantCode(t, err, "TRIAL_ALREADY_USED", "an unbilled trial on a Stripe-priced plan")
	if _, err := f.s.DB.NewRaw("UPDATE plans SET stripe_price_id = '', self_signup = true WHERE id = ?", f.plan.ID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}

	// The keyless endpoint tells a used device apart only where keyless
	// trials are offered.
	_, err = svc.StartTrial(f.ctx, f.plan.ID, "used-pc", "")
	wantCode(t, err, "TRIAL_ALREADY_USED", "keyless trial on a used device")
	if _, err := f.s.DB.NewRaw("UPDATE products SET keyless_trials = false WHERE id = ?", f.plan.ProductID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	_, err = svc.StartTrial(f.ctx, f.plan.ID, "used-pc", "")
	wantCode(t, err, "TRIAL_UNAVAILABLE", "keyless trials off: a used device looks like any other")
	if _, err := f.s.DB.NewRaw("UPDATE products SET keyless_trials = true WHERE id = ?", f.plan.ProductID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}

	// 4. The first keyless activation is an activation like any other.
	first, err := svc.StartTrial(f.ctx, f.plan.ID, "new-pc", "")
	if err != nil || first.Status != "activated" {
		t.Fatalf("keyless trial: %+v %v", first, err)
	}
	var audits int
	for i := 0; i < 50 && audits < 2; i++ { // the audit rows are written in the background
		time.Sleep(20 * time.Millisecond)
		if err := f.s.DB.NewRaw("SELECT count(*) FROM audit_logs WHERE entity_id = ? AND action IN ('created', 'activated')", first.LicenseID).Scan(f.ctx, &audits); err != nil {
			t.Fatal(err)
		}
	}
	if audits != 2 {
		t.Fatalf("created and activated audits for the keyless trial: %d", audits)
	}
	top, err := f.s.GetTopUsers(f.ctx, f.plan.ProductID, 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range top {
		if u.Email == "" {
			t.Fatal("a keyless trial is not a customer in top users")
		}
	}
	// Nothing is queued for a license with no email, and the
	// notification is still closed.
	token, err := f.s.ClaimNotification(f.ctx, first.LicenseID, "test-no-email")
	if err != nil || token == "" {
		t.Fatalf("claim notification: %q %v", token, err)
	}
	if err := f.s.EnqueueEmailAndCloseNotification(f.ctx, "", "s", "b", token); err != nil {
		t.Fatal(err)
	}
	if err := f.s.EnqueueEmail(f.ctx, "", "s", "b"); err != nil {
		t.Fatal(err)
	}
	var queued int
	if err := f.s.DB.NewRaw("SELECT count(*) FROM email_queue WHERE to_addr = ''").Scan(f.ctx, &queued); err != nil || queued != 0 {
		t.Fatalf("mail queued to no one: %d %v", queued, err)
	}

	// 3. A keyless trial never moves to a fallback plan: such a plan is not
	// offered, and one that gains a fallback later still ends.
	fallback := &model.Plan{ProductID: f.plan.ProductID, Name: "Free", Slug: "free-" + f.plan.CheckoutID, LicenseType: "perpetual", LicenseModel: "standard", MaxActivations: 1, Active: true}
	if err := f.s.CreatePlan(f.ctx, fallback); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.DB.NewRaw("UPDATE plans SET trial_fallback_plan_id = ? WHERE id = ?", fallback.ID, f.plan.ID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	_, err = svc.StartTrial(f.ctx, f.plan.ID, "third-pc", "")
	wantCode(t, err, "TRIAL_UNAVAILABLE", "keyless trial on a plan with a fallback")
	if again, err := svc.StartTrial(f.ctx, f.plan.ID, "new-pc", ""); err != nil || again.LicenseID != first.LicenseID {
		t.Fatalf("a running keyless trial goes on after its plan gains a fallback: %+v %v", again, err)
	}
	keyless, err := f.s.FindLicenseByID(f.ctx, first.LicenseID)
	if err != nil {
		t.Fatal(err)
	}
	if g := keyless.GraceDays(); g != 0 {
		t.Fatalf("keyless trial grace: %d", g)
	}
	due, err := f.s.FindLicensesForExpiryReminder(f.ctx, time.Now(), time.Now().Add(30*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range due {
		if l.ID == first.LicenseID {
			t.Fatal("a keyless trial has no email to remind")
		}
	}
	if _, err := f.s.DB.NewRaw("UPDATE licenses SET valid_until = now() - interval '1 minute' WHERE id = ?", first.LicenseID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	move, err := f.s.MoveEndedTrialToFallback(f.ctx, first.LicenseID, time.Now())
	if err != nil || !move.Expire {
		t.Fatalf("keyless trial should expire, not fall back: %+v %v", move, err)
	}
	if ended, _ := f.s.FindLicenseByID(f.ctx, first.LicenseID); ended.Status != model.StatusExpired || ended.PlanID != f.plan.ID {
		t.Fatalf("keyless trial after its end: %s on %s", ended.Status, ended.PlanID)
	}

	// 2. A floating trial uses the device's trial too.
	if _, err := f.s.DB.NewRaw("UPDATE plans SET license_model = 'floating', trial_fallback_plan_id = NULL WHERE id = ?", f.plan.ID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	floating := service.NewFloatingService(f.s, slog.Default(), nil)
	_, err = floating.CheckOut(f.ctx, service.CheckOutInput{LicenseKey: key, Identifier: "new-pc"})
	wantCode(t, err, "TRIAL_ALREADY_USED", "floating trial on a used device")
	if _, err := floating.CheckOut(f.ctx, service.CheckOutInput{LicenseKey: key, Identifier: "old-pc"}); err != nil {
		t.Fatalf("floating trial on its own device: %v", err)
	}
	if _, err := floating.CheckOut(f.ctx, service.CheckOutInput{LicenseKey: key, Identifier: "fresh-pc"}); err != nil {
		t.Fatalf("floating trial on a fresh device: %v", err)
	}
	if _, err := f.s.FindTrialClaim(f.ctx, f.plan.ProductID, store.TrialDeviceHash(f.plan.ProductID, "fresh-pc")); err != nil {
		t.Fatalf("floating checkout should record the device: %v", err)
	}
}
