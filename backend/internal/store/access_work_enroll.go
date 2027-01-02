package store

import (
	"bytes"
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/access"
	"github.com/kubecenter/kubecenter/internal/accesswire"
)

// ConfigurePilot is a one-way gate. Call only after validating the operator's
// configuration. Every startup, including disabled mode, checks the latch.
func (s *AccessStore) ConfigurePilot(ctx context.Context, enabled bool) error {
	tag, err := s.pool.Exec(ctx, `UPDATE access_state SET pilot_enabled=$1 WHERE NOT pilot_enabled OR $1`, enabled)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errors.New("managed access was enabled; refusing unsafe downgrade")
	}
	return nil
}

// AccessEndpoint describes the destination before any credential is sent.
// Private fields are the fence for rechecking after the independent API probe.
type AccessEndpoint struct {
	Local        bool
	CA           []byte
	origin, name string
	created      time.Time
	pending      bool
	revision     int64
}

func (s *ClusterStore) AccessEndpoint(ctx context.Context, req accesswire.SyncRequest) (AccessEndpoint, error) {
	var ep AccessEndpoint
	var ca []byte
	var marker string
	err := s.pool.QueryRow(ctx, `
        WITH candidates AS (
          SELECT name,created_at,api_server_url,is_local,ca_data,credential_marker,false AS pending FROM clusters
          WHERE id=$1 AND NOT allow_insecure_tls
          UNION ALL
          SELECT name,created_at,api_server_url,false,ca_data,'',true FROM pending_cluster_targets
          WHERE id=$1 AND status='pending' AND expires_at>clock_timestamp()
            AND NOT EXISTS (SELECT FROM clusters WHERE id=$1)
        )
        SELECT c.name,c.created_at,c.api_server_url,c.is_local,c.ca_data,c.credential_marker,c.pending,coalesce(e.credential_revision,0)
        FROM candidates c CROSS JOIN access_state st
        LEFT JOIN access_enrollments e ON e.target_id=$1 AND e.generation=$3
        WHERE st.pilot_enabled AND st.installation_id::text=$2`,
		req.TargetID, req.InstallationID, req.Generation).Scan(&ep.name, &ep.created, &ep.origin, &ep.Local, &ca, &marker, &ep.pending, &ep.revision)
	if err != nil {
		return AccessEndpoint{}, err
	}
	if ep.Local {
		if req.Generation != "local" {
			return AccessEndpoint{}, ErrClusterConflict
		}
		return ep, nil
	}
	if req.Generation != ep.created.UTC().Format(time.RFC3339Nano) || req.Origin != ep.origin ||
		!ep.pending && marker != req.Marker {
		return AccessEndpoint{}, ErrClusterConflict
	}
	ep.CA, err = Decrypt(ca, s.encryptionKey)
	if err != nil || len(ep.CA) == 0 {
		return AccessEndpoint{}, ErrClusterConflict
	}
	return ep, nil
}

// promoteManaged consumes a live reservation under the same name lock as
// legacy registration. Promotion, catalog and encrypted token commit together.
func (s *ClusterStore) promoteManaged(ctx context.Context, tx pgx.Tx, ep AccessEndpoint, req accesswire.SyncRequest, pin CredentialPin) error {
	if ep.pending {
		if err := lockClusterName(ctx, tx, ep.name); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `WITH promoted AS (
           UPDATE pending_cluster_targets SET status='promoted'
           WHERE id=$1 AND created_at=$2 AND status='pending' AND expires_at>clock_timestamp()
           RETURNING id,name,display_name,api_server_url,ca_data,created_at)
           INSERT INTO clusters(id,name,display_name,api_server_url,ca_data,created_at,auth_type,auth_data,credential_marker,request_username,request_uid)
           SELECT id,name,display_name,api_server_url,ca_data,created_at,'managed',''::bytea,$3,$4,$5 FROM promoted`,
			req.TargetID, ep.created, pin.Marker, pin.Username, pin.UID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return ErrClusterConflict
		}
	}
	var ca []byte
	err := tx.QueryRow(ctx, `SELECT ca_data FROM clusters WHERE id=$1 AND created_at=$2 AND api_server_url=$3
        AND is_local=$4 AND NOT allow_insecure_tls AND (is_local OR credential_marker=$5) FOR SHARE`,
		req.TargetID, ep.created, ep.origin, ep.Local, req.Marker).Scan(&ca)
	if err != nil {
		return err
	}
	if !ep.Local {
		verified, err := Decrypt(ca, s.encryptionKey)
		if err != nil || !bytes.Equal(verified, ep.CA) {
			return ErrClusterConflict
		}
	}
	return nil
}

