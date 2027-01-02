DO $$
BEGIN
  IF EXISTS(SELECT FROM access_state WHERE pilot_enabled) THEN
    RAISE EXCEPTION 'Managed access activated. Automatic downgrade is unsafe.';
  END IF;
END $$;
DROP TABLE access_enrollments;
DROP INDEX access_work_retry;
ALTER TABLE access_work DROP CONSTRAINT access_work_state_check,
  ADD CHECK (state='shadow'),
  DROP COLUMN digest, DROP COLUMN lease_id, DROP COLUMN lease_owner,
  DROP COLUMN lease_until, DROP COLUMN observed_at, DROP COLUMN observed_by,
  DROP COLUMN failure, DROP COLUMN retry_at;
ALTER TABLE access_targets DROP CONSTRAINT access_targets_mode_check, ADD CHECK (mode='shadow');
ALTER TABLE access_state DROP COLUMN pilot_enabled;
