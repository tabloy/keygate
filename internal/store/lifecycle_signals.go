package store

import (
	"context"
	"time"

	"github.com/uptrace/bun"

	"github.com/tabloy/keygate/internal/model"
)

// SignalCandidate is one licence (or, for an invite, one seat) that a
// lifecycle signal is due for. At is the moment the signal counts from.
type SignalCandidate struct {
	LicenseID string     `bun:"license_id"`
	ProductID string     `bun:"product_id"`
	Email     string     `bun:"email"`
	At        time.Time  `bun:"at"`
	SeatID    string     `bun:"seat_id"`
	ExpiresAt *time.Time `bun:"expires_at"`
	QuietDays int        `bun:"quiet_days"`
}

// NotActivatedCandidates: licences that could be activated on a device
// but never were, created `days` days ago. Only moments inside the last
// `fresh` count, so a sweep that missed a few runs catches up but a new
// install does not signal every old licence at once. Floating plans are
// left out: their sessions come and go and leave no lasting trace.
func (s *Store) NotActivatedCandidates(ctx context.Context, days int, now time.Time, fresh time.Duration) ([]*SignalCandidate, error) {
	due := now.Add(-time.Duration(days) * 24 * time.Hour)
	var out []*SignalCandidate
	err := s.DB.NewRaw(`
		SELECT l.id AS license_id, l.product_id, l.email, l.created_at AS at
		FROM licenses l
		JOIN plans p ON p.id = l.plan_id
		JOIN products pr ON pr.id = l.product_id
		WHERE l.status IN (?, ?)
		  AND pr.type IN (?)
		  AND p.license_model <> 'floating' AND p.max_activations > 0
		  AND l.created_at <= ? AND l.created_at > ?
		  AND NOT EXISTS (SELECT 1 FROM activations a WHERE a.license_id = l.id)
		  -- A device activated and later removed leaves no activation row;
		  -- its audit entry says the licence was installed after all.
		  AND NOT EXISTS (SELECT 1 FROM audit_logs al
		                  WHERE al.entity = 'license' AND al.entity_id = l.id AND al.action = 'activated')
		ORDER BY l.created_at`,
		model.StatusActive, model.StatusTrialing,
		bun.In(model.ProductTypesSupporting(model.CapActivations)),
		due, due.Add(-fresh)).Scan(ctx, &out)
	return out, err
}

// WentQuietCandidates: licences whose devices have all stopped checking
// in. The quiet period is minDays, or the plan's offline token life
// plus a week when that is longer: a client that may work offline for
// a month is not quiet after a fortnight. At is the newest check-in.
// Floating plans are left out: their clients check out sessions and do
// not check devices in, so old activation rows would look silent.
func (s *Store) WentQuietCandidates(ctx context.Context, minDays int, now time.Time, fresh time.Duration) ([]*SignalCandidate, error) {
	var out []*SignalCandidate
	err := s.DB.NewRaw(`
		SELECT * FROM (
			SELECT l.id AS license_id, l.product_id, l.email, q.newest AS at,
			       GREATEST(?::int, p.token_ttl_days + 7) AS quiet_days
			FROM licenses l
			JOIN plans p ON p.id = l.plan_id AND p.license_model <> 'floating'
			JOIN (SELECT license_id, MAX(last_verified) AS newest FROM activations
			      GROUP BY license_id HAVING MAX(last_verified) <= ?) q
			  ON q.license_id = l.id
			WHERE l.status IN (?, ?)
		) c
		WHERE c.at + make_interval(days => c.quiet_days) <= ?
		  AND c.at + make_interval(days => c.quiet_days) > ?
		ORDER BY c.at`,
		minDays, now.Add(-time.Duration(minDays)*24*time.Hour), model.StatusActive, model.StatusTrialing,
		now, now.Add(-fresh)).Scan(ctx, &out)
	return out, err
}

// InvitePendingCandidates: team invitations still open (not accepted,
// removed or expired), sent `days` days ago. Email is the invitee's.
func (s *Store) InvitePendingCandidates(ctx context.Context, days int, now time.Time, fresh time.Duration) ([]*SignalCandidate, error) {
	due := now.Add(-time.Duration(days) * 24 * time.Hour)
	var out []*SignalCandidate
	err := s.DB.NewRaw(`
		SELECT l.id AS license_id, l.product_id, s.email, s.id AS seat_id,
		       s.invited_at AS at, s.invite_expires_at AS expires_at
		FROM seats s
		JOIN licenses l ON l.id = s.license_id
		WHERE s.accepted_at IS NULL AND s.removed_at IS NULL AND s.invite_token_hash IS NOT NULL
		  AND (s.invite_expires_at IS NULL OR s.invite_expires_at > ?)
		  AND l.status IN (?, ?, ?)
		  AND s.invited_at <= ? AND s.invited_at > ?
		ORDER BY s.invited_at`,
		now, model.StatusActive, model.StatusTrialing, model.StatusPastDue,
		due, due.Add(-fresh)).Scan(ctx, &out)
	return out, err
}

// HasWebhookFor reports whether any active webhook of the product
// listens for event, so a signal no one hears is not even claimed.
func (s *Store) HasWebhookFor(ctx context.Context, productID, event string) (bool, error) {
	return s.DB.NewSelect().Model((*model.Webhook)(nil)).
		Where("product_id = ? AND active = true AND ? = ANY(events)", productID, event).
		Exists(ctx)
}

// NotifiedSince reports whether a notice whose tag starts with prefix
// was sent to the licence after since.
func (s *Store) NotifiedSince(ctx context.Context, licenseID, prefix string, since time.Time) (bool, error) {
	return s.DB.NewSelect().TableExpr("notifications").
		Where("license_id = ? AND starts_with(tag, ?) AND sent_at > ?", licenseID, prefix, since).
		Exists(ctx)
}

// NoticeTaken reports whether tag already has a row for the licence in
// any state (claimed, sent, or reopened by a mail that failed), or a
// notice with prefix was sent after since. A notice that must go at
// most once per period checks this before claiming, so neither a
// failed mail nor an expired lease sends it again within the period.
func (s *Store) NoticeTaken(ctx context.Context, licenseID, tag, prefix string, since time.Time) (bool, error) {
	return s.DB.NewSelect().TableExpr("notifications").
		Where("license_id = ? AND (tag = ? OR (starts_with(tag, ?) AND sent_at > ?))", licenseID, tag, prefix, since).
		Exists(ctx)
}
