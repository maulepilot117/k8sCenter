package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kubecenter/kubecenter/internal/auth"
)

type accessOIDCFlows struct {
	pool *pgxpool.Pool
	key  string
}

var errOIDCState = errors.New("OIDC flow unavailable")

func NewAccessOIDCStateStore(pool *pgxpool.Pool, key string) *auth.OIDCStateStore {
	backend := &accessOIDCFlows{pool: pool}
	if key != "" {
		// Separate this payload type from encrypted settings and cluster credentials.
		backend.key = "access-oidc-v1\x00" + key
	}
	return auth.NewSharedOIDCStateStore(backend)
}

func (s *accessOIDCFlows) Put(ctx context.Context, state auth.OIDCFlowState) error {
	if s.pool == nil || state.State == "" || state.CreatedAt.IsZero() {
		return errOIDCState
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	sealed, err := Encrypt(raw, s.key)
	if err != nil {
		return err
	}
	fingerprint := sha256.Sum256([]byte(state.State))
	// Use the shorter of the flow lifetime and the database-clock bound.
	// Duplicate states must never replace an outstanding login or step-up.
	tag, err := s.pool.Exec(ctx, `INSERT INTO access_oidc_flows(fingerprint,encrypted_flow,expires_at)
 SELECT $1,$2,LEAST($3::timestamptz,clock_timestamp()+$4*interval '1 second')
 WHERE $3::timestamptz>clock_timestamp()`, fingerprint[:], sealed, state.CreatedAt.Add(auth.OIDCStateTTL), auth.OIDCStateTTL.Seconds())
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errOIDCState
	}
	return nil
}

func (s *accessOIDCFlows) Peek(ctx context.Context, key string) (*auth.OIDCFlowState, error) {
	return s.read(ctx, key, `SELECT encrypted_flow FROM access_oidc_flows WHERE fingerprint=$1 AND expires_at>clock_timestamp()`)
}

func (s *accessOIDCFlows) Take(ctx context.Context, key string) (*auth.OIDCFlowState, error) {
	// A competing process can receive no row after this statement commits.
	// Check expiry after any lock wait. Even unreadable entries remain spent.
	return s.read(ctx, key, `WITH spent AS (
   DELETE FROM access_oidc_flows WHERE fingerprint=$1 RETURNING encrypted_flow,expires_at
 ) SELECT encrypted_flow FROM spent WHERE expires_at>clock_timestamp()`)
}

func (s *accessOIDCFlows) read(ctx context.Context, key, query string) (*auth.OIDCFlowState, error) {
	if s.pool == nil || key == "" {
		return nil, errOIDCState
	}
	fingerprint := sha256.Sum256([]byte(key))
	var sealed []byte
	if err := s.pool.QueryRow(ctx, query, fingerprint[:]).Scan(&sealed); err != nil {
		return nil, err
	}
	raw, err := Decrypt(sealed, s.key)
	if err != nil {
		return nil, errOIDCState
	}
	var state auth.OIDCFlowState
	if json.Unmarshal(raw, &state) != nil || state.State != key {
		return nil, errOIDCState
	}
	return &state, nil
}

func (s *accessOIDCFlows) Prune(ctx context.Context) error {
	if s.pool == nil {
		return errOIDCState
	}
	_, err := s.pool.Exec(ctx, `DELETE FROM access_oidc_flows WHERE expires_at<=now()`)
	return err
}
