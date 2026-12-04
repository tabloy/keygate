package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/uptrace/bun"

	"github.com/tabloy/keygate/internal/model"
)

// Follow-up emails: the queries behind the hourly sweep, the once-only
// record, people's email preferences and the per-customer history.
// Every finder takes now, so a test can place a trigger exactly.

// Audiences for the news emails.
const (
	// AudienceConsented: only people who said yes.
	AudienceConsented = "consented"
	// AudienceCustomers: every current customer who has not said no.
	AudienceCustomers = "customers"
)

// FollowupCandidate is one person a sweep may write to about one
// licence (or one team invite).
type FollowupCandidate struct {
	LicenseID   string `bun:"license_id"`
	ProductID   string `bun:"product_id"`
	ProductName string `bun:"product_name"`
	PlanName    string `bun:"plan_name"`
	Email       string `bun:"email"`
	SeatID      string `bun:"seat_id"`
	ReleaseID   string `bun:"release_id"`
	Version     string `bun:"version"`
	// At is the moment that triggered it: the licence's creation, its
	// newest check-in, the invite, the first install, or the end.
	At        time.Time `bun:"at"`
	QuietDays int       `bun:"quiet_days"`
}

// NormalizeEmail is the form email_preferences and the follow-up
// records keep an address in.
func NormalizeEmail(e string) string { return normalizeEmail(e) }

// prefIs is a SQL test that the person behind emailExpr has the given
// answer for the category on the licence's product.
func prefIs(emailExpr, productExpr, category, state string) string {
	return fmt.Sprintf(`EXISTS (SELECT 1 FROM email_preferences ep WHERE ep.email = lower(btrim(%s)) AND ep.product_id = %s AND ep.category = '%s' AND ep.state = '%s')`,
		emailExpr, productExpr, category, state)
}

// manualRecently is a SQL test that the same kind went to this licence
// by hand in the last 7 days, so the sweep does not repeat it.
func manualRecently(kind, licenseExpr string) string {
	return fmt.Sprintf(`EXISTS (SELECT 1 FROM email_followups mf WHERE mf.manual AND mf.channel = 'email' AND mf.kind = '%s' AND mf.license_id = %s AND mf.created_at > now() - interval '7 days')`,
		kind, licenseExpr)
}

func audienceSQL(audience, emailExpr, productExpr string) string {
	if audience == AudienceCustomers {
		return "NOT " + prefIs(emailExpr, productExpr, model.EmailCategoryNews, "no")
	}
	return prefIs(emailExpr, productExpr, model.EmailCategoryNews, "yes")
}

// installableSQL: the licence's product and plan can be installed at
// all (device activations or floating seats). A SaaS licence, or one
// with no activation allowance, is never "not installed".
func installableSQL() string {
	types := model.ProductTypesSupporting(model.CapActivations)
	quoted := make([]string, len(types))
	for i, t := range types {
		quoted[i] = "'" + t + "'"
	}
	return "pr.type IN (" + strings.Join(quoted, ",") + ") AND (p.max_activations > 0 OR p.license_model = 'floating')"
}

// NotInstalledCandidates: active or trialing licences that can be
// installed, never were, and were created `days` days ago (within the
// freshness window).
func (s *Store) NotInstalledCandidates(ctx context.Context, days int, now time.Time, fresh time.Duration) ([]*FollowupCandidate, error) {
	due := now.Add(-time.Duration(days) * 24 * time.Hour)
	var out []*FollowupCandidate
	err := s.DB.NewRaw(`
		SELECT l.id AS license_id, l.product_id, pr.name AS product_name, p.name AS plan_name, l.email, l.created_at AS at
		FROM licenses l
		JOIN plans p ON p.id = l.plan_id
		JOIN products pr ON pr.id = l.product_id
		WHERE l.status IN ('active', 'trialing')
		  AND l.first_activated_at IS NULL
		  AND btrim(l.email) <> ''
		  AND `+installableSQL()+`
		  AND l.created_at <= ? AND l.created_at > ?
		  AND NOT EXISTS (SELECT 1 FROM activations a WHERE a.license_id = l.id)
		  AND NOT EXISTS (SELECT 1 FROM floating_sessions fs WHERE fs.license_id = l.id)
		  AND NOT `+prefIs("l.email", "l.product_id", model.EmailCategoryReminders, "no")+`
		  AND NOT `+manualRecently(model.FollowupNotInstalled, "l.id")+`
		ORDER BY l.created_at`, due, due.Add(-fresh)).Scan(ctx, &out)
	return out, err
}

