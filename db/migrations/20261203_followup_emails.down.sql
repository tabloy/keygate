-- Rolling back follow-up emails. email_preferences is NOT dropped: it is
-- the record of who unsubscribed, which spam law expects a sender to
-- keep honouring. Drop it by hand once that record is kept elsewhere.
DROP TRIGGER IF EXISTS trg_licenses_email_preferences ON licenses;
DROP FUNCTION IF EXISTS keygate_copy_email_preferences();
DROP TRIGGER IF EXISTS trg_licenses_end ON licenses;
DROP FUNCTION IF EXISTS keygate_stamp_license_end();
DROP TRIGGER IF EXISTS trg_floating_sessions_first_activation ON floating_sessions;
DROP TRIGGER IF EXISTS trg_activations_first_activation ON activations;
DROP FUNCTION IF EXISTS keygate_stamp_first_activation();

DROP INDEX IF EXISTS idx_licenses_email_lower;
DROP INDEX IF EXISTS idx_licenses_ended;
DROP INDEX IF EXISTS idx_licenses_not_installed;

ALTER TABLE email_queue DROP COLUMN IF EXISTS headers;
ALTER TABLE email_queue DROP COLUMN IF EXISTS followup_id;
DROP TABLE IF EXISTS email_followups;

ALTER TABLE licenses DROP COLUMN IF EXISTS ended_at;
ALTER TABLE licenses DROP COLUMN IF EXISTS first_activated_at;
