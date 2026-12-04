package service

import (
	"context"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/tabloy/keygate/internal/model"
	"github.com/tabloy/keygate/internal/store"
	"github.com/tabloy/keygate/internal/testsupport"
)

type followupSvcFixture struct {
	t    *testing.T
	s    *store.Store
	ctx  context.Context
	prod *model.Product
	plan *model.Plan
	mail *mailCatcher
	c    *ExpiryChecker
}

func newFollowupSvcFixture(t *testing.T) *followupSvcFixture {
	t.Helper()
	s := openNotifyStore(t)
	testsupport.LockSettings(t, s.DB)
	ctx := context.Background()
	sfx := uuid.NewString()[:8]
	f := &followupSvcFixture{t: t, s: s, ctx: ctx, mail: newMailCatcher(t)}
	f.prod = &model.Product{Name: "Follow App " + sfx, Slug: "follow-" + sfx, Type: "desktop"}
	if err := s.CreateProduct(ctx, f.prod); err != nil {
		t.Fatal(err)
	}
	f.plan = &model.Plan{ProductID: f.prod.ID, Name: "Std", Slug: "std-" + sfx, LicenseType: "subscription",
		LicenseModel: "standard", MaxActivations: 1}
	if err := s.CreatePlan(ctx, f.plan); err != nil {
		t.Fatal(err)
	}
	host, port, _ := net.SplitHostPort(f.mail.addr)
	email := NewEmailService(host, port, "", "", "keygate@test.local", slog.Default(), s)
	email.SetBaseURL("https://kg.example.com")
	f.c = NewExpiryChecker(s, email, nil, slog.Default())
	return f
}

func (f *followupSvcFixture) license(createdAgo time.Duration) *model.License {
	f.t.Helper()
	lic := &model.License{ProductID: f.prod.ID, PlanID: f.plan.ID, Email: "fu-" + uuid.NewString()[:8] + "@example.com",
		LicenseKey: "KEY-" + uuid.NewString(), Status: model.StatusActive}
	if err := f.s.CreateLicense(f.ctx, lic); err != nil {
		f.t.Fatal(err)
	}
	f.exec("UPDATE licenses SET created_at = now() - ?::interval WHERE id = ?", createdAgo.String(), lic.ID)
	return lic
}

func (f *followupSvcFixture) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.s.DB.NewRaw(q, args...).Exec(f.ctx); err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
}