// WentQuietCandidates: active licences with at least one install where
// every install has been silent for the quiet period, which is at least
// minDays and at least the plan's check-in interval plus 7 days (a plan
// whose clients check in monthly is not "quiet" after a fortnight). The
// quiet moment must fall inside the freshness window.
func (s *Store) WentQuietCandidates(ctx context.Context, minDays int, now time.Time, fresh time.Duration) ([]*FollowupCandidate, error) {
	var out []*FollowupCandidate
	err := s.DB.NewRaw(`
		SELECT * FROM (
			SELECT l.id AS license_id, l.product_id, pr.name AS product_name, p.name AS plan_name, l.email,
			       q.newest AS at,
			       GREATEST(?::int, COALESCE(NULLIF(p.token_ttl_days, 0), 7) + 7) AS quiet_days
			FROM licenses l
			JOIN plans p ON p.id = l.plan_id
			JOIN products pr ON pr.id = l.product_id
			JOIN (SELECT license_id, MAX(last_verified) AS newest FROM activations GROUP BY license_id) q ON q.license_id = l.id
			WHERE l.status IN ('active', 'trialing')
			  AND btrim(l.email) <> ''
			  AND NOT `+prefIs("l.email", "l.product_id", model.EmailCategoryReminders, "no")+`
			  AND NOT `+manualRecently(model.FollowupWentQuiet, "l.id")+`
		) c
		WHERE c.at + make_interval(days => c.quiet_days) <= ?
		  AND c.at + make_interval(days => c.quiet_days) > ?
		ORDER BY c.at`, minDays, now, now.Add(-fresh)).Scan(ctx, &out)
	return out, err
}

// InvitePendingCandidates: team invites not accepted, not removed and
// not expired, sent `days` days ago. The email is the invitee's.
func (s *Store) InvitePendingCandidates(ctx context.Context, days int, now time.Time, fresh time.Duration) ([]*FollowupCandidate, error) {
	due := now.Add(-time.Duration(days) * 24 * time.Hour)
	var out []*FollowupCandidate
	err := s.DB.NewRaw(`
		SELECT l.id AS license_id, l.product_id, pr.name AS product_name, p.name AS plan_name,
		       s.email, s.id AS seat_id, s.invited_at AS at
		FROM seats s
		JOIN licenses l ON l.id = s.license_id
		JOIN plans p ON p.id = l.plan_id
		JOIN products pr ON pr.id = l.product_id
		WHERE s.accepted_at IS NULL AND s.removed_at IS NULL AND s.invite_token_hash IS NOT NULL
		  AND (s.invite_expires_at IS NULL OR s.invite_expires_at > ?)
		  AND l.status IN ('active', 'trialing', 'past_due')
		  AND btrim(s.email) <> ''
		  AND s.invited_at <= ? AND s.invited_at > ?
		  AND NOT `+prefIs("s.email", "l.product_id", model.EmailCategoryReminders, "no")+`
		ORDER BY s.invited_at`, now, due, due.Add(-fresh)).Scan(ctx, &out)
	return out, err
}

