package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ClusterRecord represents a registered cluster in the database.
type ClusterRecord struct {
	CredentialRevision int64         `json:"credentialRevision"`
	CredentialPin      CredentialPin `json:"-"`
	ID                 string        `json:"id"`
	Name               string        `json:"name"`
	DisplayName        string        `json:"displayName,omitempty"`
	APIServerURL       string        `json:"apiServerUrl"`
	CAData             []byte        `json:"-"`
	AuthType           string        `json:"authType"` // "token", "certificate"
	AuthData           []byte        `json:"-"`        // encrypted credentials
	Status             string        `json:"status"`
	StatusMessage      string        `json:"statusMessage,omitempty"`
	K8sVersion         string        `json:"k8sVersion,omitempty"`
	NodeCount          int           `json:"nodeCount"`
	IsLocal            bool          `json:"isLocal"`
	// AllowInsecureTLS opts a cluster into the legacy "no CA data → skip TLS
	// verification" behavior. Defaults to false; cluster_router refuses to
	// build a remote rest.Config when CAData is empty and this is false.
	// Admin-only at the API layer (handle_clusters). F#5 security audit
	// 2026-05-22.
	AllowInsecureTLS bool       `json:"allowInsecureTLS"`
	CreatedAt        time.Time  `json:"createdAt"`
	UpdatedAt        time.Time  `json:"updatedAt"`
	LastProbedAt     *time.Time `json:"lastProbedAt,omitempty"`
}

// ClusterStore handles CRUD for the clusters table.
// Credentials are encrypted at rest using AES-256-GCM.
type ClusterStore struct {
	pool          *pgxpool.Pool
	encryptionKey string // master secret for encrypting credentials
}

// NewClusterStore creates a cluster store backed by PostgreSQL.
// The encryptionKey is used to encrypt/decrypt credential data at rest.
func NewClusterStore(pool *pgxpool.Pool, encryptionKey string) *ClusterStore {
	return &ClusterStore{pool: pool, encryptionKey: encryptionKey}
}

