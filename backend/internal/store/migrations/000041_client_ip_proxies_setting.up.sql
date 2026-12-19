-- The proxies the frontend accepts a forwarded client IP from. Migration
-- 000041. Re-runnable (IF NOT EXISTS, COMMENT ON).
--
-- The frontend reads the browser's address from X-Forwarded-For only when
-- the connection comes from one of these CIDR blocks. An admin saves them
-- under Settings; server.clientIPProxyCIDRs presets them and then wins.
-- Empty means none saved: the frontend keeps its default, trusting a hop
-- from a private address.
--
-- Purely additive: the singleton row takes the default.

ALTER TABLE app_settings
    ADD COLUMN IF NOT EXISTS client_ip_proxy_cidrs TEXT[] NOT NULL DEFAULT '{}';

COMMENT ON COLUMN app_settings.client_ip_proxy_cidrs IS
    'CIDR blocks of the proxies the frontend accepts X-Forwarded-For from, saved by an admin. Ignored while server.clientIPProxyCIDRs presets them.';