// UpgradeCandidates: licences on a free self sign-up plan (the free
// tier, not merely a plan with no Stripe price), never paid for, first
// installed `days` days ago, for the audience chosen.
func (s *Store) UpgradeCandidates(ctx context.Context, days int, audience string, now time.Time, fresh time.Duration) ([]*FollowupCandidate, error) {
	due := now.Add(-time.Duration(days) * 24 * time.Hour)
	var out []*FollowupCandidate
	err := s.DB.NewRaw(`
		SELECT l.id AS license_id, l.product_id, pr.name AS product_name, p.name AS plan_name, l.email, l.first_activated_at AS at
		FROM licenses l
		JOIN plans p ON p.id = l.plan_id
		JOIN products pr ON pr.id = l.product_id
		WHERE l.status = 'active'
		  AND p.self_signup
		  AND COALESCE(p.stripe_price_id, '') = '' AND p.updates_days = 0 AND p.renewal_days = 0 AND p.stripe_renewal_price_id = ''
		  AND COALESCE(l.stripe_subscription_id, '') = ''
		  -- Every licence has a subscription row; a paid one names who
		  -- takes the payment.
		  AND NOT EXISTS (SELECT 1 FROM subscriptions sub WHERE sub.license_id = l.id AND sub.payment_provider <> '')
		  AND btrim(l.email) <> ''
		  AND l.first_activated_at <= ? AND l.first_activated_at > ?
		  AND `+audienceSQL(audience, "l.email", "l.product_id")+`
		  AND NOT `+manualRecently(model.NewsUpgrade, "l.id")+`
		ORDER BY l.first_activated_at`, due, due.Add(-fresh)).Scan(ctx, &out)
	return out, err
}

// WinbackCandidates: licences that ended `days` days ago, whose person
// holds no other licence for the product that is still in use, and who
// said yes to news. Never on the "customers" audience: a past customer
// is no longer in an ongoing relationship.
func (s *Store) WinbackCandidates(ctx context.Context, days int, now time.Time, fresh time.Duration) ([]*FollowupCandidate, error) {
	due := now.Add(-time.Duration(days) * 24 * time.Hour)
	var out []*FollowupCandidate
	err := s.DB.NewRaw(`
		SELECT l.id AS license_id, l.product_id, pr.name AS product_name, p.name AS plan_name, l.email, l.ended_at AS at
		FROM licenses l
		JOIN plans p ON p.id = l.plan_id
		JOIN products pr ON pr.id = l.product_id
		WHERE l.status IN ('expired', 'canceled')
		  AND l.ended_at <= ? AND l.ended_at > ?
		  AND btrim(l.email) <> ''
		  AND NOT EXISTS (SELECT 1 FROM licenses o WHERE lower(btrim(o.email)) = lower(btrim(l.email))
		                  AND o.product_id = l.product_id AND o.status IN ('active', 'trialing', 'past_due'))
		  AND `+prefIs("l.email", "l.product_id", model.EmailCategoryNews, "yes")+`
		  AND NOT `+manualRecently(model.NewsWinback, "l.id")+`
		ORDER BY l.ended_at`, due, due.Add(-fresh)).Scan(ctx, &out)
	return out, err
}

// ReleaseForNews is a published stable release still being announced.
type ReleaseForNews struct {
	ID          string    `bun:"id" json:"id"`
	ProductID   string    `bun:"product_id" json:"product_id"`
	ProductName string    `bun:"product_name" json:"product_name"`
	Version     string    `bun:"version" json:"version"`
	PublishedAt time.Time `bun:"published_at" json:"published_at"`
}

// ReleasesToAnnounce: stable releases published in the last `window`.
func (s *Store) ReleasesToAnnounce(ctx context.Context, now time.Time, window time.Duration) ([]*ReleaseForNews, error) {
	var out []*ReleaseForNews
	err := s.DB.NewRaw(`
		SELECT r.id, r.product_id, pr.name AS product_name, r.version, r.published_at
		FROM releases r JOIN products pr ON pr.id = r.product_id
		WHERE r.status = 'published' AND r.channel = 'stable'
		  AND r.published_at IS NOT NULL AND r.published_at <= ? AND r.published_at > ?
		ORDER BY r.published_at`, now, now.Add(-window)).Scan(ctx, &out)
	return out, err
}

