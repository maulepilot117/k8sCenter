DO $$
BEGIN
  IF EXISTS (SELECT FROM access_state WHERE pilot_config_digest IS NOT NULL) THEN
    RAISE EXCEPTION 'Active managed configuration. Stop replicas and review the recovery policy before removing the configuration pin.';
  END IF;
END $$;
ALTER TABLE access_state DROP COLUMN pilot_config_digest;
