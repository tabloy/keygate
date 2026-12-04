package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/tabloy/keygate/internal/model"
	"github.com/tabloy/keygate/internal/store"
)

// followupFixture is a product with one plan and helpers to make
// licences on it. Every finder is global, so each test looks only for
// its own licence ids in the results.
type followupFixture struct {
	t       *testing.T
	s       *store.Store
	ctx     context.Context
	product *model.Product
	plan    *model.Plan
}

func newFollowupFixture(t *testing.T, s *store.Store, selfSignup bool) *followupFixture {
	t.Helper()
	ctx := context.Background()
	sfx := uuid.NewString()[:8]
	product := &model.Product{Name: "Followup " + sfx, Slug: "followup-" + sfx, Type: "desktop"}
	if err := s.CreateProduct(ctx, product); err != nil {
		t.Fatalf("create product: %v", err)
	}
	plan := &model.Plan{
		ProductID: product.ID, Name: "Free", Slug: "free-" + sfx,
		LicenseType: "subscription", LicenseModel: "standard", MaxActivations: 3, SelfSignup: selfSignup,
	}
	if err := s.CreatePlan(ctx, plan); err != nil {
		t.Fatalf("create plan: %v", err)
	}
	return &followupFixture{t: t, s: s, ctx: ctx, product: product, plan: plan}
}

func (f *followupFixture) license(email, status string, createdAgo time.Duration) *model.License {
	f.t.Helper()
	lic := &model.License{
		ProductID: f.product.ID, PlanID: f.plan.ID, Email: email,
		LicenseKey: "KEY-" + uuid.NewString(), Status: status,
	}
	if err := f.s.CreateLicense(f.ctx, lic); err != nil {
		f.t.Fatalf("create license: %v", err)
	}
	f.exec("UPDATE licenses SET created_at = now() - ?::interval WHERE id = ?", createdAgo.String(), lic.ID)
	return lic
}

func (f *followupFixture) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.s.DB.NewRaw(q, args...).Exec(f.ctx); err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
}

func (f *followupFixture) activate(licID string, lastVerifiedAgo time.Duration) {
	f.t.Helper()
	f.exec(`INSERT INTO activations (id, license_id, identifier, identifier_type, last_verified)
		VALUES (?, ?, ?, 'device', now() - ?::interval)`, uuid.NewString(), licID, uuid.NewString(), lastVerifiedAgo.String())
}

func has(cands []*store.FollowupCandidate, licID string) bool {
	for _, c := range cands {
		if c.LicenseID == licID {
			return true
		}
	}
	return false
}

const day = 24 * time.Hour

