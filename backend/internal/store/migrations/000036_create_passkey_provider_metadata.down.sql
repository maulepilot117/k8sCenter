-- Reverses 000036. Only cached provider names are lost; passkeys then show
-- names from the snapshot built into the binary, or "Unknown provider".
DROP TABLE IF EXISTS passkey_provider_metadata;
