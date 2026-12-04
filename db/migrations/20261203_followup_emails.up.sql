-- Follow-up emails: mail that reacts to what a customer does rather than
-- to a date (never installed, went quiet, team invite pending, the
-- activation limit, and the opt-in news emails), plus the records they
-- rest on.

-- ─── When a licence was first installed ───
-- Set by the database, not the application: an install written by a
-- replica that predates this column, or by a floating check-out, still
-- stamps it, so "never installed" can never be said of a licence that
-- was. Only the first install counts; a later one leaves it alone.
ALTER TABLE licenses ADD COLUMN IF NOT EXISTS first_activated_at TIMESTAMPTZ;

CREATE OR REPLACE FUNCTION keygate_stamp_first_activation() RETURNS trigger AS $$
BEGIN
    UPDATE licenses SET first_activated_at = now()
    WHERE id = NEW.license_id AND first_activated_at IS NULL;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_activations_first_activation ON activations;
CREATE TRIGGER trg_activations_first_activation
    AFTER INSERT ON activations
    FOR EACH ROW EXECUTE FUNCTION keygate_stamp_first_activation();

DROP TRIGGER IF EXISTS trg_floating_sessions_first_activation ON floating_sessions;
CREATE TRIGGER trg_floating_sessions_first_activation
    AFTER INSERT ON floating_sessions
    FOR EACH ROW EXECUTE FUNCTION keygate_stamp_first_activation();

-- Licences installed before this migration: the earliest install still
-- on record, a floating check-out, or the "activated" audit line (which
-- outlives a device the customer removed).
UPDATE licenses l SET first_activated_at = sub.first_at
FROM (
    SELECT license_id, MIN(at) AS first_at FROM (
        SELECT license_id, created_at AS at FROM activations
        UNION ALL
        SELECT license_id, checked_out AS at FROM floating_sessions
        UNION ALL
        SELECT entity_id AS license_id, created_at AS at FROM audit_logs
            WHERE entity = 'license' AND action = 'activated'
    ) installs GROUP BY license_id
) sub
WHERE l.id = sub.license_id AND l.first_activated_at IS NULL;

-- ─── When a licence ended ───
-- Expiry writes only the status, and canceled_at is kept from an
-- earlier cancellation, so neither says when access actually stopped.
-- The trigger stamps the moment a licence moves into expired or
-- canceled, and clears it when the licence comes back.
ALTER TABLE licenses ADD COLUMN IF NOT EXISTS ended_at TIMESTAMPTZ;

CREATE OR REPLACE FUNCTION keygate_stamp_license_end() RETURNS trigger AS $$
BEGIN
    IF NEW.status IN ('expired', 'canceled') AND OLD.status NOT IN ('expired', 'canceled') THEN
        NEW.ended_at := now();
    ELSIF NEW.status NOT IN ('expired', 'canceled') AND NEW.ended_at IS NOT NULL THEN
        NEW.ended_at := NULL;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_licenses_end ON licenses;
CREATE TRIGGER trg_licenses_end
    BEFORE UPDATE OF status ON licenses
    FOR EACH ROW EXECUTE FUNCTION keygate_stamp_license_end();

-- Licences that ended before this migration keep NULL unless a real
-- date says when: no follow-up is ever sent for an ending nobody can
-- date. updated_at is not a clock (it moves on unrelated writes).
UPDATE licenses SET ended_at = LEAST(COALESCE(canceled_at, valid_until), now())
WHERE status IN ('expired', 'canceled') AND ended_at IS NULL
  AND COALESCE(canceled_at, valid_until) IS NOT NULL;

-- ─── What each person chose ───
-- One row per person (lower-cased email), product and kind of mail:
-- 'news' (upgrade, win-back, new release) or 'reminders' (never
-- installed, went quiet, invite pending). 'yes' is a recorded consent,
-- 'no' a refusal or an unsubscribe. No row means the person was never
-- asked. Kept per person, not per licence, so one answer covers every
-- licence they hold for the product.
CREATE TABLE IF NOT EXISTS email_preferences (
    email      TEXT NOT NULL,
    product_id TEXT NOT NULL REFERENCES products(id) ON DELETE CASCADE,
    category   TEXT NOT NULL CHECK (category IN ('news', 'reminders')),
    state      TEXT NOT NULL CHECK (state IN ('yes', 'no')),
    -- Where the answer came from: signup, portal, unsubscribe, admin, migration.
    source     TEXT NOT NULL DEFAULT '',
    set_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- The answer an email's unsubscribe link replaced ('' = none), so
    -- the link's undo puts back exactly that. The link never expires and
    -- can be forwarded: it may take consent away, never grant it.
    previous_state TEXT NOT NULL DEFAULT '' CHECK (previous_state IN ('', 'yes', 'no')),
    PRIMARY KEY (email, product_id, category),
    CHECK (email = lower(btrim(email)))
);

