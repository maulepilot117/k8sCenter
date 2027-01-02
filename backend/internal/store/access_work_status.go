package store

import (
	"context"
	"github.com/kubecenter/kubecenter/internal/access"
	"time"
)

type AccessStatus struct {
	Ready               bool       `json:"ready"`
	Revision            int64      `json:"revision"`
	Digest              string     `json:"digest"`
	Failure             string     `json:"failure"`
	ObservedAt          *time.Time `json:"observedAt,omitempty"`
	CredentialExpiresAt *time.Time `json:"credentialExpiresAt,omitempty"`
	LeaseUntil          *time.Time `json:"leaseUntil,omitempty"`
}

const accessStatusSQL = `SELECT coalesce(st.pilot_enabled AND t.mode='managed' AND t.marker=$3 AND w.revision=$4
   AND w.state IN ('observed','offered') AND w.failure='' AND w.observed_at>clock_timestamp()-interval '60 seconds'
   AND e.expires_at>clock_timestamp() AND w.digest<>''
   AND ((c.is_local AND t.generation='local') OR (NOT c.is_local AND c.created_at=$5 AND c.api_server_url=e.origin
        AND c.credential_marker=t.marker AND NOT c.allow_insecure_tls)),false),
   w.revision,w.digest,w.failure,w.observed_at,e.expires_at,w.lease_until`

const accessStatusFrom = `
   FROM access_targets t JOIN access_work w USING(target_id,generation)
   LEFT JOIN access_enrollments e USING(target_id,generation)
   LEFT JOIN clusters c ON c.id=t.target_id CROSS JOIN access_state st
   WHERE t.target_id=$1 AND t.generation=$2 AND w.revision=t.desired_revision`

func accessStatusArgs(t access.Target) []any {
	created, _ := time.Parse(time.RFC3339Nano, t.Generation)
	return []any{t.ID, t.Generation, t.Marker, t.Revision, created}
}

func (s *AccessStore) AccessStatus(ctx context.Context, t access.Target) (AccessStatus, error) {
	var out AccessStatus
	err := s.pool.QueryRow(ctx, accessStatusSQL+accessStatusFrom, accessStatusArgs(t)...).Scan(&out.Ready, &out.Revision, &out.Digest, &out.Failure, &out.ObservedAt, &out.CredentialExpiresAt, &out.LeaseUntil)
	return out, err
}

type AccessCredential struct {
	Peer, Origin, RequestSA, CatalogDigest string
	Token                                  string `json:"-"`
	CA                                     []byte `json:"-"`
}

// AccessCredential combines credential and observation in a single primary read.
// Callers still check the configured peer pins, origin and catalog on every use.
func (s *ClusterStore) AccessCredential(ctx context.Context, t access.Target, digest string) (AccessCredential, error) {
	var status AccessStatus
	var out AccessCredential
	var encrypted, ca []byte
	err := s.pool.QueryRow(ctx, accessStatusSQL+`,coalesce(w.observed_by,''),e.origin,e.request_username,e.catalog_digest,e.encrypted_token,c.ca_data`+
		accessStatusFrom+` AND e.target_id IS NOT NULL`, accessStatusArgs(t)...).Scan(&status.Ready, &status.Revision, &status.Digest, &status.Failure, &status.ObservedAt,
		&status.CredentialExpiresAt, &status.LeaseUntil, &out.Peer, &out.Origin, &out.RequestSA, &out.CatalogDigest, &encrypted, &ca)
	if err != nil {
		return AccessCredential{}, err
	}
	if !t.Current || !status.Ready || status.Digest != digest {
		return AccessCredential{}, ErrAccessStale
	}
	if t.Generation != "local" {
		out.CA, err = Decrypt(ca, s.encryptionKey)
		if err != nil || len(out.CA) == 0 {
			return AccessCredential{}, ErrClusterConflict
		}
	}
	token, err := Decrypt(encrypted, s.encryptionKey)
	if err != nil || len(token) == 0 {
		return AccessCredential{}, ErrClusterConflict
	}
	out.Token = string(token)
	return out, nil
}
