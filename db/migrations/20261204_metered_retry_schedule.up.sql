-- The metered event log moves to metered_events, and metered_billing
-- becomes a view of its synced rows, for versions still running from
-- before this one (a rolling upgrade). Those versions push a row and
-- write the outcome after, so one that died in between would leave a
-- row this version cannot tell from one never sent. Through the view
-- they still record usage (the insert lands in metered_events), but
-- cannot read or write a row not yet synced: their sync fails, saying
-- why, rather than finding nothing to push. So after this migration
-- only this version, which marks a row before pushing it, sends to
-- Stripe, and an image rolled back without the down migration is seen
-- not to. A push of theirs still under way (see the lock below) fails
-- writing the outcome; the row is counted possibly sent (below).
--
-- First the metered sync lock (store.TryMeteredSyncLock, held by a pass
-- since v0.1.20, 0x6b676d657465), so a pass of theirs under way finishes
-- and records what it sent before its rows go from the view. Waited for
-- a minute at most, holding no table: a pass runs until the queue is
-- empty, and a long one must not keep the upgrade from starting. Past
-- that the migration goes on; what that pass sends from then on is
-- counted possibly sent (below), never resent as unsent.
DO $$
DECLARE
    give_up TIMESTAMPTZ := clock_timestamp() + interval '1 minute';
BEGIN
    WHILE NOT pg_try_advisory_xact_lock(118091961168997) LOOP
        IF clock_timestamp() > give_up THEN
            RAISE WARNING 'metered sync of an earlier version still running after a minute; migrating anyway, its unconfirmed pushes are left possibly sent';
            EXIT;
        END IF;
        PERFORM pg_sleep(0.5);
    END LOOP;
END $$;

DO $$
BEGIN
    IF to_regclass('metered_events') IS NULL THEN
        ALTER TABLE metered_billing RENAME TO metered_events;
    END IF;
END $$;

-- When a metered row may be sent to Stripe again, and since when a push
-- of it has had an unknown outcome.
--
-- next_attempt_at: a row that failed waits until then (NULL: due now), so
-- a row that keeps failing backs off instead of being tried every pass
-- ahead of the rest of the queue.
--
-- unknown_since: the first failure after which Stripe may have recorded
-- the event anyway (no answer, a 5xx, or accepted but not marked synced
-- here). Stripe dedupes an identifier for at least 24 hours only, so such
-- a row is resent automatically within 23 hours of it and not after.
--
-- idempotency_gen: which idempotency key the row is sent with (the
-- identifier, then identifier-1, -2...). Stripe keeps a key's answer,
-- a 500 included, and replays it: a lost answer is fetched again with
-- the same key, while a 500 moves the row to a new key so the push is
-- made again. The identifier, Stripe's dedupe, stays the same.
--
-- A row already here when this runs may be in Stripe, whatever its
-- attempts say: earlier versions pushed first and wrote the outcome
-- after, so a process that died in between left the row unmarked. They
-- get unknown_since 'epoch', and a mark earlier than the row's
-- created_at counts from created_at (no push comes before it): the row
-- is resent only while that is inside Stripe's window, and otherwise
-- stopped for someone to check, never resent as if it had never gone.
-- A constant default is written to the catalog, not to each row, so the
-- table is held only for a moment however long the backlog; it is
-- dropped at once, so a row added after has no mark.
--
-- A stopped row is checked in Stripe by its identifier, then either
-- marked done or released to be sent again (it must be under 35 days
-- old for Stripe to take it):
--   UPDATE metered_events SET synced = true, synced_at = now(),
--          external_id = 'manual', last_error = '' WHERE id = '<id>';
--   UPDATE metered_events SET attempts = 0, unknown_since = NULL,
--          next_attempt_at = NULL, idempotency_gen = idempotency_gen + 1,
--          last_error = '' WHERE id = '<id>' AND synced = false;
-- A row keeps the customer and meter its first push went to, read from
-- the license if it had none. If those were wrong (the license since
-- corrected), set them in the same update when releasing it, to the
-- right ones or to '' to read them from the license again:
--          stripe_customer_id = '<cus_...>', stripe_meter_event_name = '<meter>'
-- Each row is checked on its own: whether this version or the earlier
-- one sent it cannot be told from here.
ALTER TABLE metered_events
    ADD COLUMN IF NOT EXISTS next_attempt_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS unknown_since   TIMESTAMPTZ DEFAULT 'epoch',
    ADD COLUMN IF NOT EXISTS idempotency_gen INTEGER NOT NULL DEFAULT 0;
ALTER TABLE metered_events ALTER COLUMN unknown_since DROP DEFAULT;

-- Called only for a row not synced (CASE decides the order).
CREATE OR REPLACE FUNCTION metered_billing_moved() RETURNS boolean
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'metered usage is sent from metered_events since migration 20261204_metered_retry_schedule; this Keygate version cannot send it: run the version with that migration, or roll the database back with its down migration';
END $$;

CREATE OR REPLACE VIEW metered_billing AS
    SELECT * FROM metered_events
     WHERE CASE WHEN synced THEN true ELSE metered_billing_moved() END;
