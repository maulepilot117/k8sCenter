package store

import (
	"context"
	"errors"
	"maps"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kubecenter/kubecenter/internal/access"
)

// AccessStore persists isolated shadow records. Nothing here writes legacy
// user mappings, routes Kubernetes requests or makes live policy decisions.
type AccessStore struct{ pool *pgxpool.Pool }

func NewAccessStore(pool *pgxpool.Pool) *AccessStore { return &AccessStore{pool: pool} }

var (
	ErrAccessStale    = errors.New("shadow access evidence or preview is stale")
	ErrAccessConflict = errors.New("shadow access operation already used")
	ErrAccessActor    = errors.New("shadow access administrator required")
)

func (s *AccessStore) ShadowSnapshot(ctx context.Context) (access.Snapshot, error) {
	var out access.Snapshot
	err := pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var err error
		out, err = ReadShadowSnapshot(ctx, tx)
		return err
	})
	if err != nil {
		return access.Snapshot{}, err
	}
	return out, nil
}

func shadowRows[T any](ctx context.Context, tx pgx.Tx, query string, dst *[]T) error {
	rows, err := tx.Query(ctx, query)
	if err != nil {
		return err
	}
	*dst, err = pgx.CollectRows(rows, pgx.RowToStructByPos[T])
	return err
}

// ReadShadowSnapshot lets an operator export legacy records in the same
// repeatable-read transaction. Writers instead hold the access_state row.
// Deleted local accounts and superseded cluster generations remain visible
// for historical attribution but cannot contribute proposed permissions.
func ReadShadowSnapshot(ctx context.Context, tx pgx.Tx) (access.Snapshot, error) {
	var s access.Snapshot
	// Shadow-only installations predating migration 71 have no pilot flag.
	if err := tx.QueryRow(ctx, `SELECT installation_id::text,revision,
		COALESCE((to_jsonb(st)->>'pilot_enabled')::boolean,false) FROM access_state st`).Scan(&s.InstallationID, &s.Revision, &s.Managed); err != nil {
		return access.Snapshot{}, err
	}
	if err := shadowRows(ctx, tx, `SELECT p.id::text,p.provider,p.instance,p.subject,p.display_name,p.kubernetes_username,
        p.suspended OR (p.provider='local' AND u.id IS NULL), COALESCE('admin'=ANY(u.roles),false),
        p.provider='local' AND u.id IS NULL, p.observed_at,p.expires_at
        FROM access_principals p LEFT JOIN local_users u ON u.id=p.subject AND p.provider='local'
        ORDER BY p.id`, &s.Principals); err != nil {
		return access.Snapshot{}, err
	}
	if err := shadowRows(ctx, tx, `SELECT id::text,provider,instance,name FROM access_groups ORDER BY id`, &s.Groups); err != nil {
		return access.Snapshot{}, err
	}
	if err := shadowRows(ctx, tx, `SELECT principal_id::text,group_id::text FROM access_memberships ORDER BY principal_id,group_id`, &s.Memberships); err != nil {
		return access.Snapshot{}, err
	}
	rows, err := tx.Query(ctx, `SELECT t.target_id,t.generation,t.marker,t.desired_revision,c.is_local,c.created_at
        FROM access_targets t LEFT JOIN clusters c ON c.id=t.target_id ORDER BY t.target_id,t.generation`)
	if err != nil {
		return access.Snapshot{}, err
	}
	s.Targets, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (access.Target, error) {
		var t access.Target
		var local *bool
		var created *time.Time
		if err := r.Scan(&t.ID, &t.Generation, &t.Marker, &t.Revision, &local, &created); err != nil {
			return t, err
		}
		t.Current = local != nil && (*local && t.Generation == "local" || !*local && created != nil && t.Generation == created.UTC().Format(time.RFC3339Nano))
		return t, nil
	})
	if err != nil {
		return access.Snapshot{}, err
	}
	if err := shadowRows(ctx, tx, `SELECT id::text,target_id,generation,COALESCE(namespace,''),COALESCE(namespace_uid,''),
        role_name,role_uid,rules_digest,binding_name,binding_uid,approved FROM access_catalog ORDER BY id`, &s.Catalog); err != nil {
		return access.Snapshot{}, err
	}
	if err := shadowRows(ctx, tx, `SELECT id::text,COALESCE(principal_id::text,''),COALESCE(group_id::text,''),entry_id::text,
        starts_at,expires_at,revoked_at,version FROM access_grants ORDER BY id`, &s.Grants); err != nil {
		return access.Snapshot{}, err
	}
	return s, nil
}

