DO $$ BEGIN
    IF EXISTS(SELECT FROM access_state WHERE pilot_enabled) THEN
        RAISE EXCEPTION 'pilot sessions must be retained';
    END IF;
END $$;
DROP TRIGGER access_suspend ON access_principals;
DROP FUNCTION access_end_suspended_sessions();
DROP TABLE access_refresh;
DROP TABLE access_sessions;
