BEGIN;

ALTER TABLE activations
    DROP COLUMN IF EXISTS last_verified_ip;

DO $$
BEGIN
    IF to_regclass('schema_migrations') IS NOT NULL THEN
        DELETE FROM schema_migrations WHERE filename = '20261207_activation_last_verified_ip.up.sql';
    END IF;
END $$;

COMMIT;

