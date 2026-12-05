package store

import (
	"context"
	"database/sql/driver"
	"strings"
	"time"

	"github.com/tabloy/keygate/internal/model"
	"github.com/uptrace/bun"
)

// meteredSyncLockKey names the advisory lock one metered sync pass
// holds (see TryMeteredSyncLock), apart from the other advisory locks.
// The 20261204 migration and its rollback take it too, by value: change
// them together.
const meteredSyncLockKey int64 = 0x6b676d657465 // "kgmete"

// TryMeteredSyncLock takes the metered sync lock if no other pass holds
// it, on any replica. Every replica runs the sync loop, and the rows a
// pass reads are not claimed: two passes at once pushed each row twice
// and counted two attempts for it, so a short Stripe outage spent a
// row's retries at twice the rate. ok is false when another pass is
// running; release must be called once the pass is done otherwise.
//
// The lock is held by a connection of its own, for the pass, and goes
// with it if the process dies.
func (s *Store) TryMeteredSyncLock(ctx context.Context) (release func(), ok bool, err error) {
	conn, err := s.DB.DB.Conn(ctx)
	if err != nil {
		return nil, false, err
	}
	if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", meteredSyncLockKey).Scan(&ok); err != nil {
		// The lock may have been taken and the answer lost: the
		// connection is discarded, not pooled, which releases it.
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		_ = conn.Close()
		return nil, false, err
	}
	if !ok {
		_ = conn.Close()
		return nil, false, nil
	}
	return func() {
		// A fresh context: the pass's may be done, and a lock left on a
		// pooled connection would hold every later pass off.
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := conn.ExecContext(unlockCtx, "SELECT pg_advisory_unlock($1)", meteredSyncLockKey); err != nil {
			// Unsure whether it was released: the connection is
			// discarded rather than returned to the pool, which
			// releases it.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		_ = conn.Close()
	}, true, nil
}

// InsertMeteredEvent appends an event-log row to be pushed to Stripe
// by MeteredBillingSync. quantity is the DELTA from this single
// usage call (not the cumulative total).
//
// The identifier is the row's ID — opaque to callers, used as the
// Stripe meter event's identifier so retries dedupe within Stripe's
// rolling 24h window.
//
// eventName and customerID are the Stripe meter and customer the usage
// is recorded against. The row is sent there, whatever the entitlement
// or the license say by the time it syncs.
func (s *Store) InsertMeteredEvent(ctx context.Context, licenseID, feature, periodKey, eventName, customerID string, quantity int64) error {
	id := newID()
	m := &model.MeteredBilling{
		ID:                   id,
		LicenseID:            licenseID,
		Feature:              feature,
		Quantity:             quantity,
		PeriodKey:            periodKey,
		Identifier:           id,
		StripeMeterEventName: eventName,
		StripeCustomerID:     customerID,
	}
	_, err := s.DB.NewInsert().Model(m).Exec(ctx)
	return err
}

// ListUnsyncedMetered returns pending rows that still have attempts
// left and are due: a row that failed waits until its next_attempt_at.
// Rows at the ceiling, or waiting, are excluded here, not just skipped by
// the caller: with created_at ordering enough of them at the head of the
// queue would fill every batch and starve rows that could go.
func (s *Store) ListUnsyncedMetered(ctx context.Context, limit, maxAttempts int) ([]*model.MeteredBilling, error) {
	return s.ListUnsyncedMeteredAfter(ctx, nil, limit, maxAttempts, false)
}

// ListUnsyncedMeteredAfter is ListUnsyncedMetered from after the row
// last (nil: from the start), in (created_at, id) order: a pass sending
// the whole queue in batches goes on past rows it tried, whether they
// were sent or failed, rather than meeting a failed one again at the
// head of the queue and spending its retries at once. notDueToo also
// lists rows still waiting (an admin's pass, sent now).
func (s *Store) ListUnsyncedMeteredAfter(ctx context.Context, last *model.MeteredBilling, limit, maxAttempts int, notDueToo bool) ([]*model.MeteredBilling, error) {
	var out []*model.MeteredBilling
	q := s.DB.NewSelect().Model(&out).
		Where("synced = false AND attempts < ?", maxAttempts)
	if !notDueToo {
		q = q.Where("(next_attempt_at IS NULL OR next_attempt_at <= now())")
	}
	if last != nil {
		q = q.Where("(created_at, id) > (?, ?)", last.CreatedAt, last.ID)
	}
	err := q.OrderExpr("created_at ASC, id ASC").Limit(limit).Scan(ctx)
	return out, err
}

