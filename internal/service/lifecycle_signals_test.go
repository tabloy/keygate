package service

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"log/slog"
	"strconv"
	"testing"
	"time"

	"github.com/tabloy/keygate/internal/model"
	"github.com/tabloy/keygate/internal/store"
)

type signalFixture struct {
	t    *testing.T
	s    *store.Store
	ctx  context.Context
	n    int
	sfx  string
	hook *model.Webhook
}

func newSignalFixture(t *testing.T) *signalFixture {
	s := openNotifyStore(t)
	return &signalFixture{t: t, s: s, ctx: context.Background(), sfx: strconv.FormatInt(time.Now().UnixNano(), 36)}
}

func (f *signalFixture) product(withHook bool) *model.Product {
	f.t.Helper()
	f.n++
	p := &model.Product{Name: "Sig", Slug: "sig-" + f.sfx + "-" + strconv.Itoa(f.n), Type: "desktop"}
	if err := f.s.CreateProduct(f.ctx, p); err != nil {
		f.t.Fatal(err)
	}
	if withHook {
		f.hook = &model.Webhook{ProductID: p.ID, URL: "http://127.0.0.1:9/hook", Secret: "s", Active: true,
			Events: []string{model.EventLicenseNotActivated, model.EventActivationWentQuiet,
				model.EventSeatInvitePending, model.EventActivationLimitReached}}
		if err := f.s.CreateWebhook(f.ctx, f.hook); err != nil {
			f.t.Fatal(err)
		}
	}
	return p
}

func (f *signalFixture) plan(p *model.Product, modelName string, max, ttl int) *model.Plan {
	f.t.Helper()
	f.n++
	pl := &model.Plan{ProductID: p.ID, Name: "P", Slug: "sig-" + f.sfx + "-" + strconv.Itoa(f.n), LicenseType: "perpetual",
		LicenseModel: modelName, MaxActivations: max, MaxSeats: 5, TokenTTLDays: ttl, Active: true}
	if err := f.s.CreatePlan(f.ctx, pl); err != nil {
		f.t.Fatal(err)
	}
	return pl
}

// license is created `age` ago.
func (f *signalFixture) license(pl *model.Plan, age time.Duration) *model.License {
	f.t.Helper()
	f.n++
	l := &model.License{ProductID: pl.ProductID, PlanID: pl.ID, Email: "sig-" + f.sfx + "-" + strconv.Itoa(f.n) + "@example.com",
		LicenseKey: "KG-SIG-" + f.sfx + "-" + strconv.Itoa(f.n), Status: model.StatusActive}
	if err := f.s.CreateLicense(f.ctx, l); err != nil {
		f.t.Fatal(err)
	}
	f.exec("UPDATE licenses SET created_at = ? WHERE id = ?", time.Now().Add(-age), l.ID)
	return l
}

func (f *signalFixture) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.s.DB.NewRaw(q, args...).Exec(f.ctx); err != nil {
		f.t.Fatal(err)
	}
}

