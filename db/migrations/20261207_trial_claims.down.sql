DROP TABLE trial_claims;
DROP TABLE trial_daily_issuance;
UPDATE licenses SET status = 'revoked' WHERE status = 'trial_pending';
ALTER TABLE licenses DROP CONSTRAINT licenses_status_check;
ALTER TABLE licenses ADD CONSTRAINT licenses_status_check
    CHECK (status IN ('active','trialing','past_due','canceled','expired','suspended','revoked'));
ALTER TABLE products DROP COLUMN keyless_trials, DROP COLUMN device_trial_enforcement;