// ReleaseRecipients: one licence per person among the product's
// licences in use and entitled to the release, who have not had this
// release's email yet, up to limit.
func (s *Store) ReleaseRecipients(ctx context.Context, rel *ReleaseForNews, audience string, limit int) ([]*FollowupCandidate, error) {
	var out []*FollowupCandidate
	err := s.DB.NewRaw(`
		SELECT DISTINCT ON (lower(btrim(l.email)))
		       l.id AS license_id, l.product_id, ? AS product_name, p.name AS plan_name, l.email,
		       ? AS release_id, ? AS version, l.created_at AS at
		FROM licenses l
		JOIN plans p ON p.id = l.plan_id
		WHERE l.product_id = ?
		  AND l.status IN ('active', 'trialing', 'past_due')
		  AND btrim(l.email) <> ''
		  AND (l.updates_until IS NULL OR l.updates_until >= ?)
		  AND NOT EXISTS (SELECT 1 FROM email_followups f
		                  WHERE f.dedupe_key = ? || lower(btrim(l.email)))
		  AND `+audienceSQL(audience, "l.email", "l.product_id")+`
		ORDER BY lower(btrim(l.email)), l.created_at
		LIMIT ?`,
		rel.ProductName, rel.ID, rel.Version, rel.ProductID, rel.PublishedAt,
		ReleaseDedupePrefix(rel.ID, rel.ProductID), limit).Scan(ctx, &out)
	return out, err
}

// ReleaseDedupePrefix is the dedupe key of a release email, less the
// person's address.
func ReleaseDedupePrefix(releaseID, productID string) string {
	return model.NewsRelease + ":" + releaseID + ":" + productID + ":"
}

// ─── Once-only record ───

// ErrFollowupAlreadySent is returned by EnqueueFollowup when the dedupe
// key is already taken: somebody (another replica, an earlier run) has
// sent this follow-up.
var ErrFollowupAlreadySent = errors.New("follow-up already sent")

// EnqueueFollowup records f and queues its mail in one transaction. For
// an automatic follow-up f.DedupeKey is the claim: if it is taken,
// nothing is written and ErrFollowupAlreadySent comes back. A crash
// before the commit leaves neither row, so the next sweep sends it; one
// after leaves both, so nobody sends it twice.
func (s *Store) EnqueueFollowup(ctx context.Context, f *model.EmailFollowup, to, subject, body string, headers map[string]string) error {
	return s.enqueueFollowup(ctx, f, to, subject, body, headers, nil)
}

// EnqueueFollowupUnlessRecent is EnqueueFollowup for a follow-up sent
// at most once per window per licence (the activation-limit email).
// The check and the write hold a lock on the licence's key, so two
// replicas refused at the same instant send one email.
func (s *Store) EnqueueFollowupUnlessRecent(ctx context.Context, f *model.EmailFollowup, window time.Duration, to, subject, body string, headers map[string]string) error {
	return s.enqueueFollowup(ctx, f, to, subject, body, headers, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw("SELECT pg_advisory_xact_lock(hashtext(?))", "keygate-followup:"+f.Kind+":"+f.LicenseID).Exec(ctx); err != nil {
			return err
		}
		var n int
		if err := tx.NewRaw(`SELECT count(*) FROM email_followups WHERE kind = ? AND license_id = ? AND channel = 'email'
			AND NOT manual AND created_at > now() - ?::interval`, f.Kind, f.LicenseID, window.String()).Scan(ctx, &n); err != nil {
			return err
		}
		if n > 0 {
			return ErrFollowupAlreadySent
		}
		return nil
	})
}

