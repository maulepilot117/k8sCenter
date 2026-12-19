-- Reverses 000041. The release before it does not read the list, and the
-- frontend falls back to trusting a hop from a private address.
ALTER TABLE app_settings DROP COLUMN IF EXISTS client_ip_proxy_cidrs;
