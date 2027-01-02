ALTER TABLE access_state ADD COLUMN pilot_config_digest bytea
    CHECK (pilot_config_digest IS NULL OR
           (pilot_enabled AND octet_length(pilot_config_digest) = 32));