func (f *signalFixture) count(q string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.s.DB.NewRaw(q, args...).Scan(f.ctx, &n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *signalFixture) sent(event, licenseID string) int {
	return f.count("SELECT count(*) FROM webhook_deliveries WHERE event = ? AND payload->'data'->>'license_id' = ?", event, licenseID)
}

func (f *signalFixture) claimed(licenseID string) int {
	return f.count("SELECT count(*) FROM notifications WHERE license_id = ? AND tag LIKE 'signal_%'", licenseID)
}

func (f *signalFixture) checker() *ExpiryChecker {
	return NewExpiryChecker(f.s, nil, NewWebhookService(f.s, slog.Default(), time.Second, 1, true), slog.Default())
}

func TestLifecycleSignal_NotActivated(t *testing.T) {
	f := newSignalFixture(t)
	prod := f.product(true)
	pl := f.plan(prod, "standard", 3, 7)
	due := f.license(pl, 7*day+time.Hour)
	used := f.license(pl, 7*day+time.Hour)
	if err := f.s.CreateActivation(f.ctx, &model.Activation{LicenseID: used.ID, Identifier: "m-" + f.sfx, IdentifierType: "device"}); err != nil {
		t.Fatal(err)
	}
	// Activated once, then the device was removed: no row left, but the
	// audit log remembers.
	removed := f.license(pl, 7*day+time.Hour)
	f.s.Audit(f.ctx, &model.AuditLog{Entity: "license", EntityID: removed.ID, Action: "activated", ActorType: "sdk"})
	young := f.license(pl, 6*day)
	old := f.license(pl, 10*day) // outside the freshness window
	floating := f.license(f.plan(prod, "floating", 3, 7), 7*day+time.Hour)
	saas := f.license(f.plan(prod, "standard", 0, 7), 7*day+time.Hour)
	revoked := f.license(pl, 7*day+time.Hour)
	f.exec("UPDATE licenses SET status = 'revoked' WHERE id = ?", revoked.ID)
	unheard := f.license(f.plan(f.product(false), "standard", 3, 7), 7*day+time.Hour)

	c := f.checker()
	c.SendLifecycleSignals(f.ctx)
	c.SendLifecycleSignals(f.ctx)

	if n := f.sent(model.EventLicenseNotActivated, due.ID); n != 1 {
		t.Fatalf("due licence: %d events, want exactly 1 over two runs", n)
	}
	for name, l := range map[string]*model.License{"activated": used, "device removed": removed, "too young": young,
		"too old": old, "floating": floating, "no devices": saas, "revoked": revoked, "no webhook": unheard} {
		if n := f.sent(model.EventLicenseNotActivated, l.ID); n != 0 {
			t.Errorf("%s: %d events, want none", name, n)
		}
	}
	if n := f.claimed(unheard.ID); n != 0 {
		t.Errorf("a product with no webhook claimed %d signals; nothing should be recorded", n)
	}
}

func TestLifecycleSignal_WentQuiet(t *testing.T) {
	f := newSignalFixture(t)
	prod := f.product(true)
	monthly := f.plan(prod, "standard", 3, 7)
	offline := f.plan(prod, "standard", 3, 60) // clients may stay offline 60 days
	device := func(l *model.License, seen time.Duration) {
		t.Helper()
		f.n++
		a := &model.Activation{LicenseID: l.ID, Identifier: "m-" + f.sfx + strconv.Itoa(f.n), IdentifierType: "device"}
		if err := f.s.CreateActivation(f.ctx, a); err != nil {
			t.Fatal(err)
		}
		f.exec("UPDATE activations SET last_verified = ? WHERE id = ?", time.Now().Add(-seen), a.ID)
	}
	quiet := f.license(monthly, 90*day)
	device(quiet, 30*day+time.Hour)
	device(quiet, 31*day)
	oneActive := f.license(monthly, 90*day)
	device(oneActive, 30*day+time.Hour)
	device(oneActive, 2*day)
	offlineOK := f.license(offline, 90*day)
	device(offlineOK, 30*day+time.Hour)
	offlineQuiet := f.license(offline, 200*day)
	device(offlineQuiet, 67*day+time.Hour)

	c := f.checker()
	c.SendLifecycleSignals(f.ctx)
	c.SendLifecycleSignals(f.ctx)
	for name, tc := range map[string]struct {
		l    *model.License
		want int
	}{"quiet": {quiet, 1}, "one device active": {oneActive, 0}, "offline plan, 30 days": {offlineOK, 0}, "offline plan, 67 days": {offlineQuiet, 1}} {
		if n := f.sent(model.EventActivationWentQuiet, tc.l.ID); n != tc.want {
			t.Errorf("%s: %d events, want %d", name, n, tc.want)
		}
	}

	// Removing the newest device moves the newest check-in back, inside
	// the window: the same quiet spell, no second event.
	f.exec("DELETE FROM activations WHERE license_id = ? AND last_verified > now() - interval '30 days 2 hours'", quiet.ID)
	c.SendLifecycleSignals(f.ctx)
	if n := f.sent(model.EventActivationWentQuiet, quiet.ID); n != 1 {
		t.Fatalf("after removing the newest device: %d events, want still 1", n)
	}

	// A floating plan's old activation rows are never checked in: not
	// a sign of anything.
	floating := f.license(f.plan(prod, "floating", 3, 7), 90*day)
	device(floating, 30*day+time.Hour)
	c.SendLifecycleSignals(f.ctx)
	if n := f.sent(model.EventActivationWentQuiet, floating.ID); n != 0 {
		t.Fatalf("floating plan: %d events, want none", n)
	}

	// Back in use and quiet again (a month after the last event): a new
	// quiet period, a new event.
	f.exec("UPDATE notifications SET sent_at = now() - interval '31 days' WHERE license_id = ? AND tag LIKE 'signal_went_quiet_%'", quiet.ID)
	f.exec("UPDATE activations SET last_verified = ? WHERE license_id = ?", time.Now().Add(-30*day-2*time.Hour), quiet.ID)
	c.SendLifecycleSignals(f.ctx)
	if n := f.sent(model.EventActivationWentQuiet, quiet.ID); n != 2 {
		t.Fatalf("second quiet period: %d events in all, want 2", n)
	}
}

func TestLifecycleSignal_InvitePending(t *testing.T) {
	f := newSignalFixture(t)
	prod := f.product(true)
	pl := f.plan(prod, "standard", 3, 7)
	lic := f.license(pl, 30*day)
	seat := func(invited time.Duration, accepted bool) *model.Seat {
		t.Helper()
		f.n++
		_, hash := store.GenerateSeatInviteToken()
		at := time.Now().Add(-invited)
		exp := at.Add(7 * day)
		st := &model.Seat{LicenseID: lic.ID, Email: "inv-" + f.sfx + strconv.Itoa(f.n) + "@example.com", Role: "member",
			InviteTokenHash: hash, InviteExpiresAt: &exp}
		if err := f.s.CreateSeat(f.ctx, st); err != nil {
			t.Fatal(err)
		}
		f.exec("UPDATE seats SET invited_at = ? WHERE id = ?", at, st.ID)
		if accepted {
			f.exec("UPDATE seats SET accepted_at = now() WHERE id = ?", st.ID)
		}
		return st
	}
	open := seat(3*day+time.Hour, false)
	seat(3*day+time.Hour, true)
	seat(time.Hour, false)

	c := f.checker()
	c.SendLifecycleSignals(f.ctx)
	c.SendLifecycleSignals(f.ctx)
	if n := f.sent(model.EventSeatInvitePending, lic.ID); n != 1 {
		t.Fatalf("%d invite events, want 1 (only the open invite sent 3 days ago)", n)
	}
	if n := f.count("SELECT count(*) FROM webhook_deliveries WHERE event = ? AND payload->'data'->>'seat_id' = ?", model.EventSeatInvitePending, open.ID); n != 1 {
		t.Fatalf("the event is not for the open invite")
	}

	// Invited again: the invitation restarts, and is signalled again.
	f.exec("UPDATE seats SET invited_at = ?, invite_expires_at = ? WHERE id = ?", time.Now().Add(-3*day-2*time.Hour), time.Now().Add(4*day), open.ID)
	c.SendLifecycleSignals(f.ctx)
	if n := f.sent(model.EventSeatInvitePending, lic.ID); n != 2 {
		t.Fatalf("after a re-invite: %d events in all, want 2", n)
	}
}

func TestLifecycleSignal_LimitReached(t *testing.T) {
	f := newSignalFixture(t)
	setNotify(t, f.s, limitReachedEmail, "")
	prod := f.product(true)
	pl := f.plan(prod, "standard", 1, 7)
	lic := f.license(pl, day)
	lic.Product = prod
	svc := &LicenseService{store: f.s, logger: slog.Default(), webhook: NewWebhookService(f.s, slog.Default(), time.Second, 1, true),
		email: NewEmailService("127.0.0.1", "1", "", "", "keygate@test.local", slog.Default(), f.s)}
	queued := func(l *model.License) int {
		return f.count("SELECT count(*) FROM email_queue WHERE to_addr = ?", l.Email)
	}

	svc.NotifyLimitReached(f.ctx, lic, "", 1, 1)
	svc.NotifyLimitReached(f.ctx, lic, "", 1, 1)
	if n := f.sent(model.EventActivationLimitReached, lic.ID); n != 1 {
		t.Fatalf("%d limit events over two refusals, want 1", n)
	}
	if n := queued(lic); n != 0 {
		t.Fatalf("the limit email is off until turned on, yet %d were queued", n)
	}

	setNotify(t, f.s, limitReachedEmail, "true")
	other := f.license(pl, day)
	other.Product = prod
	svc.NotifyLimitReached(f.ctx, other, "", 1, 1)
	svc.NotifyLimitReached(f.ctx, other, "", 1, 1)
	if n := queued(other); n != 1 {
		t.Fatalf("turned on: %d emails over two refusals, want 1", n)
	}
	// The mail failed for good and the queue reopened its claim: a
	// bouncing address is not mailed again on the next refusal, and the
	// event does not go again either.
	f.exec("UPDATE notifications SET sent_at = NULL, claimed_at = 'epoch' WHERE license_id = ? AND tag LIKE 'signal_limit_reached_email_%'", other.ID)
	svc.NotifyLimitReached(f.ctx, other, "", 1, 1)
	if n, h := queued(other), f.sent(model.EventActivationLimitReached, other.ID); n != 1 || h != 1 {
		t.Fatalf("after a failed mail: %d emails (want 1), %d events (want 1)", n, h)
	}

	// A notice sent in the week bucket before still counts: refusals
	// either side of a bucket edge are one notice.
	setNotify(t, f.s, limitReachedEmail, "false")
	edge := f.license(pl, day)
	edge.Product = prod
	f.exec("INSERT INTO notifications (id, license_id, tag, sent_at, claimed_at) VALUES (gen_random_uuid()::text, ?, 'signal_limit_reached_hook_0', now() - interval '1 day', now() - interval '1 day')", edge.ID)
	svc.NotifyLimitReached(f.ctx, edge, "", 1, 1)
	if n := f.sent(model.EventActivationLimitReached, edge.ID); n != 0 {
		t.Fatalf("a notice sent a day ago, in the bucket before: %d new events, want 0", n)
	}

	// The email switched on after this week's event still mails.
	setNotify(t, f.s, limitReachedEmail, "true")
	svc.NotifyLimitReached(f.ctx, edge, "", 1, 1)
	if n := queued(edge); n != 1 {
		t.Fatalf("email turned on after the event: %d emails, want 1", n)
	}

	// A member's key: the event names the seat.
	member := f.license(pl, day)
	member.Product = prod
	svc.NotifyLimitReached(f.ctx, member, "seat-x", 1, 1)
	if n := f.count("SELECT count(*) FROM webhook_deliveries WHERE event = ? AND payload->'data'->>'seat_id' = 'seat-x' AND payload->'data'->>'license_id' = ?", model.EventActivationLimitReached, member.ID); n != 1 {
		t.Fatalf("member refusal: %d events naming the seat, want 1", n)
	}

	// A plan that allows no devices refuses every activation; that is
	// not the limit being reached.
	none := f.license(f.plan(prod, "standard", 0, 7), day)
	none.Product = prod
	svc.NotifyLimitReached(f.ctx, none, "", 0, 0)
	if n := f.count("SELECT count(*) FROM notifications WHERE license_id = ?", none.ID); n != 0 {
		t.Fatalf("a no-device plan recorded %d limit notices", n)
	}

	// No listener and the email off: nothing is recorded, so turning
	// either on later still tells the next refusal.
	setNotify(t, f.s, limitReachedEmail, "false")
	quiet := f.license(f.plan(f.product(false), "standard", 1, 7), day)
	svc.NotifyLimitReached(f.ctx, quiet, "", 1, 1)
	if n := f.count("SELECT count(*) FROM notifications WHERE license_id = ?", quiet.ID); n != 0 {
		t.Fatalf("recorded %d claims with no one to tell", n)
	}
}

// A refused activation sends the signal (off the request path).
func TestLifecycleSignal_LimitReachedFromActivate(t *testing.T) {
	f := newSignalFixture(t)
	prod := f.product(true)
	lic := f.license(f.plan(prod, "standard", 1, 7), day)
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	ls := NewLicenseService(f.s, priv, slog.Default(), nil, NewWebhookService(f.s, slog.Default(), time.Second, 1, true))
	if _, err := ls.Activate(f.ctx, ActivateInput{LicenseKey: lic.LicenseKey, Identifier: "first", IdentifierType: "device"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ls.Activate(f.ctx, ActivateInput{LicenseKey: lic.LicenseKey, Identifier: "second", IdentifierType: "device"}); err == nil {
		t.Fatal("the second device should be refused at the limit")
	}
	for i := 0; i < 50 && f.sent(model.EventActivationLimitReached, lic.ID) == 0; i++ {
		time.Sleep(100 * time.Millisecond)
	}
	if n := f.sent(model.EventActivationLimitReached, lic.ID); n != 1 {
		t.Fatalf("refused activation: %d limit events, want 1", n)
	}
}

// A floating licence's own session cap is the same "every slot this
// licence allows is in use" condition as a device-bound activation's
// limit, so a refused checkout must send the same signal -- not
// nothing, which is what happened before FloatingService was wired to
// notifyLimitReached.
func TestLifecycleSignal_LimitReachedFromFloatingCheckOut(t *testing.T) {
	f := newSignalFixture(t)
	prod := f.product(true)
	plan := f.plan(prod, "floating", 1, 7)
	f.exec("UPDATE plans SET floating_timeout = 30 WHERE id = ?", plan.ID)
	lic := f.license(plan, day)

	fs := NewFloatingService(f.s, slog.Default(), nil)
	fs.SetWebhook(NewWebhookService(f.s, slog.Default(), time.Second, 1, true))
	if _, err := fs.CheckOut(f.ctx, CheckOutInput{LicenseKey: lic.LicenseKey, Identifier: "first"}); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.CheckOut(f.ctx, CheckOutInput{LicenseKey: lic.LicenseKey, Identifier: "second"}); err == nil {
		t.Fatal("the second checkout should be refused at the session limit")
	}
	for i := 0; i < 50 && f.sent(model.EventActivationLimitReached, lic.ID) == 0; i++ {
		time.Sleep(100 * time.Millisecond)
	}
	if n := f.sent(model.EventActivationLimitReached, lic.ID); n != 1 {
		t.Fatalf("refused floating checkout: %d limit events, want 1", n)
	}
}

// The limit email is new mail: off unless an admin turns it on.
func TestNotifyEnabled_DefaultOff(t *testing.T) {
	s := openNotifyStore(t)
	e := NewEmailService("", "", "", "", "", slog.Default(), s)
	for _, tc := range []struct {
		value string
		want  bool
	}{{"", false}, {"true", true}, {"false", false}} {
		setNotify(t, s, limitReachedEmail, tc.value)
		if got := e.NotifyEnabled(limitReachedEmail); got != tc.want {
			t.Fatalf("value %q: NotifyEnabled = %v, want %v", tc.value, got, tc.want)
		}
	}
}