func (s *Store) enqueueFollowup(ctx context.Context, f *model.EmailFollowup, to, subject, body string, headers map[string]string, check func(context.Context, bun.Tx) error) error {
	if f.ID == "" {
		f.ID = newID()
	}
	if f.Channel == "" {
		f.Channel = "email"
	}
	f.Status = model.FollowupQueued
	f.Email = normalizeEmail(f.Email)
	if headers == nil {
		headers = map[string]string{}
	}
	return RunInTx(ctx, s.DB, func(ctx context.Context, tx bun.Tx) error {
		if check != nil {
			if err := check(ctx, tx); err != nil {
				return err
			}
		}
		res, err := tx.NewInsert().Model(f).
			Value("created_at", "now()").Value("updated_at", "now()").
			On("CONFLICT (dedupe_key) WHERE dedupe_key IS NOT NULL DO NOTHING").Exec(ctx)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrFollowupAlreadySent
		}
		_, err = tx.NewRaw(
			"INSERT INTO email_queue (id, to_addr, subject, body, max_attempts, followup_id, headers) VALUES (?, ?, ?, ?, 5, ?, ?)",
			newID(), to, subject, body, f.ID, headers,
		).Exec(ctx)
		return err
	})
}

// RecordFollowupWebhook claims a webhook event for a follow-up trigger
// under its own key (separate from the email's, so an email switched
// off does not leave the event firing every hour, and switching the
// email on later still sends it). It reports whether this caller won
// the claim and should dispatch.
func (s *Store) RecordFollowupWebhook(ctx context.Context, kind, key, licenseID, productID, email string) (bool, error) {
	k := "hook:" + key
	f := &model.EmailFollowup{
		ID: newID(), Kind: kind, Channel: "webhook", DedupeKey: &k,
		LicenseID: licenseID, ProductID: productID, Email: normalizeEmail(email), Status: model.FollowupSent,
	}
	res, err := s.DB.NewInsert().Model(f).
		Value("created_at", "now()").Value("updated_at", "now()").
		On("CONFLICT (dedupe_key) WHERE dedupe_key IS NOT NULL DO NOTHING").Exec(ctx)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// FollowupKeyTaken reports whether a follow-up with this dedupe key has
// been recorded.
func (s *Store) FollowupKeyTaken(ctx context.Context, key string) (bool, error) {
	var taken bool
	err := s.DB.NewRaw("SELECT EXISTS (SELECT 1 FROM email_followups WHERE dedupe_key = ?)", key).Scan(ctx, &taken)
	return taken, err
}

// SetFollowupStatus records what became of a follow-up's mail.
func (s *Store) SetFollowupStatus(ctx context.Context, id, status, reason string) {
	if id == "" {
		return
	}
	if _, err := s.DB.NewRaw("UPDATE email_followups SET status = ?, reason = ?, updated_at = now() WHERE id = ?",
		status, reason, id).Exec(ctx); err != nil {
		slog.Warn("follow-up status not recorded", "followup_id", id, "status", status, "error", err)
	}
}

// GetFollowup loads one follow-up record.
func (s *Store) GetFollowup(ctx context.Context, id string) (*model.EmailFollowup, error) {
	f := new(model.EmailFollowup)
	err := s.DB.NewSelect().Model(f).Where("id = ?", id).Scan(ctx)
	return f, err
}

// FollowupHistory lists the follow-ups sent to an address or about any
// of the licences given, newest first.
func (s *Store) FollowupHistory(ctx context.Context, email string, licenseIDs []string, limit int) ([]*model.EmailFollowup, error) {
	var out []*model.EmailFollowup
	q := s.DB.NewSelect().Model(&out).Where("channel = 'email'")
	if len(licenseIDs) > 0 {
		q = q.WhereGroup(" AND ", func(q *bun.SelectQuery) *bun.SelectQuery {
			return q.Where("email = ?", normalizeEmail(email)).WhereOr("license_id IN (?)", bun.In(licenseIDs))
		})
	} else {
		q = q.Where("email = ?", normalizeEmail(email))
	}
	err := q.OrderExpr("created_at DESC").Limit(limit).Scan(ctx)
	return out, err
}

// ─── Preferences ───

// GetEmailPreference returns a person's answer, or nil when never asked.
func (s *Store) GetEmailPreference(ctx context.Context, email, productID, category string) (*model.EmailPreference, error) {
	p := new(model.EmailPreference)
	err := s.DB.NewSelect().Model(p).
		Where("email = ? AND product_id = ? AND category = ?", normalizeEmail(email), productID, category).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return p, err
}

// ListEmailPreferences returns every answer an address has given.
func (s *Store) ListEmailPreferences(ctx context.Context, email string) ([]*model.EmailPreference, error) {
	var out []*model.EmailPreference
	err := s.DB.NewSelect().Model(&out).Where("email = ?", normalizeEmail(email)).
		OrderExpr("product_id, category").Scan(ctx)
	return out, err
}

// SetEmailPreference records a person's answer, replacing any earlier
// one, and reports whether it changed anything.
func (s *Store) SetEmailPreference(ctx context.Context, email, productID, category, state, source string) (bool, error) {
	email = normalizeEmail(email)
	if email == "" || productID == "" {
		return false, errors.New("email preference: email and product are required")
	}
	if category != model.EmailCategoryNews && category != model.EmailCategoryReminders {
		return false, fmt.Errorf("email preference: unknown category %q", category)
	}
	if state != "yes" && state != "no" {
		return false, fmt.Errorf("email preference: unknown state %q", state)
	}
	// An unsubscribe link remembers the answer it replaced, for its
	// undo. Any later answer from elsewhere, even the same one again,
	// makes that answer the person's own, so the link can no longer
	// undo past it.
	changed := false
	err := s.DB.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var old string
		err := tx.NewRaw(`SELECT state FROM email_preferences WHERE email = ? AND product_id = ? AND category = ? FOR UPDATE`,
			email, productID, category).Scan(ctx, &old)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			changed = true
			_, err = tx.NewRaw(`INSERT INTO email_preferences (email, product_id, category, state, source, set_at, previous_state)
				VALUES (?, ?, ?, ?, ?, now(), '') ON CONFLICT (email, product_id, category) DO NOTHING`,
				email, productID, category, state, source).Exec(ctx)
			return err
		case err != nil:
			return err
		case old != state:
			changed = true
			previous := ""
			if source == "unsubscribe" {
				previous = old
			}
			_, err = tx.NewRaw(`UPDATE email_preferences SET state = ?, source = ?, set_at = now(), previous_state = ?
				WHERE email = ? AND product_id = ? AND category = ?`,
				state, source, previous, email, productID, category).Exec(ctx)
			return err
		case source != "unsubscribe":
			_, err = tx.NewRaw(`UPDATE email_preferences SET source = ?, previous_state = ''
				WHERE email = ? AND product_id = ? AND category = ?`,
				source, email, productID, category).Exec(ctx)
			return err
		}
		return nil
	})
	return changed, err
}