// MarkMeteredSynced marks the row done. The retry schedule and the
// possibly-sent mark go with it: neither says anything about a row
// Stripe has.
func (s *Store) MarkMeteredSynced(ctx context.Context, id, externalID string) error {
	now := time.Now()
	_, err := s.DB.NewUpdate().Model((*model.MeteredBilling)(nil)).
		Set("synced = true, synced_at = ?, external_id = ?, last_error = ''", now, externalID).
		Set("unknown_since = NULL, next_attempt_at = NULL").
		Where("id = ?", id).Exec(ctx)
	return err
}

// The failure writes below apply only to a row not synced: the write
// that marked it synced may have committed with its answer lost, and the
// failure recorded after must not leave a synced row looking failed.

// RecordMeteredSyncFailure records a push Stripe refused for the row
// itself: it spends one of the row's attempts, and the row waits 5
// minutes, doubling with each refusal up to an hour, before it is sent
// again. synced stays false. The row moves to its next idempotency key:
// Stripe may keep the refusal for the key and replay it, after whatever
// caused it is fixed.
//
// seenAttempts is the attempts the row had when it was read for this
// push: the update applies only while it still has them, so writing the
// same refusal again (the first write's answer lost) spends one attempt,
// not two.
//
// undo, for a push now known not to have landed that no earlier push
// may have either, is the row as read before it: what MarkMeteredSending
// wrote for the push comes off (see undoSending).
func (s *Store) RecordMeteredSyncFailure(ctx context.Context, id string, seenAttempts int, reason string, undo *model.MeteredBilling) error {
	q := s.DB.NewUpdate().Model((*model.MeteredBilling)(nil)).
		Set("attempts = attempts + 1, idempotency_gen = idempotency_gen + 1, last_error = ?", meteredLastError(reason)).
		// attempts here is the value before this refusal.
		Set("next_attempt_at = now() + LEAST(make_interval(mins => 5 * power(2, LEAST(attempts, 4))::int), interval '1 hour')").
		Where("id = ? AND attempts = ? AND synced = false", id, seenAttempts)
	_, err := undoSending(q, undo).Exec(ctx)
	return err
}

// RecordMeteredNotSent records a failure after which Stripe has not got
// the event for certain: refused for the account (the key, payment, the
// rate limit) or never asked. No attempt is spent; the row waits 5
// minutes. Stripe refuses an event more than 35 days old on its own
// merits, which ends the retries of a row that never gets through.
// undo as for RecordMeteredSyncFailure.
//
// A row an earlier push may have reached (not undone) is due again by
// lastDue after that push at the latest, as in RecordMeteredUnknown, so
// a failure close to the end of its resend window still leaves it one
// more try inside it.
func (s *Store) RecordMeteredNotSent(ctx context.Context, id, reason string, undo *model.MeteredBilling, lastDue time.Duration) error {
	q := s.DB.NewUpdate().Model((*model.MeteredBilling)(nil)).
		Set("last_error = ?", meteredLastError(reason)).
		Where("id = ? AND synced = false", id)
	if undo == nil {
		q = q.Set(`next_attempt_at = GREATEST(now(), LEAST(now() + interval '5 minutes',
			GREATEST(COALESCE(unknown_since, 'infinity'), created_at) + ? * interval '1 second'))`, int64(lastDue/time.Second))
	} else {
		q = q.Set("next_attempt_at = now() + interval '5 minutes'")
	}
	_, err := undoSending(q, undo).Exec(ctx)
	return err
}

// undoSending takes off what MarkMeteredSending wrote, for a push known
// not to have landed: the possibly-sent mark, and the destination it kept
// for a row that had none, which is looked up again on the license next
// time (the customer Stripe refused may since have been corrected there).
// row is the row as read before the push; nil leaves both.
func undoSending(q *bun.UpdateQuery, row *model.MeteredBilling) *bun.UpdateQuery {
	if row == nil {
		return q
	}
	return q.Set("unknown_since = NULL").
		Set("stripe_meter_event_name = ?, stripe_customer_id = ?", row.StripeMeterEventName, row.StripeCustomerID)
}

