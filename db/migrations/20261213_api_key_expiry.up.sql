-- API keys never expired: a key leaked once (CI config, a merchant's
-- committed .env, a log line) with licenses:write, releases:write, or
-- the admin wildcard stayed valid forever until a human noticed and
-- deleted it by hand. expires_at is optional -- NULL keeps today's
-- "never expires" behaviour for every existing key and for any new
-- key created without an expiry.
ALTER TABLE api_keys ADD COLUMN expires_at TIMESTAMPTZ;