// UndoUnsubscribe takes back a "no" that an email's unsubscribe link
// recorded, restoring the answer it replaced: "yes" only if the person
// had said yes before, otherwise no answer at all. The link can be
// forwarded and never expires, so it must never create consent. Any
// other state is left alone. Returns the state now ("" = no answer).
func (s *Store) UndoUnsubscribe(ctx context.Context, email, productID, category string) (string, bool, error) {
	email = normalizeEmail(email)
	var state string
	var changed bool
	err := s.DB.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var p model.EmailPreference
		err := tx.NewRaw(`SELECT state, source, previous_state FROM email_preferences
			WHERE email = ? AND product_id = ? AND category = ? FOR UPDATE`, email, productID, category).
			Scan(ctx, &p.State, &p.Source, &p.PreviousState)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		state = p.State
		if p.State != "no" || p.Source != "unsubscribe" {
			return nil
		}
		changed = true
		if p.PreviousState == "" {
			state = ""
			_, err = tx.NewRaw(`DELETE FROM email_preferences WHERE email = ? AND product_id = ? AND category = ?`,
				email, productID, category).Exec(ctx)
			return err
		}
		state = p.PreviousState
		_, err = tx.NewRaw(`UPDATE email_preferences SET state = previous_state, source = 'unsubscribe_undo',
			previous_state = '', set_at = now() WHERE email = ? AND product_id = ? AND category = ?`,
			email, productID, category).Exec(ctx)
		return err
	})
	return state, changed, err
}