// A shared write fence is intentionally conservative for shadow imports.
// READ COMMITTED ensures the reads after a lock wait see the winning commit.
func (s *AccessStore) writeShadow(ctx context.Context, actor string, fn func(pgx.Tx, int64, time.Time) error) error {
	return pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if actor != "" {
			if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext($1))", lastAdminLock); err != nil {
				return err
			}
			var ok bool
			err := tx.QueryRow(ctx, `SELECT 'admin'=ANY(roles) AND NOT EXISTS (
				SELECT FROM access_principals p CROSS JOIN access_state st
				WHERE p.provider='local' AND p.subject=$1 AND p.suspended
				AND (to_jsonb(st)->>'pilot_enabled')::boolean)
				FROM local_users WHERE id=$1 FOR SHARE`, actor).Scan(&ok)
			if errors.Is(err, pgx.ErrNoRows) || err == nil && !ok {
				return ErrAccessActor
			}
			if err != nil {
				return err
			}
		}
		var rev int64
		if err := tx.QueryRow(ctx, "SELECT revision FROM access_state FOR UPDATE").Scan(&rev); err != nil {
			return err
		}
		var now time.Time
		if err := tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
			return err
		}
		return fn(tx, rev, now.UTC())
	})
}

// Enqueue a desired revision even for an as-yet-unobserved group member.
// Shadow-only rows cannot be picked up by a live writer.
func advanceShadow(ctx context.Context, tx pgx.Tx, targets []access.Target) error {
	var revision int64
	if err := tx.QueryRow(ctx, "UPDATE access_state SET revision=revision+1 RETURNING revision").Scan(&revision); err != nil {
		return err
	}
	for _, t := range targets {
		_, err := tx.Exec(ctx, `WITH bumped AS (
            UPDATE access_targets SET desired_revision=$3 WHERE target_id=$1 AND generation=$2
            RETURNING target_id,generation,desired_revision)
            INSERT INTO access_work(target_id,generation,revision) SELECT * FROM bumped`, t.ID, t.Generation, revision)
		if err != nil {
			return err
		}
	}
	return nil
}

// DirectoryTime timestamps a newly verified directory result on the database
// clock before it waits for the inventory lock. Subtract the full elapsed
// time since verification (including a connection wait) so the sample can
// only shorten its life. Never use this to restamp existing evidence.
func (s *AccessStore) DirectoryTime(ctx context.Context, verifiedAt time.Time) (time.Time, error) {
	var sample time.Time
	if err := s.pool.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&sample); err != nil {
		return time.Time{}, err
	}
	return sample.UTC().Add(-time.Since(verifiedAt)), nil
}

