-- Access proposals are isolated from local_users and the cluster registry.
-- A single revision fence serializes inventory changes and operator reviews.
CREATE TABLE access_state (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    installation_id uuid NOT NULL DEFAULT gen_random_uuid(),
    revision bigint NOT NULL DEFAULT 0 CHECK (revision >= 0)
);
INSERT INTO access_state DEFAULT VALUES;

CREATE TABLE access_principals (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    provider text NOT NULL CHECK (provider IN ('local','oidc','ldap')),
    instance text NOT NULL CHECK (instance <> ''),
    subject text NOT NULL CHECK (subject <> ''),
    display_name text NOT NULL,
    -- Inventory only. Never link principals or authorize by this alias.
    kubernetes_username text NOT NULL,
    observed_at timestamptz NOT NULL,
    expires_at timestamptz,
    suspended boolean NOT NULL DEFAULT false,
    UNIQUE (provider, instance, subject),
    CHECK ((provider='local' AND instance='local' AND expires_at IS NULL)
        OR (provider<>'local' AND expires_at IS NOT NULL AND expires_at>observed_at
            AND expires_at<=observed_at + interval '15 minutes'))
);

CREATE TABLE access_groups (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    provider text NOT NULL CHECK (provider IN ('local','oidc','ldap')),
    instance text NOT NULL CHECK (instance <> '' AND (provider<>'local' OR instance='local')),
    name text NOT NULL CHECK (name <> ''),
    UNIQUE (provider, instance, name)
);

-- Directory memberships share the observation and expiration of their
-- principal, replaced as a set. An operator can edit only local groups.
CREATE TABLE access_memberships (
    principal_id uuid NOT NULL REFERENCES access_principals,
    group_id uuid NOT NULL REFERENCES access_groups,
    PRIMARY KEY (principal_id, group_id)
);
CREATE INDEX access_members_by_group ON access_memberships(group_id,principal_id);

-- These deliberately outlive registration deletion. The reader joins the
-- current registry by generation and excludes old generations from proposals.
CREATE TABLE access_targets (
    target_id text NOT NULL,
    generation text NOT NULL CHECK (generation <> ''),
    marker text NOT NULL CHECK (marker <> ''),
    mode text NOT NULL DEFAULT 'shadow' CHECK (mode='shadow'),
    desired_revision bigint NOT NULL DEFAULT 0,
    PRIMARY KEY (target_id, generation)
);
CREATE TABLE access_catalog (
    id uuid PRIMARY KEY,
    target_id text NOT NULL,
    generation text NOT NULL,
    namespace text,
    namespace_uid text,
    role_name text NOT NULL CHECK (role_name <> ''),
    role_uid text NOT NULL CHECK (role_uid <> ''),
    rules_digest text NOT NULL CHECK (rules_digest <> ''),
    binding_name text NOT NULL CHECK (binding_name <> ''),
    binding_uid text NOT NULL CHECK (binding_uid <> ''),
    approved boolean NOT NULL DEFAULT true,
    FOREIGN KEY (target_id, generation) REFERENCES access_targets,
    UNIQUE (target_id, generation, binding_uid),
    CHECK ((namespace IS NULL AND namespace_uid IS NULL)
        OR (namespace IS NOT NULL AND namespace <> '' AND namespace_uid IS NOT NULL AND namespace_uid <> ''))
);
CREATE TABLE access_grants (
    id uuid PRIMARY KEY,
    principal_id uuid REFERENCES access_principals,
    group_id uuid REFERENCES access_groups,
    entry_id uuid NOT NULL REFERENCES access_catalog,
    starts_at timestamptz NOT NULL,
    expires_at timestamptz,
    revoked_at timestamptz,
    version bigint NOT NULL,
    actor text NOT NULL,
    reason text NOT NULL,
    CHECK (num_nonnulls(principal_id,group_id)=1),
    CHECK (expires_at IS NULL OR expires_at>starts_at)
);
CREATE UNIQUE INDEX access_one_principal_grant ON access_grants(principal_id,entry_id)
    WHERE principal_id IS NOT NULL AND revoked_at IS NULL;
CREATE UNIQUE INDEX access_one_group_grant ON access_grants(group_id,entry_id)
    WHERE group_id IS NOT NULL AND revoked_at IS NULL;
CREATE INDEX access_grant_expiry ON access_grants(expires_at) WHERE revoked_at IS NULL;
CREATE INDEX access_grant_catalog ON access_grants(entry_id) WHERE revoked_at IS NULL;

CREATE TABLE access_previews (
    id uuid PRIMARY KEY,
    actor text NOT NULL,
    revision bigint NOT NULL,
    expires_at timestamptz NOT NULL,
    review jsonb NOT NULL
);
CREATE INDEX access_preview_expiry ON access_previews(expires_at);
-- Retain operation results independently from expiring preview records.
CREATE TABLE access_changes (
    actor text NOT NULL,
    request_id uuid NOT NULL,
    preview_id uuid UNIQUE NOT NULL,
    revision bigint UNIQUE NOT NULL,
    committed_at timestamptz NOT NULL,
    review jsonb NOT NULL,
    PRIMARY KEY(actor,request_id)
);
-- No live consumer or active work is permitted during the shadow release.
CREATE TABLE access_work (
    target_id text NOT NULL,
    generation text NOT NULL,
    revision bigint NOT NULL,
    state text NOT NULL DEFAULT 'shadow' CHECK (state='shadow'),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (target_id,generation,revision),
    FOREIGN KEY (target_id,generation) REFERENCES access_targets
);