// EnrollAccess runs only after the mTLS peer, catalog, API marker and request
// identity are verified. Never hold database locks while contacting Kubernetes.
func (s *ClusterStore) EnrollAccess(ctx context.Context, ep AccessEndpoint, req accesswire.SyncRequest, pin CredentialPin) error {
	if req.Token == "" || req.TokenExpiresAt.IsZero() || pin.Marker != req.Marker || pin.Username != req.RequestSA || pin.UID == "" ||
		req.GuardDigest == "" || len(req.Catalog) == 0 {
		return ErrClusterConflict
	}
	token, err := Encrypt([]byte(req.Token), s.encryptionKey)
	if err != nil {
		return err
	}
	digest := accesswire.CatalogDigest(req.Catalog)
	target := access.Target{ID: req.TargetID, Generation: req.Generation, Marker: req.Marker}
	return NewAccessStore(s.pool).writeShadow(ctx, "", func(tx pgx.Tx, _ int64, now time.Time) error {
		if err := s.promoteManaged(ctx, tx, ep, req, pin); err != nil {
			return err
		}
		if ep.revision == 0 {
			if err := installCatalog(ctx, tx, target, req.Catalog); err != nil {
				return err
			}
		}
		// Never let a delayed renewal replace a newer credential. The jitter
		// is selected once per actual expiry, never resampled at poll time.
		tag, err := tx.Exec(ctx, `INSERT INTO access_enrollments AS e
          (target_id,generation,origin,catalog_digest,guard_digest,request_username,request_uid,encrypted_token,expires_at,renew_at)
          SELECT $1,$2,$3,$4,$5,$6,$7,$8,$9::timestamptz,
            $9::timestamptz - ($9::timestamptz-clock_timestamp())*(0.25+random()*0.05)
          FROM access_state WHERE pilot_enabled AND installation_id::text=$10
            AND $9::timestamptz > clock_timestamp()+interval '30 seconds' AND $9::timestamptz <= clock_timestamp()+interval '2 hours'
          ON CONFLICT(target_id,generation) DO UPDATE SET encrypted_token=excluded.encrypted_token,
            expires_at=excluded.expires_at,renew_at=excluded.renew_at,credential_revision=e.credential_revision+1
          WHERE e.origin=excluded.origin AND e.request_username=excluded.request_username AND e.request_uid=excluded.request_uid
            AND e.guard_digest=excluded.guard_digest AND e.catalog_digest=excluded.catalog_digest
            AND e.credential_revision=$11 AND e.expires_at<=excluded.expires_at`,
			req.TargetID, req.Generation, req.Origin, digest, req.GuardDigest, pin.Username, pin.UID, token, req.TokenExpiresAt, req.InstallationID, ep.revision)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return ErrClusterConflict
		}
		return nil
	})
}

// Preserve immutable preview/grant IDs for an exactly matching shadow catalog.
// Replacing a namespace, role or binding never implicitly carries a grant.
func installCatalog(ctx context.Context, tx pgx.Tx, t access.Target, entries []accesswire.Entry) error {
	tag, err := tx.Exec(ctx, `INSERT INTO access_targets(target_id,generation,marker,mode) VALUES ($1,$2,$3,'managed')
       ON CONFLICT(target_id,generation) DO UPDATE SET mode='managed'
       WHERE access_targets.mode='shadow' AND access_targets.marker=excluded.marker`, t.ID, t.Generation, t.Marker)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrClusterConflict
	}
	var count int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM access_catalog WHERE target_id=$1 AND generation=$2`, t.ID, t.Generation).Scan(&count); err != nil {
		return err
	}
	if count > 0 && count != len(entries) {
		return ErrClusterConflict
	}
	for _, e := range entries {
		item := access.Entry{TargetID: t.ID, Generation: t.Generation, Approved: true, Namespace: e.Namespace, NamespaceUID: e.NamespaceUID, Role: e.Role,
			RoleUID: e.RoleUID, RulesDigest: e.RulesDigest, BindingName: e.BindingName, BindingUID: e.BindingUID}
		if !item.Valid() || e.Namespace == "" {
			return ErrClusterConflict
		}
		tag, err := tx.Exec(ctx, `INSERT INTO access_catalog AS c(id,target_id,generation,namespace,namespace_uid,role_name,role_uid,rules_digest,binding_name,binding_uid)
         VALUES (gen_random_uuid(),$1,$2,$3,$4,$5,$6,$7,$8,$9)
         ON CONFLICT(target_id,generation,binding_uid) DO UPDATE SET approved=true
         WHERE c.approved AND c.namespace=excluded.namespace AND c.namespace_uid=excluded.namespace_uid AND c.role_name=excluded.role_name
           AND c.role_uid=excluded.role_uid AND c.rules_digest=excluded.rules_digest AND c.binding_name=excluded.binding_name`,
			t.ID, t.Generation, e.Namespace, e.NamespaceUID, e.Role, e.RoleUID, e.RulesDigest, e.BindingName, e.BindingUID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return ErrClusterConflict
		}
	}
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM access_catalog WHERE target_id=$1 AND generation=$2`, t.ID, t.Generation).Scan(&count); err != nil {
		return err
	}
	if count != len(entries) {
		return ErrClusterConflict
	}
	// Promotion may inherit an existing shadow catalog and its grants.
	// Refuse an oversized snapshot before making the promotion durable.
	snap, err := ReadShadowSnapshot(ctx, tx)
	if err != nil {
		return err
	}
	var now time.Time
	if err := tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
		return err
	}
	if err := access.CheckManagedCapacity(snap, []access.Target{t}, now); err != nil {
		return err
	}
	return advanceShadow(ctx, tx, []access.Target{t})
}