// ObserveIdentity records only a fresh verified identity. Directory evidence
// replaces the external set, never locally managed memberships or suspension.
func (s *AccessStore) ObserveIdentity(ctx context.Context, i access.Identity) (access.Principal, error) {
	if !i.Valid() {
		return access.Principal{}, access.ErrInvalidChange
	}
	var p access.Principal
	var rejected bool
	err := s.writeShadow(ctx, "", func(tx pgx.Tx, rev int64, now time.Time) error {
		var expiry *time.Time
		var before access.Snapshot
		// Local roles and suspension are read in PostgreSQL. Local sign-ins
		// supply no time-limited groups, so replicas' wall clocks are irrelevant.
		observed := now
		if i.Provider == "local" {
			var present bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM local_users WHERE id=$1)`, i.Subject).Scan(&present); err != nil {
				return err
			}
			if !present {
				return access.ErrInvalidChange
			}
		} else {
			observed = i.ObservedAt.UTC().Truncate(time.Microsecond)
			t := i.ExpiresAt.UTC().Truncate(time.Microsecond)
			if observed.After(now) || !t.After(now) {
				return ErrAccessStale
			}
			expiry = &t
			// Capture the old expiry before replacing the observation. A
			// re-login after expiry can restore even an unchanged group set.
			prior, err := ReadShadowSnapshot(ctx, tx)
			if err != nil {
				return err
			}
			before = prior
		}
		err := tx.QueryRow(ctx, `INSERT INTO access_principals(provider,instance,subject,display_name,kubernetes_username,observed_at,expires_at)
            VALUES ($1,$2,$3,$4,$5,$6,$7)
            ON CONFLICT(provider,instance,subject) DO UPDATE SET
            display_name=excluded.display_name,kubernetes_username=excluded.kubernetes_username,
            observed_at=excluded.observed_at,expires_at=excluded.expires_at
            WHERE excluded.provider='local' OR access_principals.observed_at < excluded.observed_at
            RETURNING id::text,provider,instance,subject,display_name,kubernetes_username,suspended,observed_at,expires_at`,
			i.Provider, i.Instance, i.Subject, i.DisplayName, i.KubernetesUsername, observed, expiry).
			Scan(&p.ID, &p.Provider, &p.Instance, &p.Subject, &p.DisplayName, &p.KubernetesUsername, &p.Suspended, &p.ObservedAt, &p.ExpiresAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrAccessStale
		}
		if err != nil {
			return err
		}
		// Local observations cannot change grants or membership. A new
		// principal cannot have any existing grants referencing its UUID.
		if i.Provider == "local" {
			return advanceShadow(ctx, tx, nil)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM access_memberships m USING access_groups g
                WHERE m.principal_id=$1 AND m.group_id=g.id AND g.provider<>'local'`, p.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO access_groups(provider,instance,name)
                SELECT $1,$2,unnest($3::text[]) ON CONFLICT(provider,instance,name) DO NOTHING`, i.Provider, i.Instance, i.Groups); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO access_memberships(principal_id,group_id)
                SELECT $1,id FROM access_groups WHERE provider=$2 AND instance=$3 AND name=ANY($4::text[])`,
			p.ID, i.Provider, i.Instance, i.Groups); err != nil {
			return err
		}
		after, err := ReadShadowSnapshot(ctx, tx)
		if err != nil {
			return err
		}
		managed, err := managedCapacityTargets(ctx, tx)
		if err != nil {
			return err
		}
		if err := access.CheckManagedCapacity(after, managed, now); err != nil {
			if !errors.Is(err, access.ErrCapacity) {
				return err
			}
			// Rolling back would restore directory evidence already known to
			// be false. Commit removals but no new activation or extension.
			if err := rejectDirectoryActivation(ctx, tx, before, p, now); err != nil {
				return err
			}
			after, err = ReadShadowSnapshot(ctx, tx)
			if err != nil {
				return err
			}
			rejected = true
		}
		return advanceShadow(ctx, tx, identityShadowTargets(before, after, now))
	})
	if err != nil {
		return access.Principal{}, err
	}
	if rejected {
		return access.Principal{}, access.ErrCapacity
	}
	return p, nil
}

// Mode exists even on the shadow-only schema. That schema cannot contain a
// managed target, so no pilot limit is applied to offline inventory.
func managedCapacityTargets(ctx context.Context, tx pgx.Tx) ([]access.Target, error) {
	rows, err := tx.Query(ctx, "SELECT target_id,generation FROM access_targets WHERE mode='managed'")
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (access.Target, error) {
		var t access.Target
		err := r.Scan(&t.ID, &t.Generation)
		return t, err
	})
}