func (f *followupSvcFixture) queuedFor(to string) int {
	f.t.Helper()
	var n int
	if err := f.s.DB.NewRaw("SELECT count(*) FROM email_queue WHERE to_addr = ?", to).Scan(f.ctx, &n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *followupSvcFixture) followupStatus(licID string) string {
	f.t.Helper()
	var st string
	if err := f.s.DB.NewRaw("SELECT status FROM email_followups WHERE license_id = ? AND channel = 'email' ORDER BY created_at DESC LIMIT 1", licID).Scan(f.ctx, &st); err != nil {
		f.t.Fatal(err)
	}
	return st
}

// drain sends what is queued; other tests' mail may go too.
func (f *followupSvcFixture) drain() {
	for range 10 {
		f.c.email.processQueue(f.ctx, f.s)
	}
}

const svcDay = 24 * time.Hour

// Off until switched on; once on, sent once, with the unsubscribe link
// and the one-click headers on an https site.
func TestFollowupSweep_OffByDefaultThenOnce(t *testing.T) {
	f := newFollowupSvcFixture(t)
	lic := f.license(3*svcDay + time.Hour)
	_ = f.s.DeleteSetting(f.ctx, FollowupSettingPrefix+model.FollowupNotInstalled)

	f.c.SendFollowUps(f.ctx, time.Now())
	if n := f.queuedFor(lic.Email); n != 0 {
		t.Fatalf("switch never set: %d queued, want 0", n)
	}
	testsupport.SetSetting(t, f.s.DB, FollowupSettingPrefix+model.FollowupNotInstalled, "true")
	f.c.SendFollowUps(f.ctx, time.Now())
	f.c.SendFollowUps(f.ctx, time.Now())
	if n := f.queuedFor(lic.Email); n != 1 {
		t.Fatalf("switched on, two runs: %d queued, want 1", n)
	}
	f.drain()
	body := f.mail.body(lic.Email)
	if body == "" {
		t.Fatal("the follow-up was not delivered")
	}
	for _, want := range []string{"Getting started with", "List-Unsubscribe: <https://kg.example.com/api/v1/email/unsubscribe?t=",
		"List-Unsubscribe-Post: List-Unsubscribe=One-Click", "https://kg.example.com/email-preferences?t="} {
		if !strings.Contains(body, want) {
			t.Errorf("delivered mail lacks %q", want)
		}
	}
	if st := f.followupStatus(lic.ID); st != model.FollowupSent {
		t.Fatalf("follow-up status %q, want sent", st)
	}
}

// Installed between queueing and sending: dropped, not sent.
func TestFollowupSweep_DroppedWhenNoLongerTrue(t *testing.T) {
	f := newFollowupSvcFixture(t)
	testsupport.SetSetting(t, f.s.DB, FollowupSettingPrefix+model.FollowupNotInstalled, "true")
	installed := f.license(3*svcDay + time.Hour)
	switchedOff := f.license(3*svcDay + time.Hour)
	f.c.SendFollowUps(f.ctx, time.Now())
	if f.queuedFor(installed.Email) != 1 || f.queuedFor(switchedOff.Email) != 1 {
		t.Fatal("follow-ups not queued")
	}
	f.exec(`INSERT INTO activations (id, license_id, identifier, identifier_type) VALUES (?, ?, 'dev-1', 'device')`, uuid.NewString(), installed.ID)
	// The customer said no to reminders after it was queued.
	if _, err := f.s.SetEmailPreference(f.ctx, switchedOff.Email, f.prod.ID, model.EmailCategoryReminders, "no", "unsubscribe"); err != nil {
		t.Fatal(err)
	}
	f.drain()
	for _, l := range []*model.License{installed, switchedOff} {
		if f.mail.body(l.Email) != "" {
			t.Errorf("%s: mail sent although it no longer applied", l.Email)
		}
		if st := f.followupStatus(l.ID); st != model.FollowupDropped {
			t.Errorf("%s: status %q, want dropped", l.Email, st)
		}
	}
}

// Turning the email off stops what is already queued.
func TestFollowupSweep_SwitchOffStopsQueued(t *testing.T) {
	f := newFollowupSvcFixture(t)
	testsupport.SetSetting(t, f.s.DB, FollowupSettingPrefix+model.FollowupNotInstalled, "true")
	lic := f.license(3*svcDay + time.Hour)
	f.c.SendFollowUps(f.ctx, time.Now())
	testsupport.SetSetting(t, f.s.DB, FollowupSettingPrefix+model.FollowupNotInstalled, "false")
	f.drain()
	if f.mail.body(lic.Email) != "" {
		t.Fatal("sent after the email was switched off")
	}
	if st := f.followupStatus(lic.ID); st != model.FollowupDropped {
		t.Fatalf("status %q, want dropped", st)
	}
}

func TestUnsubscribeTokenRoundTripAndTamper(t *testing.T) {
	f := newFollowupSvcFixture(t)
	tok, err := f.c.email.UnsubscribeToken(f.ctx, " Someone@Example.com ", f.prod.ID, model.EmailCategoryNews)
	if err != nil {
		t.Fatal(err)
	}
	email, pid, cat, err := f.c.email.ParseUnsubscribeToken(f.ctx, tok)
	if err != nil || email != "someone@example.com" || pid != f.prod.ID || cat != model.EmailCategoryNews {
		t.Fatalf("round trip = %q %q %q %v", email, pid, cat, err)
	}
	// Change the category inside the payload: the signature must fail.
	other, _ := f.c.email.UnsubscribeToken(f.ctx, "someone@example.com", f.prod.ID, model.EmailCategoryReminders)
	forged := strings.SplitN(other, ".", 2)[0] + "." + strings.SplitN(tok, ".", 2)[1]
	if _, _, _, err := f.c.email.ParseUnsubscribeToken(f.ctx, forged); err != ErrBadUnsubscribeToken {
		t.Fatalf("forged token = %v, want ErrBadUnsubscribeToken", err)
	}
	for _, bad := range []string{"", "x", "a.b", tok + "x"} {
		if _, _, _, err := f.c.email.ParseUnsubscribeToken(f.ctx, bad); err != ErrBadUnsubscribeToken {
			t.Errorf("token %q = %v, want ErrBadUnsubscribeToken", bad, err)
		}
	}
}

// The limit email: on by default, once per window, off when switched off.
func TestLimitNotifier(t *testing.T) {
	f := newFollowupSvcFixture(t)
	n := NewLimitNotifier(f.s, f.c.email, nil, slog.Default())
	lic := f.license(svcDay)
	full, err := f.s.FindLicenseByID(f.ctx, lic.ID)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.s.DeleteSetting(f.ctx, NotifySettingKey(model.FollowupLimitReached))
	n.notify(f.ctx, full, 1, time.Now())
	n.notify(f.ctx, full, 1, time.Now())
	if q := f.queuedFor(lic.Email); q != 1 {
		t.Fatalf("two refusals: %d queued, want 1", q)
	}
	other := f.license(svcDay)
	full2, _ := f.s.FindLicenseByID(f.ctx, other.ID)
	testsupport.SetSetting(t, f.s.DB, NotifySettingKey(model.FollowupLimitReached), "false")
	n.notify(f.ctx, full2, 1, time.Now())
	if q := f.queuedFor(other.Email); q != 0 {
		t.Fatalf("switched off: %d queued, want 0", q)
	}
}

// A hand-send over a "no" needs the override; win-back needs a yes.
func TestManualFollowupRules(t *testing.T) {
	f := newFollowupSvcFixture(t)
	lic := f.license(5 * svcDay)
	full, _ := f.s.FindLicenseByID(f.ctx, lic.ID)
	if _, err := f.s.SetEmailPreference(f.ctx, lic.Email, f.prod.ID, model.EmailCategoryReminders, "no", "portal"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.SendManualFollowup(f.ctx, ManualFollowup{Kind: model.FollowupNotInstalled, License: full}); err != ErrFollowupOptedOut {
		t.Fatalf("no override = %v, want ErrFollowupOptedOut", err)
	}
	fu, err := f.c.SendManualFollowup(f.ctx, ManualFollowup{Kind: model.FollowupNotInstalled, License: full, Override: true, ActorID: "admin-1"})
	if err != nil || !fu.Manual || !fu.Override {
		t.Fatalf("override send = %+v, %v", fu, err)
	}
	// It goes out: the admin's confirmed override is honoured at send time.
	f.drain()
	if f.mail.body(lic.Email) == "" {
		t.Fatal("confirmed hand-send was not delivered")
	}
	f.exec("UPDATE licenses SET status = 'expired' WHERE id = ?", lic.ID)
	full, _ = f.s.FindLicenseByID(f.ctx, lic.ID)
	if _, err := f.c.SendManualFollowup(f.ctx, ManualFollowup{Kind: model.NewsWinback, License: full, Override: true}); err != ErrFollowupNeedsYes {
		t.Fatalf("win-back without a yes = %v, want ErrFollowupNeedsYes", err)
	}
	if _, err := f.c.SendManualFollowup(f.ctx, ManualFollowup{Kind: model.FollowupWentQuiet, License: full}); err != ErrFollowupNotApplicable {
		t.Fatalf("went-quiet with no installs = %v, want ErrFollowupNotApplicable", err)
	}
}