// MarkMeteredSending marks the row possibly sent, keeping an earlier
// mark, before it is pushed to Stripe. Whatever happens next, a row
// Stripe may hold never reads as one that was never sent.
//
// eventName and customerID are where it is pushed to, kept with a row
// that had none (queued before the destination was kept): a retry of a
// push Stripe may have taken goes to the same place with the same key,
// whatever the license says by then.
func (s *Store) MarkMeteredSending(ctx context.Context, id, eventName, customerID string) error {
	_, err := s.DB.NewUpdate().Model((*model.MeteredBilling)(nil)).
		Set("unknown_since = COALESCE(unknown_since, now())").
		Set("stripe_meter_event_name = CASE WHEN stripe_meter_event_name = '' THEN ? ELSE stripe_meter_event_name END", eventName).
		Set("stripe_customer_id = CASE WHEN stripe_customer_id = '' THEN ? ELSE stripe_customer_id END", customerID).
		Where("id = ?", id).Exec(ctx)
	return err
}

// RecordMeteredUnknown records a failure after which Stripe may have got
// the event anyway (no answer, a 5xx, or taken but not marked synced
// here). No attempt is spent. unknown_since keeps the first such push
// (MarkMeteredSending set it already; this only covers a mark that
// failed), and the row waits as long as it has been unknown (counted
// from created_at if the mark is earlier, see the 20261204 migration),
// from 5 minutes up to an hour, so the retries thin out.
//
// The wait never runs past lastDue after the first such push: a row
// whose wait would end after its resend window closes is due again at
// lastDue instead, so it gets one more try while Stripe still dedupes.
//
// newKey moves the row to the idempotency key after seenGen, the one it
// was sent with: for a push Stripe answered with a 5xx, an answer it
// keeps and would replay for that key. Written again (the first write's
// answer lost) it lands on the same key.
func (s *Store) RecordMeteredUnknown(ctx context.Context, id, reason string, newKey bool, seenGen int, lastDue time.Duration) error {
	q := s.DB.NewUpdate().Model((*model.MeteredBilling)(nil)).
		Set("last_error = ?", meteredLastError(reason)).
		Set(`next_attempt_at = GREATEST(now(), LEAST(
			now() + LEAST(GREATEST(now() - GREATEST(COALESCE(unknown_since, now()), created_at), interval '5 minutes'), interval '1 hour'),
			GREATEST(COALESCE(unknown_since, now()), created_at) + ? * interval '1 second'))`, int64(lastDue/time.Second)).
		Set("unknown_since = COALESCE(unknown_since, now())").
		Where("id = ? AND synced = false", id)
	if newKey {
		q = q.Set("idempotency_gen = ?", seenGen+1)
	}
	_, err := q.Exec(ctx)
	return err
}

// StopMetered gives up on a row: it is no longer sent (attempts at the
// limit) and reason says why, for whoever looks at it.
func (s *Store) StopMetered(ctx context.Context, id, reason string, maxAttempts int) error {
	_, err := s.DB.NewUpdate().Model((*model.MeteredBilling)(nil)).
		Set("attempts = GREATEST(attempts, ?), last_error = ?", maxAttempts, meteredLastError(reason)).
		Where("id = ?", id).Exec(ctx)
	return err
}

func meteredLastError(reason string) string {
	const maxLastErr = 512
	if len(reason) > maxLastErr {
		reason = reason[:maxLastErr]
	}
	// Cut on a character, and nothing PostgreSQL refuses as text: the
	// update this goes with also records what the push came to.
	return strings.ToValidUTF8(reason, "")
}

// MarkMeteredAttempted bumps attempts without changing synced state.
// Called on every push regardless of outcome so retry budgets are
// visible. Successful pushes also call MarkMeteredSynced which
// already clears last_error.
func (s *Store) MarkMeteredAttempted(ctx context.Context, id string) error {
	_, err := s.DB.NewUpdate().Model((*model.MeteredBilling)(nil)).
		Set("attempts = attempts + 1").
		Where("id = ?", id).Exec(ctx)
	return err
}

func (s *Store) ListMeteredBilling(ctx context.Context, licenseID string) ([]*model.MeteredBilling, error) {
	var out []*model.MeteredBilling
	err := s.DB.NewSelect().Model(&out).
		Where("license_id = ?", licenseID).OrderExpr("created_at DESC").Scan(ctx)
	return out, err
}