// List returns all registered clusters.
func (s *ClusterStore) List(ctx context.Context) ([]ClusterRecord, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, name, COALESCE(display_name, ''), api_server_url, auth_type, status,
		       COALESCE(status_message, ''), COALESCE(k8s_version, ''), node_count, is_local,
		       allow_insecure_tls, credential_revision,
		       created_at, updated_at, last_probed_at
		FROM clusters ORDER BY is_local DESC, name ASC`)
	if err != nil {
		return nil, fmt.Errorf("listing clusters: %w", err)
	}
	defer rows.Close()

	var clusters []ClusterRecord
	for rows.Next() {
		var c ClusterRecord
		if err := rows.Scan(&c.ID, &c.Name, &c.DisplayName, &c.APIServerURL, &c.AuthType,
			&c.Status, &c.StatusMessage, &c.K8sVersion, &c.NodeCount, &c.IsLocal,
			&c.AllowInsecureTLS, &c.CredentialRevision,
			&c.CreatedAt, &c.UpdatedAt, &c.LastProbedAt); err != nil {
			return nil, fmt.Errorf("scanning cluster: %w", err)
		}
		clusters = append(clusters, c)
	}
	return clusters, rows.Err()
}

// Get returns a single cluster by ID, including credentials.
func (s *ClusterStore) Get(ctx context.Context, id string) (*ClusterRecord, error) {
	var c ClusterRecord
	err := s.pool.QueryRow(ctx, `
		SELECT id, name, COALESCE(display_name, ''), api_server_url, ca_data, auth_type, auth_data,
		       status, COALESCE(status_message, ''), COALESCE(k8s_version, ''), node_count, is_local,
		       allow_insecure_tls, credential_revision, credential_marker, request_username, request_uid,
		       created_at, updated_at, last_probed_at
		FROM clusters WHERE id = $1`, id).Scan(
		&c.ID, &c.Name, &c.DisplayName, &c.APIServerURL, &c.CAData, &c.AuthType, &c.AuthData,
		&c.Status, &c.StatusMessage, &c.K8sVersion, &c.NodeCount, &c.IsLocal,
		&c.AllowInsecureTLS, &c.CredentialRevision, &c.CredentialPin.Marker, &c.CredentialPin.Username, &c.CredentialPin.UID,
		&c.CreatedAt, &c.UpdatedAt, &c.LastProbedAt)
	if err != nil {
		return nil, fmt.Errorf("getting cluster %s: %w", id, err)
	}
	return &c, nil
}

// ErrClusterNameTaken is returned by Create when another cluster already has
// the name.
var ErrClusterNameTaken = errors.New("a cluster with this name is already registered")

// ErrClusterNotFound is returned by Delete when no remote cluster has the id.
var ErrClusterNotFound = errors.New("cluster not found or is the local cluster")

// Create inserts a new cluster with encrypted credentials.
func (s *ClusterStore) Create(ctx context.Context, c ClusterRecord) error {
	encAuthData, err := Encrypt(c.AuthData, s.encryptionKey)
	if err != nil {
		return fmt.Errorf("encrypting auth data: %w", err)
	}
	var encCAData []byte
	if len(c.CAData) > 0 {
		encCAData, err = Encrypt(c.CAData, s.encryptionKey)
		if err != nil {
			return fmt.Errorf("encrypting CA data: %w", err)
		}
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("opening cluster registration: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err = lockClusterName(ctx, tx, c.Name); err != nil {
		return fmt.Errorf("locking cluster name: %w", err)
	}
	var reserved bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pending_cluster_targets WHERE name=$1 AND status='pending' AND expires_at>clock_timestamp())`, c.Name).Scan(&reserved); err != nil {
		return fmt.Errorf("checking reserved cluster name: %w", err)
	}
	if reserved {
		return ErrClusterNameTaken
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO clusters (id, name, display_name, api_server_url, ca_data, auth_type, auth_data, is_local, allow_insecure_tls,
		                      credential_marker, request_username, request_uid)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
		c.ID, c.Name, c.DisplayName, c.APIServerURL, encCAData, c.AuthType, encAuthData, c.IsLocal, c.AllowInsecureTLS,
		c.CredentialPin.Marker, c.CredentialPin.Username, c.CredentialPin.UID)
	if err != nil {
		// The id is a fresh random value, so name is the unique key a clash hits.
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == pgUniqueViolation {
			return ErrClusterNameTaken
		}
		return fmt.Errorf("creating cluster: %w", err)
	}
	return tx.Commit(ctx)
}

// UpdateProbeStatus fences a probe against the precise revision it read.
// A newer probe, an edit or deletion invalidates both the write and the
// corresponding status-change notification.
func (s *ClusterStore) UpdateProbeStatus(ctx context.Context, cluster *ClusterRecord, status, message, k8sVersion string, nodeCount int) error {
	result, err := s.pool.Exec(ctx, `
 UPDATE clusters SET status=$2,status_message=$3,k8s_version=$4,node_count=$5,
 last_probed_at=NOW(),updated_at=NOW()
 WHERE id=$1 AND updated_at=$6 AND created_at=$7 AND credential_revision=$8`, cluster.ID, status, message, k8sVersion, nodeCount, cluster.UpdatedAt, cluster.CreatedAt, cluster.CredentialRevision)
	if err != nil {
		return fmt.Errorf("updating probe status: %w", err)
	}
	if result.RowsAffected() == 0 {
		return errors.New("cluster changed during probe")
	}
	return nil
}

