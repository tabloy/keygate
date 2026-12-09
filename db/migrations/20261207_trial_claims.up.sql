-- One trial per device (opt-in per product), and keyless trials that
-- need no account. trial_claims is the ledger: a device's use of its
-- trial of a product, kept when the license is deleted, and freed only
-- by an admin reset.
ALTER TABLE products
    ADD COLUMN device_trial_enforcement BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN keyless_trials BOOLEAN NOT NULL DEFAULT false,
    ADD CONSTRAINT products_keyless_trials_need_limit CHECK (NOT keyless_trials OR device_trial_enforcement),
    ADD CONSTRAINT products_device_trials_need_activation CHECK (NOT device_trial_enforcement OR type IN ('desktop', 'hybrid'));

CREATE TABLE trial_claims (
    id          TEXT PRIMARY KEY,
    product_id  TEXT NOT NULL REFERENCES products(id) ON DELETE CASCADE,
    device_hash TEXT NOT NULL,
    license_id  TEXT REFERENCES licenses(id) ON DELETE SET NULL,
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