func TestFollowup_NotInstalled(t *testing.T) {
	s := setupTestDB(t)
	defer s.Close()
	f := newFollowupFixture(t, s, false)
	now := time.Now()
	due := f.license("ni-due-"+uuid.NewString()[:6]+"@example.com", model.StatusActive, 3*day+time.Hour)
	early := f.license("ni-early-"+uuid.NewString()[:6]+"@example.com", model.StatusActive, 2*day)
	stale := f.license("ni-stale-"+uuid.NewString()[:6]+"@example.com", model.StatusActive, 6*day)
	installed := f.license("ni-inst-"+uuid.NewString()[:6]+"@example.com", model.StatusActive, 3*day+time.Hour)
	f.activate(installed.ID, time.Hour)
	optedOut := f.license("ni-no-"+uuid.NewString()[:6]+"@example.com", model.StatusActive, 3*day+time.Hour)
	if _, err := s.SetEmailPreference(f.ctx, optedOut.Email, f.product.ID, model.EmailCategoryReminders, "no", "test"); err != nil {
		t.Fatal(err)
	}

	cands, err := s.NotInstalledCandidates(f.ctx, 3, now, 48*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if !has(cands, due.ID) {
		t.Error("a licence 3 days old and never installed is not a candidate")
	}
	for name, l := range map[string]*model.License{"2 days old": early, "past the freshness window": stale, "installed": installed, "opted out": optedOut} {
		if has(cands, l.ID) {
			t.Errorf("%s licence is a candidate", name)
		}
	}

	// The trigger stamps the first install; a later uninstall does not
	// make the licence "never installed" again.
	var first *time.Time
	if err := s.DB.NewRaw("SELECT first_activated_at FROM licenses WHERE id = ?", installed.ID).Scan(f.ctx, &first); err != nil || first == nil {
		t.Fatalf("first_activated_at not stamped by the trigger: %v %v", first, err)
	}
	f.exec("DELETE FROM activations WHERE license_id = ?", installed.ID)
	cands, _ = s.NotInstalledCandidates(f.ctx, 3, now, 48*time.Hour)
	if has(cands, installed.ID) {
		t.Error("a licence whose device was removed counts as never installed")
	}
}

func TestFollowup_WentQuietRespectsCheckInInterval(t *testing.T) {
	s := setupTestDB(t)
	defer s.Close()
	f := newFollowupFixture(t, s, false)
	now := time.Now()
	quiet := f.license("wq-"+uuid.NewString()[:6]+"@example.com", model.StatusActive, 60*day)
	f.activate(quiet.ID, 15*day)
	f.activate(quiet.ID, 15*day+time.Hour)
	alive := f.license("wq-alive-"+uuid.NewString()[:6]+"@example.com", model.StatusActive, 60*day)
	f.activate(alive.ID, 15*day)
	f.activate(alive.ID, time.Hour) // one device still checks in

	cands, err := s.WentQuietCandidates(f.ctx, 14, now, 48*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if !has(cands, quiet.ID) {
		t.Error("every device silent 15 days: not a candidate")
	}
	if has(cands, alive.ID) {
		t.Error("a licence with a device still checking in is a candidate")
	}
	// Clients that check in monthly are not quiet after a fortnight.
	f.exec("UPDATE plans SET token_ttl_days = 30 WHERE id = ?", f.plan.ID)
	cands, _ = s.WentQuietCandidates(f.ctx, 14, now, 48*time.Hour)
	if has(cands, quiet.ID) {
		t.Error("a 30-day check-in plan counted as quiet after 15 days")
	}
}

func TestFollowup_InvitePending(t *testing.T) {
	s := setupTestDB(t)
	defer s.Close()
	f := newFollowupFixture(t, s, false)
	now := time.Now()
	lic := f.license("owner-"+uuid.NewString()[:6]+"@example.com", model.StatusActive, 30*day)
	pending, accepted := uuid.NewString(), uuid.NewString()
	f.exec(`INSERT INTO seats (id, license_id, email, invited_at, invite_token_hash, invite_expires_at)
		VALUES (?, ?, ?, now() - interval '5 days 1 hour', ?, now() + interval '2 days')`,
		pending, lic.ID, "invitee-"+uuid.NewString()[:6]+"@example.com", uuid.NewString())
	f.exec(`INSERT INTO seats (id, license_id, email, invited_at, accepted_at)
		VALUES (?, ?, ?, now() - interval '5 days 1 hour', now())`,
		accepted, lic.ID, "accepted-"+uuid.NewString()[:6]+"@example.com")
	cands, err := s.InvitePendingCandidates(f.ctx, 5, now, 48*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	var seats []string
	for _, c := range cands {
		if c.LicenseID == lic.ID {
			seats = append(seats, c.SeatID)
		}
	}
	if len(seats) != 1 || seats[0] != pending {
		t.Fatalf("candidates for this licence = %v, want only the pending invite", seats)
	}
}

func TestFollowup_UpgradeAudience(t *testing.T) {
	s := setupTestDB(t)
	defer s.Close()
	f := newFollowupFixture(t, s, true)
	now := time.Now()
	mk := func(tag string) *model.License {
		l := f.license("up-"+tag+"-"+uuid.NewString()[:6]+"@example.com", model.StatusActive, 40*day)
		// Every licence gets a subscription row, a free one included.
		if err := store.SyncLicenseSubscriptionIn(f.ctx, s.DB, l.ID, f.plan, model.StatusActive, nil); err != nil {
			t.Fatal(err)
		}
		f.activate(l.ID, time.Hour)
		f.exec("UPDATE licenses SET first_activated_at = now() - interval '30 days 1 hour' WHERE id = ?", l.ID)
		return l
	}
	yes, never, no := mk("yes"), mk("never"), mk("no")
	if _, err := s.SetEmailPreference(f.ctx, yes.Email, f.product.ID, model.EmailCategoryNews, "yes", "signup"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetEmailPreference(f.ctx, no.Email, f.product.ID, model.EmailCategoryNews, "no", "portal"); err != nil {
		t.Fatal(err)
	}
	cons, err := s.UpgradeCandidates(f.ctx, 30, store.AudienceConsented, now, 48*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if !has(cons, yes.ID) || has(cons, never.ID) || has(cons, no.ID) {
		t.Errorf("consented audience: yes=%v never=%v no=%v, want true false false", has(cons, yes.ID), has(cons, never.ID), has(cons, no.ID))
	}
	cust, err := s.UpgradeCandidates(f.ctx, 30, store.AudienceCustomers, now, 48*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if !has(cust, yes.ID) || !has(cust, never.ID) || has(cust, no.ID) {
		t.Errorf("customers audience: yes=%v never=%v no=%v, want true true false", has(cust, yes.ID), has(cust, never.ID), has(cust, no.ID))
	}
	// A paid subscription takes the licence out.
	f.exec("UPDATE subscriptions SET payment_provider = 'stripe' WHERE license_id = ?", yes.ID)
	cust, _ = s.UpgradeCandidates(f.ctx, 30, store.AudienceCustomers, now, 48*time.Hour)
	if has(cust, yes.ID) {
		t.Error("a licence with a paid subscription is still offered the upgrade")
	}
}

func TestFollowup_WinbackNeedsYesAndEndedAtTrigger(t *testing.T) {
	s := setupTestDB(t)
	defer s.Close()
	f := newFollowupFixture(t, s, false)
	now := time.Now()
	yes := f.license("wb-yes-"+uuid.NewString()[:6]+"@example.com", model.StatusActive, 100*day)
	never := f.license("wb-never-"+uuid.NewString()[:6]+"@example.com", model.StatusActive, 100*day)
	for _, l := range []*model.License{yes, never} {
		f.exec("UPDATE licenses SET status = 'expired' WHERE id = ?", l.ID)
		var ended *time.Time
		if err := s.DB.NewRaw("SELECT ended_at FROM licenses WHERE id = ?", l.ID).Scan(f.ctx, &ended); err != nil || ended == nil {
			t.Fatalf("ended_at not stamped on expiry: %v %v", ended, err)
		}
		f.exec("UPDATE licenses SET ended_at = now() - interval '30 days 1 hour' WHERE id = ?", l.ID)
	}
	if _, err := s.SetEmailPreference(f.ctx, yes.Email, f.product.ID, model.EmailCategoryNews, "yes", "signup"); err != nil {
		t.Fatal(err)
	}
	cands, err := s.WinbackCandidates(f.ctx, 30, now, 48*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if !has(cands, yes.ID) || has(cands, never.ID) {
		t.Errorf("yes=%v never=%v, want true false", has(cands, yes.ID), has(cands, never.ID))
	}
	// Back as a customer: the end date clears.
	f.exec("UPDATE licenses SET status = 'active' WHERE id = ?", yes.ID)
	var ended *time.Time
	_ = s.DB.NewRaw("SELECT ended_at FROM licenses WHERE id = ?", yes.ID).Scan(f.ctx, &ended)
	if ended != nil {
		t.Error("ended_at kept after the licence came back")
	}
}

func TestFollowup_ReleaseRecipientsOnePerPerson(t *testing.T) {
	s := setupTestDB(t)
	defer s.Close()
	f := newFollowupFixture(t, s, false)
	email := "rel-" + uuid.NewString()[:6] + "@example.com"
	a := f.license(email, model.StatusActive, 10*day)
	f.license(email, model.StatusActive, 5*day)
	relID := uuid.NewString()
	f.exec(`INSERT INTO releases (id, product_id, version, status, channel, published_at)
		VALUES (?, ?, '1.2.3', 'published', 'stable', now() - interval '1 hour')`, relID, f.product.ID)
	rels, err := s.ReleasesToAnnounce(f.ctx, time.Now(), 7*day)
	if err != nil {
		t.Fatal(err)
	}
	var rel *store.ReleaseForNews
	for _, r := range rels {
		if r.ID == relID {
			rel = r
		}
	}
	if rel == nil {
		t.Fatal("published stable release not found")
	}
	if _, err := s.SetEmailPreference(f.ctx, email, f.product.ID, model.EmailCategoryNews, "yes", "signup"); err != nil {
		t.Fatal(err)
	}
	got, err := s.ReleaseRecipients(f.ctx, rel, store.AudienceConsented, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].LicenseID != a.ID || got[0].Version != "1.2.3" {
		t.Fatalf("recipients = %d (first licence %v), want one, the older licence", len(got), got)
	}
	// Once queued, the person is not picked again.
	key := store.ReleaseDedupePrefix(rel.ID, rel.ProductID) + email
	fu := &model.EmailFollowup{Kind: model.NewsRelease, DedupeKey: &key, LicenseID: a.ID, ProductID: f.product.ID, ReleaseID: rel.ID, Email: email}
	if err := s.EnqueueFollowup(f.ctx, fu, email, "s", "b", nil); err != nil {
		t.Fatal(err)
	}
	got, _ = s.ReleaseRecipients(f.ctx, rel, store.AudienceConsented, 100)
	if len(got) != 0 {
		t.Fatalf("recipient picked again after the email was queued")
	}
}

func TestFollowup_EnqueueOnceWithHeadersAndRecheck(t *testing.T) {
	s := setupTestDB(t)
	defer s.Close()
	f := newFollowupFixture(t, s, false)
	lic := f.license("eq-"+uuid.NewString()[:6]+"@example.com", model.StatusActive, 3*day)
	key := "followup_not_installed:" + lic.ID + ":3"
	mk := func() *model.EmailFollowup {
		k := key
		return &model.EmailFollowup{Kind: model.FollowupNotInstalled, DedupeKey: &k, LicenseID: lic.ID, ProductID: f.product.ID, Email: lic.Email}
	}
	first := mk()
	hdr := map[string]string{"List-Unsubscribe": "<https://example.com/u>"}
	if err := s.EnqueueFollowup(f.ctx, first, lic.Email, "subj", "body", hdr); err != nil {
		t.Fatal(err)
	}
	if err := s.EnqueueFollowup(f.ctx, mk(), lic.Email, "subj", "body", hdr); !errors.Is(err, store.ErrFollowupAlreadySent) {
		t.Fatalf("second enqueue = %v, want ErrFollowupAlreadySent", err)
	}
	var n int
	if err := s.DB.NewRaw("SELECT count(*) FROM email_queue WHERE followup_id = ?", first.ID).Scan(f.ctx, &n); err != nil || n != 1 {
		t.Fatalf("queued rows = %d, %v; want 1", n, err)
	}
	// Read back the way the queue worker reads a claimed row.
	var q []store.QueuedEmail
	if err := s.DB.NewRaw("SELECT id, to_addr, subject, body, attempts, max_attempts, status, next_retry, error, claim_token, followup_id, headers FROM email_queue WHERE followup_id = ?", first.ID).Scan(f.ctx, &q); err != nil || len(q) != 1 {
		t.Fatalf("read queued row: %v", err)
	}
	if q[0].FollowupID != first.ID || q[0].Headers["List-Unsubscribe"] != hdr["List-Unsubscribe"] {
		t.Fatalf("queued row followup_id=%q headers=%v", q[0].FollowupID, q[0].Headers)
	}

	stored, err := s.GetFollowup(f.ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ok, why, err := s.FollowupStillDue(f.ctx, stored); err != nil || !ok {
		t.Fatalf("still due = %v (%s), %v; want true", ok, why, err)
	}
	f.activate(lic.ID, 0)
	if ok, why, _ := s.FollowupStillDue(f.ctx, stored); ok {
		t.Fatal("a licence installed since queueing is still due")
	} else if why == "" {
		t.Fatal("no reason given for dropping")
	}
	// An address changed since queueing drops even a manual send.
	f.exec("DELETE FROM activations WHERE license_id = ?", lic.ID)
	f.exec("UPDATE licenses SET first_activated_at = NULL, email = 'someone-else@example.com' WHERE id = ?", lic.ID)
	stored.Manual = true
	if ok, _, _ := s.FollowupStillDue(f.ctx, stored); ok {
		t.Fatal("mail queued for the old address is still due after the address changed")
	}
}

func TestFollowup_LimitEmailOncePerWindow(t *testing.T) {
	s := setupTestDB(t)
	defer s.Close()
	f := newFollowupFixture(t, s, false)
	lic := f.license("lim-"+uuid.NewString()[:6]+"@example.com", model.StatusActive, day)
	mk := func() *model.EmailFollowup {
		return &model.EmailFollowup{Kind: model.FollowupLimitReached, LicenseID: lic.ID, ProductID: f.product.ID, Email: lic.Email}
	}
	if err := s.EnqueueFollowupUnlessRecent(f.ctx, mk(), 7*day, lic.Email, "s", "b", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.EnqueueFollowupUnlessRecent(f.ctx, mk(), 7*day, lic.Email, "s", "b", nil); !errors.Is(err, store.ErrFollowupAlreadySent) {
		t.Fatalf("second limit email in the window = %v, want ErrFollowupAlreadySent", err)
	}
	f.exec("UPDATE email_followups SET created_at = now() - interval '8 days' WHERE license_id = ?", lic.ID)
	if err := s.EnqueueFollowupUnlessRecent(f.ctx, mk(), 7*day, lic.Email, "s", "b", nil); err != nil {
		t.Fatalf("limit email after the window: %v", err)
	}
}

func TestFollowup_PreferencesFollowEmailChange(t *testing.T) {
	s := setupTestDB(t)
	defer s.Close()
	f := newFollowupFixture(t, s, false)
	old := "Pref-" + uuid.NewString()[:6] + "@Example.com"
	lic := f.license(old, model.StatusActive, day)
	changed, err := s.SetEmailPreference(f.ctx, old, f.product.ID, model.EmailCategoryNews, "no", "unsubscribe")
	if err != nil || !changed {
		t.Fatalf("set preference: %v %v", changed, err)
	}
	if changed, _ := s.SetEmailPreference(f.ctx, old, f.product.ID, model.EmailCategoryNews, "no", "unsubscribe"); changed {
		t.Error("setting the same answer again reports a change")
	}
	newEmail := "pref-new-" + uuid.NewString()[:6] + "@example.com"
	f.exec("UPDATE licenses SET email = ? WHERE id = ?", newEmail, lic.ID)
	p, err := s.GetEmailPreference(f.ctx, newEmail, f.product.ID, model.EmailCategoryNews)
	if err != nil || p == nil || p.State != "no" {
		t.Fatalf("preference at the new address = %+v, %v; want the 'no' carried over", p, err)
	}
}
