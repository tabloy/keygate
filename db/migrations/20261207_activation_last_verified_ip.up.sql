-- Track the IP address from which each activation was most recently
-- verified, so cloned machines sharing one identifier can be detected
-- without blocking legitimate users whose IP changes.
--
-- Existing rows are backfilled from ip_address (the original activation
-- IP) so the first verification from a different IP is detected rather
-- than silently seeding last_verified_ip.
ALTER TABLE activations
    ADD COLUMN IF NOT EXISTS last_verified_ip TEXT NOT NULL DEFAULT '';

UPDATE activations
   SET last_verified_ip = ip_address
 WHERE last_verified_ip = '' AND ip_address <> '';