// ─── Checks just before sending ───

// FollowupStillDue reports whether the follow-up f is still true now,
// for the kinds whose condition can lapse after the mail was queued,
// with a reason when it is not. A manual send skips the checks an admin
// chose to override; every send is dropped if the address changed.
func (s *Store) FollowupStillDue(ctx context.Context, f *model.EmailFollowup) (bool, string, error) {
	// The address the mail was queued for must still be the one on
	// record: a licence moved to someone else must not get the mail
	// meant for its previous owner.
	if f.SeatID != "" {
		var seatEmail string
		var accepted, removed bool
		err := s.DB.NewRaw(`SELECT email, accepted_at IS NOT NULL, removed_at IS NOT NULL OR invite_token_hash IS NULL OR (invite_expires_at IS NOT NULL AND invite_expires_at <= now())
			FROM seats WHERE id = ?`, f.SeatID).Scan(ctx, &seatEmail, &accepted, &removed)
		if errors.Is(err, sql.ErrNoRows) {
			return false, "the invite no longer exists", nil
		}
		if err != nil {
			return false, "", err
		}
		if normalizeEmail(seatEmail) != f.Email {
			return false, "the invite's address changed", nil
		}
		if accepted {
			return false, "the invite was accepted", nil
		}
		if removed && !f.Manual {
			return false, "the invite was removed or expired", nil
		}
	} else if f.LicenseID != "" {
		var email, status string
		var firstAt *time.Time
		err := s.DB.NewRaw("SELECT email, status, first_activated_at FROM licenses WHERE id = ?", f.LicenseID).
			Scan(ctx, &email, &status, &firstAt)
		if errors.Is(err, sql.ErrNoRows) {
			return false, "the licence no longer exists", nil
		}
		if err != nil {
			return false, "", err
		}
		if normalizeEmail(email) != f.Email {
			return false, "the licence's address changed", nil
		}
		if !f.Manual && (status == model.StatusRevoked || status == model.StatusSuspended) {
			return false, "the licence is " + status, nil
		}
		switch f.Kind {
		case model.FollowupNotInstalled:
			if firstAt != nil {
				return false, "the licence has been installed", nil
			}
			if !f.Manual && status != model.StatusActive && status != model.StatusTrialing {
				return false, "the licence is " + status, nil
			}
		case model.NewsUpgrade:
			if !f.Manual {
				var paid bool
				if err := s.DB.NewRaw(`SELECT COALESCE(l.stripe_subscription_id, '') <> '' OR NOT p.self_signup
					OR EXISTS (SELECT 1 FROM subscriptions sub WHERE sub.license_id = l.id AND sub.payment_provider <> '')
					FROM licenses l JOIN plans p ON p.id = l.plan_id WHERE l.id = ?`, f.LicenseID).Scan(ctx, &paid); err != nil {
					return false, "", err
				}
				if paid {
					return false, "the licence has moved to a paid plan", nil
				}
			}
		case model.NewsWinback:
			if !f.Manual {
				var back bool
				if err := s.DB.NewRaw(`SELECT EXISTS (SELECT 1 FROM licenses o WHERE lower(btrim(o.email)) = ? AND o.product_id = ?
					AND o.status IN ('active', 'trialing', 'past_due'))`, f.Email, f.ProductID).Scan(ctx, &back); err != nil {
					return false, "", err
				}
				if back {
					return false, "the customer has an active licence again", nil
				}
			}
		case model.FollowupWentQuiet:
			if !f.Manual {
				var recent bool
				if err := s.DB.NewRaw(`SELECT EXISTS (SELECT 1 FROM activations WHERE license_id = ? AND last_verified > ?)`,
					f.LicenseID, f.CreatedAt).Scan(ctx, &recent); err != nil {
					return false, "", err
				}
				if recent {
					return false, "a server checked in again", nil
				}
			}
		}
	}
	if f.ReleaseID != "" {
		var status string
		err := s.DB.NewRaw("SELECT status FROM releases WHERE id = ?", f.ReleaseID).Scan(ctx, &status)
		if errors.Is(err, sql.ErrNoRows) {
			return false, "the release no longer exists", nil
		}
		if err != nil {
			return false, "", err
		}
		if status != model.ReleaseStatusPublished {
			return false, "the release is " + status, nil
		}
	}
	// A person who said no since the mail was queued. A hand-send the
	// admin confirmed over a "no" goes ahead.
	if cat := model.FollowupCategory(f.Kind); cat != "" && !f.Override {
		p, err := s.GetEmailPreference(ctx, f.Email, f.ProductID, cat)
		if err != nil {
			return false, "", err
		}
		if p != nil && p.State == "no" {
			return false, "the customer turned these emails off", nil
		}
	}
	return true, "", nil
}

