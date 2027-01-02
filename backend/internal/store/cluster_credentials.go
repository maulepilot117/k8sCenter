package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var ErrClusterConflict = errors.New("cluster or enrollment changed")

// The two name indexes live on separate tables. Take the same transaction
// lock before reading either index, using a subsequent statement for a
// fresh READ COMMITTED snapshot when another writer just finished.
func lockClusterName(ctx context.Context, tx pgx.Tx, name string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "cluster-name:"+name)
	return err
}

// CredentialPin is established by a verified request credential and the
// immutable UID of kube-system. Older records establish it on first rotation.
type CredentialPin struct {
	Marker   string
	Username string
	UID      string
}

type PendingTarget struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	DisplayName  string    `json:"displayName"`
	APIServerURL string    `json:"apiServerUrl"`
	CAData       []byte    `json:"-"`
	Generation   time.Time `json:"generation"`
	ExpiresAt    time.Time `json:"expiresAt"`
	Status       string    `json:"status"`
}

// ReserveTarget is idempotent per actor and key. A retry never creates a
// second identity or revives a cancelled/expired intent.
func (s *ClusterStore) ReserveTarget(ctx context.Context, t PendingTarget, actor, key string, digest []byte) (PendingTarget, error) {
	ca, err := Encrypt(t.CAData, s.encryptionKey)
	if err != nil {
		return PendingTarget{}, fmt.Errorf("encrypt enrollment CA: %w", err)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return PendingTarget{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err = lockClusterName(ctx, tx, t.Name); err != nil {
		return PendingTarget{}, err
	}
	if _, err = tx.Exec(ctx, `UPDATE pending_cluster_targets SET status='expired' WHERE name=$1 AND status='pending' AND expires_at<=clock_timestamp()`, t.Name); err != nil {
		return PendingTarget{}, err
	}
	// A retry may already have a reservation or a promoted record.
	if _, err = tx.Exec(ctx, `INSERT INTO pending_cluster_targets(id,name,display_name,api_server_url,ca_data,actor_id,request_key,request_digest)
 SELECT $1,$2,$3,$4,$5,$6,$7,$8 WHERE NOT EXISTS(SELECT 1 FROM clusters WHERE name=$2)
 ON CONFLICT DO NOTHING`, t.ID, t.Name, t.DisplayName, t.APIServerURL, ca, actor, key, digest); err != nil {
		return PendingTarget{}, err
	}
	var saved []byte
	err = tx.QueryRow(ctx, `SELECT id,created_at,expires_at,status,request_digest FROM pending_cluster_targets WHERE actor_id=$1 AND request_key=$2 FOR UPDATE`, actor, key).Scan(&t.ID, &t.Generation, &t.ExpiresAt, &t.Status, &saved)
	if errors.Is(err, pgx.ErrNoRows) {
		return PendingTarget{}, ErrClusterNameTaken
	}
	if err != nil {
		return PendingTarget{}, err
	}
	if !bytes.Equal(saved, digest) {
		return PendingTarget{}, ErrClusterConflict
	}
	t.CAData = nil
	t.Generation = t.Generation.UTC()
	t.ExpiresAt = t.ExpiresAt.UTC()
	return t, tx.Commit(ctx)
}

func (s *ClusterStore) CancelTarget(ctx context.Context, id string) error {
	result, err := s.pool.Exec(ctx, `UPDATE pending_cluster_targets SET status='cancelled' WHERE id=$1 AND status IN ('pending','cancelled') AND expires_at>now()`, id)
	if err != nil {
		return err
	}
	if result.RowsAffected() != 1 {
		return ErrClusterConflict
	}
	return nil
}

// PromoteTarget is reserved for the authenticated target component. No
// administrator HTTP route can promote without a verified agent identity.
// The expected generation comes from the authenticated enrollment.
func (s *ClusterStore) PromoteTarget(ctx context.Context, id string, generation time.Time, token string, pin CredentialPin) error {
	if token == "" || pin.Marker == "" || pin.Username == "" {
		return ErrClusterConflict
	}
	enc, err := Encrypt([]byte(token), s.encryptionKey)
	if err != nil {
		return err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var name string
	err = tx.QueryRow(ctx, `SELECT name FROM pending_cluster_targets WHERE id=$1`, id).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrClusterConflict
	}
	if err != nil {
		return err
	}
	if err = lockClusterName(ctx, tx, name); err != nil {
		return err
	}
	result, err := tx.Exec(ctx, `WITH promoted AS (
 UPDATE pending_cluster_targets SET status='promoted'
 WHERE id=$1 AND created_at=$2 AND status='pending' AND expires_at>clock_timestamp()
 RETURNING id,name,display_name,api_server_url,ca_data,created_at)
 INSERT INTO clusters(id,name,display_name,api_server_url,ca_data,created_at,auth_data,credential_marker,request_username,request_uid)
 SELECT id,name,display_name,api_server_url,ca_data,created_at,$3,$4,$5,$6 FROM promoted`, id, generation, enc, pin.Marker, pin.Username, pin.UID)
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == pgUniqueViolation {
		return ErrClusterNameTaken
	}
	if err != nil {
		return err
	}
	if result.RowsAffected() != 1 {
		return ErrClusterConflict
	}
	return tx.Commit(ctx)
}

// RotateCredential swaps only after the caller verifies the replacement
// against this immutable origin, CA and identity. Probes do not advance
// credential_revision and cannot invalidate a correctly verified candidate.
func (s *ClusterStore) RotateCredential(ctx context.Context, current *ClusterRecord, token string, pin CredentialPin) error {
	if current == nil || current.IsLocal || len(current.CAData) == 0 || current.AllowInsecureTLS || token == "" || pin.Marker == "" || pin.Username == "" || (current.CredentialPin != (CredentialPin{}) && current.CredentialPin != pin) {
		return ErrClusterConflict
	}
	enc, err := Encrypt([]byte(token), s.encryptionKey)
	if err != nil {
		return err
	}
	result, err := s.pool.Exec(ctx, `UPDATE clusters
 SET auth_data=$1, credential_revision=credential_revision+1, credential_marker=$2, request_username=$3, request_uid=$4,
 updated_at=clock_timestamp(), status='unknown', status_message='', last_probed_at=NULL
 WHERE id=$5 AND created_at=$6 AND credential_revision=$7 AND api_server_url=$8 AND ca_data=$9 AND NOT allow_insecure_tls AND NOT is_local AND auth_type='token'
 AND ((credential_marker='' AND request_username='' AND request_uid='') OR (credential_marker=$2 AND request_username=$3 AND request_uid=$4))`,
		enc, pin.Marker, pin.Username, pin.UID, current.ID, current.CreatedAt, current.CredentialRevision, current.APIServerURL, current.CAData)
	if err != nil {
		return err
	}
	if result.RowsAffected() != 1 {
		return ErrClusterConflict
	}
	return nil
}