-- A consent given at self sign-up before this table existed.
INSERT INTO email_preferences (email, product_id, category, state, source, set_at)
SELECT DISTINCT ON (lower(btrim(l.email)), l.product_id)
       lower(btrim(l.email)), l.product_id, 'news', 'yes', 'migration', COALESCE(l.marketing_consent_at, l.created_at)
FROM licenses l
WHERE l.marketing_consent AND btrim(l.email) <> ''
ORDER BY lower(btrim(l.email)), l.product_id, l.marketing_consent_at DESC NULLS LAST
ON CONFLICT DO NOTHING;

-- An address change carries the person's "no" answers to the new
-- address, whichever writer changes it (Stripe customer update, admin,
-- an older replica). Never a "yes": the new address may belong to
-- someone else, who has to say yes themselves. The old address keeps
-- its rows: another licence may still use it.
CREATE OR REPLACE FUNCTION keygate_copy_email_preferences() RETURNS trigger AS $$
BEGIN
    IF lower(btrim(NEW.email)) <> lower(btrim(OLD.email)) AND btrim(NEW.email) <> '' THEN
        INSERT INTO email_preferences (email, product_id, category, state, source, set_at)
        SELECT lower(btrim(NEW.email)), product_id, category, state, 'email_change', now()
        FROM email_preferences
        WHERE email = lower(btrim(OLD.email)) AND product_id = NEW.product_id AND state = 'no'
        ON CONFLICT DO NOTHING;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_licenses_email_preferences ON licenses;
CREATE TRIGGER trg_licenses_email_preferences
    AFTER UPDATE OF email ON licenses
    FOR EACH ROW EXECUTE FUNCTION keygate_copy_email_preferences();

-- ─── Every follow-up, sent or not ───
-- Each automatic follow-up is written here in the same transaction that
-- queues it; dedupe_key makes the write the once-only claim, across
-- replicas and restarts. Hand-sent mail (dedupe_key NULL) and webhook
-- events (channel 'webhook') are recorded too, so one table answers
-- "what did this customer get".
CREATE TABLE IF NOT EXISTS email_followups (
    id          TEXT PRIMARY KEY,
    kind        TEXT NOT NULL,
    channel     TEXT NOT NULL DEFAULT 'email' CHECK (channel IN ('email', 'webhook')),
    dedupe_key  TEXT,
    license_id  TEXT REFERENCES licenses(id) ON DELETE SET NULL,
    product_id  TEXT REFERENCES products(id) ON DELETE CASCADE,
    seat_id     TEXT,
    release_id  TEXT,
    email       TEXT NOT NULL DEFAULT '',
    manual      BOOLEAN NOT NULL DEFAULT false,
    -- A hand-send that went ahead despite a "no" (the admin confirmed it).
    override    BOOLEAN NOT NULL DEFAULT false,
    actor_id    TEXT NOT NULL DEFAULT '',
    status      TEXT NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'sent', 'dropped', 'failed')),
    reason      TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_email_followups_dedupe ON email_followups(dedupe_key) WHERE dedupe_key IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_email_followups_license ON email_followups(license_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_email_followups_email ON email_followups(email, created_at DESC);

-- The queued mail points back at its follow-up, for the check just
-- before sending, and carries the headers a follow-up needs
-- (List-Unsubscribe).
ALTER TABLE email_queue ADD COLUMN IF NOT EXISTS followup_id TEXT NOT NULL DEFAULT '';
ALTER TABLE email_queue ADD COLUMN IF NOT EXISTS headers JSONB NOT NULL DEFAULT '{}'::jsonb;

-- The sweeps' lookups.
CREATE INDEX IF NOT EXISTS idx_licenses_not_installed ON licenses(created_at)
    WHERE first_activated_at IS NULL AND status IN ('active', 'trialing');
CREATE INDEX IF NOT EXISTS idx_licenses_ended ON licenses(ended_at) WHERE ended_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_licenses_email_lower ON licenses(lower(btrim(email)), product_id);