// ─── What the admin Emails tab needs to know about a licence ───

// FollowupFacts is what decides which follow-ups make sense for a
// licence right now.
type FollowupFacts struct {
	Installable      bool       `bun:"installable"`
	FirstActivatedAt *time.Time `bun:"first_activated_at"`
	EndedAt          *time.Time `bun:"ended_at"`
	Activations      int        `bun:"activations"`
	MaxActivations   int        `bun:"max_activations"`
	SelfSignup       bool       `bun:"self_signup"`
	Paid             bool       `bun:"paid"`
	NewestCheckIn    *time.Time `bun:"newest_check_in"`
}

// LicenseFollowupFacts reads FollowupFacts for one licence.
func (s *Store) LicenseFollowupFacts(ctx context.Context, licenseID string) (*FollowupFacts, error) {
	f := new(FollowupFacts)
	err := s.DB.NewRaw(`
		SELECT (`+installableSQL()+`) AS installable,
		       l.first_activated_at, l.ended_at,
		       (SELECT count(*) FROM activations a WHERE a.license_id = l.id) AS activations,
		       (SELECT MAX(last_verified) FROM activations a WHERE a.license_id = l.id) AS newest_check_in,
		       p.max_activations, p.self_signup,
		       (COALESCE(l.stripe_subscription_id, '') <> ''
		        OR EXISTS (SELECT 1 FROM subscriptions sub WHERE sub.license_id = l.id AND sub.payment_provider <> '')) AS paid
		FROM licenses l JOIN plans p ON p.id = l.plan_id JOIN products pr ON pr.id = l.product_id
		WHERE l.id = ?`, licenseID).Scan(ctx, f)
	return f, err
}

// PendingInvite is a team invite not yet accepted.
type PendingInvite struct {
	SeatID    string    `bun:"id" json:"seat_id"`
	Email     string    `bun:"email" json:"email"`
	InvitedAt time.Time `bun:"invited_at" json:"invited_at"`
}

// ListPendingInvites lists a licence's live, unaccepted invites.
func (s *Store) ListPendingInvites(ctx context.Context, licenseID string) ([]*PendingInvite, error) {
	var out []*PendingInvite
	err := s.DB.NewRaw(`SELECT id, email, invited_at FROM seats
		WHERE license_id = ? AND accepted_at IS NULL AND removed_at IS NULL AND invite_token_hash IS NOT NULL
		  AND (invite_expires_at IS NULL OR invite_expires_at > now())
		ORDER BY invited_at DESC`, licenseID).Scan(ctx, &out)
	return out, err
}

// ListStableReleases lists a product's newest published stable
// releases, for the "new version" email.
func (s *Store) ListStableReleases(ctx context.Context, productID string, limit int) ([]*ReleaseForNews, error) {
	var out []*ReleaseForNews
	err := s.DB.NewRaw(`
		SELECT r.id, r.product_id, pr.name AS product_name, r.version, r.published_at
		FROM releases r JOIN products pr ON pr.id = r.product_id
		WHERE r.product_id = ? AND r.status = 'published' AND r.channel = 'stable' AND r.published_at IS NOT NULL
		ORDER BY r.published_at DESC LIMIT ?`, productID, limit).Scan(ctx, &out)
	return out, err
}
