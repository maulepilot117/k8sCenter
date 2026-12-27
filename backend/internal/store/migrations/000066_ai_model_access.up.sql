-- Upgrade is deny-preserving. These markers are restrictions, never grants.
-- Keep them independent of credential revisions and registration deletion.
CREATE TABLE ai_model_governance (
    kind text NOT NULL CHECK (kind IN ('registration','route','origin')),
    ref text NOT NULL,
    PRIMARY KEY (kind,ref)
);

-- A cloned gateway, including another deployment path on the same origin,
-- must still go through review. This key can only impose restrictions.
CREATE FUNCTION ai_model_origin(endpoint text) RETURNS text
LANGUAGE sql IMMUTABLE STRICT AS $$
    SELECT encode(sha256(convert_to(regexp_replace(split_part(
        regexp_replace(lower(btrim(endpoint)), '^https?://', ''), '/', 1),
        '[.]?(:443|:80)?$', ''), 'UTF8')), 'hex')
$$;

-- Hold writers through trigger installation so the backfills include every
-- legacy write that committed before tracking began.
LOCK TABLE clusters, ai_connections, ai_policies IN SHARE ROW EXCLUSIVE MODE;

INSERT INTO ai_model_governance
    SELECT 'registration',id FROM clusters
    UNION SELECT 'registration','local' FROM clusters WHERE is_local
    UNION SELECT 'route',id::text FROM ai_connections
    UNION SELECT 'origin',ai_model_origin(endpoint) FROM ai_connections;

-- Route-specific budgets, including expired windows, must still be found
-- when a key is replaced or the original connection moves to another host.
CREATE TABLE ai_model_origins (
    route_id uuid NOT NULL REFERENCES ai_connections(id) ON DELETE CASCADE,
    origin text NOT NULL,
    PRIMARY KEY (route_id,origin)
);
INSERT INTO ai_model_origins SELECT id,ai_model_origin(endpoint) FROM ai_connections;
CREATE INDEX ai_model_origins_by_origin ON ai_model_origins (origin,route_id);

-- Remember both the original origin and any later destination of an upgraded
-- route. Older writers can still rotate shared credentials during rollout.
CREATE FUNCTION ai_track_model_origin() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO ai_model_origins VALUES (NEW.id,ai_model_origin(NEW.endpoint))
        ON CONFLICT DO NOTHING;
    -- Personal key moves cannot mark a new origin as governed for everyone.
    IF NEW.shared AND EXISTS (SELECT FROM ai_model_governance WHERE
        (kind='route' AND ref=NEW.id::text) OR
        (kind='origin' AND ref=ai_model_origin(NEW.endpoint))) THEN
        INSERT INTO ai_model_governance VALUES
            ('route',NEW.id::text),('origin',ai_model_origin(NEW.endpoint))
        ON CONFLICT DO NOTHING;
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER ai_track_model_origin AFTER INSERT OR UPDATE OF endpoint ON ai_connections
    FOR EACH ROW EXECUTE FUNCTION ai_track_model_origin();

-- A choice pins the administrator-owned template. Personal credentials are
-- pinned only on the selecting user's default. Rotation must remain possible.
CREATE TABLE ai_model_access (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    revision bigint NOT NULL DEFAULT 1 CHECK (revision>0),
    owner_id text NOT NULL CHECK (octet_length(owner_id) BETWEEN 1 AND 1024),
    binding_id uuid NOT NULL REFERENCES clusters(ai_binding_id) ON DELETE CASCADE,
    generation text NOT NULL CHECK (generation<>''),
    route_id uuid NOT NULL REFERENCES ai_connections(id),
    route_revision bigint NOT NULL CHECK (route_revision>0),
    model text NOT NULL CHECK (octet_length(model) BETWEEN 1 AND 1024),
    audience text[] NOT NULL DEFAULT '{}' CHECK (cardinality(audience)<=128 AND array_position(audience,NULL) IS NULL),
    billing text NOT NULL CHECK (billing IN ('shared_credential','personal_key')),
    data_scope text NOT NULL CHECK (data_scope IN ('chat','summaries')),
    UNIQUE (binding_id,id)
);

-- The first choice initializes a revision under the registration lock.
-- Any explicit policy write, including an empty replacement by an older
-- writer during an upgrade, requires governance from then on.
CREATE FUNCTION ai_track_model_policy() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP='UPDATE' OR NOT EXISTS (
        SELECT FROM ai_model_access WHERE binding_id=NEW.binding_id AND generation=NEW.generation
    ) THEN
        INSERT INTO ai_model_governance
            SELECT 'registration',CASE WHEN is_local THEN 'local' ELSE id END
            FROM clusters WHERE ai_binding_id=NEW.binding_id
        ON CONFLICT DO NOTHING;
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER ai_track_model_policy AFTER INSERT OR UPDATE OF revision ON ai_policies
    FOR EACH ROW EXECUTE FUNCTION ai_track_model_policy();

CREATE TABLE ai_model_defaults (
    actor_id text NOT NULL CHECK (octet_length(actor_id) BETWEEN 1 AND 1024),
    binding_id uuid NOT NULL,
    revision bigint NOT NULL DEFAULT 1 CHECK (revision>0),
    access_id uuid NOT NULL,
    access_revision bigint NOT NULL CHECK (access_revision>0),
    personal_id uuid REFERENCES ai_connections(id),
    personal_revision bigint,
    PRIMARY KEY (binding_id,actor_id),
    FOREIGN KEY (binding_id,access_id) REFERENCES ai_model_access(binding_id,id) ON DELETE CASCADE,
    CHECK ((personal_id IS NULL AND personal_revision IS NULL) OR
           (personal_id IS NOT NULL AND personal_revision IS NOT NULL AND personal_revision>0))
);

-- Like grant_id, access_id outlives the authorization it identifies.
ALTER TABLE ai_consents ADD COLUMN access_id uuid, ALTER COLUMN grant_id DROP NOT NULL,
    ADD CONSTRAINT ai_consent_authority CHECK (
        (grant_id IS NOT NULL AND access_id IS NULL) OR
        (grant_id IS NULL AND access_id IS NOT NULL AND purpose='investigation')
    );