// Only the set of impersonable users and grant groups affects the target
// objects. A group already in use need not be rebound for another member.
func identityShadowTargets(before, after access.Snapshot, now time.Time) []access.Target {
	type key struct{ target, generation string }
	type name struct{ principal, grant string }
	names := func(s access.Snapshot) map[key]map[name]bool {
		out := map[key]map[name]bool{}
		for id, sources := range access.ResolveAllShadow(s, now) {
			for _, src := range sources {
				k := key{src.TargetID, src.Generation}
				if out[k] == nil {
					out[k] = map[name]bool{}
				}
				out[k][name{principal: id}] = true
				out[k][name{grant: src.GrantID}] = true
			}
		}
		return out
	}
	old, current := names(before), names(after)
	var targets []access.Target
	for _, t := range after.Targets {
		k := key{t.ID, t.Generation}
		if t.Current && !maps.Equal(old[k], current[k]) {
			targets = append(targets, t)
		}
	}
	return targets
}

func rejectDirectoryActivation(ctx context.Context, tx pgx.Tx, before access.Snapshot, p access.Principal, now time.Time) error {
	// Preserve the new observation timestamp as a high-water mark against
	// late provider replies. An expired identity stays expired, including
	// its direct grants and memberships in operator-maintained local groups.
	var allowed []string
	expiry := p.ObservedAt.Add(time.Microsecond)
	for _, old := range before.Principals {
		if old.ID == p.ID && old.ExpiresAt != nil && old.ExpiresAt.After(now) {
			expiry = *old.ExpiresAt
			if p.ExpiresAt.Before(expiry) {
				expiry = *p.ExpiresAt
			}
			for _, m := range before.Memberships {
				if m.PrincipalID == p.ID {
					allowed = append(allowed, m.GroupID)
				}
			}
			break
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM access_memberships m USING access_groups g
		WHERE m.principal_id=$1 AND m.group_id=g.id AND g.provider<>'local'
		AND NOT (g.id::text=ANY(COALESCE($2::text[],'{}')))`, p.ID, allowed); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE access_principals SET expires_at=$2 WHERE id=$1`, p.ID, expiry)
	return err
}

// StageShadowCatalog adds pinned operator inventory only. Entries are
// immutable, cannot activate workload access, and are scoped to a generation.
func (s *AccessStore) StageShadowCatalog(ctx context.Context, actor string, target access.Target, entries []access.Entry) error {
	if actor == "" || len(entries) == 0 || len(entries) > 1000 || target.Marker == "" {
		return access.ErrInvalidChange
	}
	return s.writeShadow(ctx, actor, func(tx pgx.Tx, rev int64, now time.Time) error {
		if err := verifyShadowRegistry(ctx, tx, target); err != nil {
			return err
		}
		result, err := tx.Exec(ctx, `INSERT INTO access_targets(target_id,generation,marker) VALUES ($1,$2,$3)
            ON CONFLICT(target_id,generation) DO UPDATE SET marker=excluded.marker
            WHERE access_targets.marker=excluded.marker`, target.ID, target.Generation, target.Marker)
		if err != nil {
			return err
		}
		if result.RowsAffected() == 0 {
			return ErrAccessStale
		}
		for _, e := range entries {
			if e.ID != "" || e.TargetID != target.ID || e.Generation != target.Generation || !e.Valid() {
				return access.ErrInvalidChange
			}
			_, err := tx.Exec(ctx, `INSERT INTO access_catalog(id,target_id,generation,namespace,namespace_uid,
                role_name,role_uid,rules_digest,binding_name,binding_uid)
                VALUES ($1,$2,$3,NULLIF($4,''),NULLIF($5,''),$6,$7,$8,$9,$10)`,
				uuid.NewString(), target.ID, target.Generation, e.Namespace, e.NamespaceUID, e.Role, e.RoleUID, e.RulesDigest, e.BindingName, e.BindingUID)
			if err != nil {
				return err
			}
		}
		return advanceShadow(ctx, tx, []access.Target{target})
	})
}

func verifyShadowRegistry(ctx context.Context, tx pgx.Tx, t access.Target) error {
	var local bool
	var created *time.Time
	err := tx.QueryRow(ctx, `SELECT is_local,created_at FROM clusters WHERE id=$1 FOR SHARE`, t.ID).Scan(&local, &created)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrAccessStale
	}
	if err != nil {
		return err
	}
	if local && t.Generation != "local" || !local && (created == nil || t.Generation != created.UTC().Format(time.RFC3339Nano)) {
		return ErrAccessStale
	}
	return nil
}
