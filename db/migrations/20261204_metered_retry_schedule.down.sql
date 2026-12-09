-- Stop every instance of this version before running this, and start
-- the earlier version only after it: an instance still taking requests
-- records usage into metered_events, which is renamed below, and that
-- usage is counted but never queued for Stripe. The lock below holds
-- off only the sync, not usage being recorded.
--
-- One transaction, so the lock below is held to the end: run as a file
-- by psql, statement by statement, it would otherwise go with the first.
BEGIN;

-- The metered sync lock first (store.TryMeteredSyncLock, 0x6b676d657465):
-- a pass of this version under way finishes and records what it sent, and
-- none starts, before the rows are held below and the table renamed. A
-- push between the two would be in Stripe with no mark to hold it by.
-- Rolling back is done by hand: this waits as long as the session allows.
SELECT pg_advisory_xact_lock(118091961168997);

-- Only the view: run again after a rollback, metered_billing is the
-- table, and this goes through without a change.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_class WHERE oid = to_regclass('metered_billing') AND relkind = 'v') THEN
        DROP VIEW metered_billing;
    END IF;
END $$;
DROP FUNCTION IF EXISTS metered_billing_moved();

-- A row with an unknown outcome may be in Stripe already, and the
-- earlier version, which keeps no such mark, would push it again as if
-- it had never gone. Held instead: attempts at that version's ceiling
-- (8), saying why, for someone to check in Stripe.
DO $$
BEGIN
    IF to_regclass('metered_events') IS NOT NULL THEN
        UPDATE metered_events
           SET attempts = GREATEST(attempts, 8),
               last_error = left('held at rollback: an earlier push had no clear answer, check whether Stripe recorded ' || identifier || '; last error: ' || last_error, 512)
         WHERE synced = false AND unknown_since IS NOT NULL;
        ALTER TABLE metered_events RENAME TO metered_billing;
    END IF;
END $$;

ALTER TABLE metered_billing
    DROP COLUMN IF EXISTS next_attempt_at,
    DROP COLUMN IF EXISTS unknown_since,
    DROP COLUMN IF EXISTS idempotency_gen;

-- Recorded as not applied, so deploying this version again migrates
-- again rather than skipping to a metered_events that is gone.
DO $$
BEGIN
    IF to_regclass('schema_migrations') IS NOT NULL THEN
        DELETE FROM schema_migrations WHERE filename = '20261204_metered_retry_schedule.up.sql';
    END IF;
END $$;

COMMIT;