// UpdateStatus updates a cluster's health status.
func (s *ClusterStore) UpdateStatus(ctx context.Context, id, status, message, k8sVersion string, nodeCount int) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE clusters SET status = $2, status_message = $3, k8s_version = $4, node_count = $5,
		       last_probed_at = NOW(), updated_at = NOW()
		WHERE id = $1`, id, status, message, k8sVersion, nodeCount)
	if err != nil {
		return fmt.Errorf("updating cluster status: %w", err)
	}
	return nil
}

// Delete removes a cluster together with its compliance history, in one
// transaction. compliance_snapshots and compliance_snapshot_gaps have no FK to
// clusters, so they are deleted here; the identity row goes by cascade.
func (s *ClusterStore) Delete(ctx context.Context, id string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("deleting cluster: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	result, err := tx.Exec(ctx, `DELETE FROM clusters WHERE id = $1 AND is_local = false`, id)
	if err != nil {
		return fmt.Errorf("deleting cluster: %w", err)
	}
	if result.RowsAffected() == 0 {
		return ErrClusterNotFound
	}
	for _, table := range []string{"compliance_snapshots", "compliance_snapshot_gaps"} {
		if _, err := tx.Exec(ctx, `DELETE FROM `+table+` WHERE cluster_id = $1`, id); err != nil {
			return fmt.Errorf("deleting cluster compliance history: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("deleting cluster: %w", err)
	}
	return nil
}

// EnsureLocal creates the local cluster record if it doesn't exist.
func (s *ClusterStore) EnsureLocal(ctx context.Context, clusterID, apiServerURL string) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO clusters (id, name, display_name, api_server_url, auth_type, auth_data, is_local, status)
		VALUES ($1, $1, 'Local Cluster', $2, 'in-cluster', '{}', true, 'connected')
		ON CONFLICT (id) DO UPDATE SET api_server_url = $2, status = 'connected', updated_at = NOW()`,
		clusterID, apiServerURL)
	if err != nil {
		return fmt.Errorf("ensuring local cluster: %w", err)
	}
	return nil
}

// EnsureManagedLocal atomically activates managed routing, pins the replica
// configuration, and establishes the local ID. Existing credentials and
// registration timestamps are never updated, even on a conflicting ID.
func (s *ClusterStore) EnsureManagedLocal(ctx context.Context, id string, digest [32]byte) error {
	if id == "" || digest == ([32]byte{}) {
		return ErrClusterConflict
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// This update also serializes first startups, even when no local row exists.
	tag, err := tx.Exec(ctx, `UPDATE access_state
	    SET pilot_enabled=true, pilot_config_digest=$1
	    WHERE singleton AND (pilot_config_digest IS NULL OR pilot_config_digest=$1)`, digest[:])
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errors.New("managed configuration differs from the active installation")
	}
	if err := lockClusterName(ctx, tx, id); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO clusters(id,name,display_name,api_server_url,auth_type,auth_data,is_local,status)
	    SELECT $1,$1,'Local Cluster','in-cluster','in-cluster','{}',true,'connected'
	    WHERE NOT EXISTS(SELECT FROM clusters WHERE is_local)
	      AND NOT EXISTS(SELECT FROM pending_cluster_targets WHERE (name=$1 OR id=$1)
	        AND status='pending' AND expires_at>clock_timestamp())
	    ON CONFLICT DO NOTHING`, id)
	if err != nil {
		return err
	}
	var matches bool
	if err := tx.QueryRow(ctx, `SELECT count(*)=1 AND bool_and(id=$1) FROM clusters WHERE is_local`, id).Scan(&matches); err != nil {
		return err
	}
	if !matches {
		return ErrClusterConflict
	}
	return tx.Commit(ctx)
}

// CheckManagedLocal fails closed on standby connections and restored or
// reconfigured databases, including while an operator has cleared the pin.
func (s *ClusterStore) CheckManagedLocal(ctx context.Context, id string, digest [32]byte) error {
	var ok bool
	err := s.pool.QueryRow(ctx, `SELECT NOT pg_is_in_recovery() AND current_setting('transaction_read_only')='off'
	   AND EXISTS(SELECT FROM access_state WHERE singleton AND pilot_enabled AND pilot_config_digest=$1)
	   AND (SELECT count(*)=1 AND bool_and(id=$2) FROM clusters WHERE is_local)`, digest[:], id).Scan(&ok)
	if err != nil {
		return err
	}
	if !ok {
		return ErrClusterConflict
	}
	return nil
}
