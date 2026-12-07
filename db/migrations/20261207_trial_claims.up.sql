ALTER TABLE products
    ADD COLUMN device_trial_enforcement BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN keyless_trials BOOLEAN NOT NULL DEFAULT false,
    ADD CHECK (NOT keyless_trials OR device_trial_enforcement),
    ADD CHECK (NOT device_trial_enforcement OR type IN ('desktop', 'hybrid'));

ALTER TABLE licenses DROP CONSTRAINT licenses_status_check;
ALTER TABLE licenses ADD CONSTRAINT licenses_status_check
    CHECK (status IN ('active','trialing','past_due','canceled','expired','suspended','revoked','trial_pending'));

CREATE TABLE trial_daily_issuance (
    plan_id TEXT NOT NULL REFERENCES plans(id) ON DELETE CASCADE,
    day DATE NOT NULL,
    count INTEGER NOT NULL CHECK (count > 0),
    PRIMARY KEY (plan_id, day)
);

CREATE TABLE trial_claims (
    id          TEXT PRIMARY KEY,
    product_id  TEXT NOT NULL REFERENCES products(id) ON DELETE CASCADE,
    device_hash TEXT NOT NULL,
    license_id  TEXT REFERENCES licenses(id) ON DELETE SET NULL,
    expires_at  TIMESTAMPTZ NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    reset_at    TIMESTAMPTZ,
    reset_by    TEXT,
    CHECK ((reset_at IS NULL) = (reset_by IS NULL))
);

CREATE UNIQUE INDEX trial_claims_active_device
    ON trial_claims (product_id, device_hash) WHERE reset_at IS NULL;

CREATE INDEX trial_claims_history ON trial_claims (product_id, created_at DESC, id DESC);

CREATE INDEX trial_claims_license
    ON trial_claims (license_id) WHERE license_id IS NOT NULL;
