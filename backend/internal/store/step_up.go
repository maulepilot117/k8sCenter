package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kubecenter/kubecenter/internal/auth"
)

// step_up.go — PostgreSQL step-up grants (passkey plan U2, KTD5; table
// step_up_grants from migration 000033). Implements auth.StepUpStore; see
// that interface for the contract. Expiry is computed and compared with the
// database clock (now()), never the process clock (KTD22).

// StepUpStore is the PostgreSQL auth.StepUpStore.
type StepUpStore struct {
	pool *pgxpool.Pool
}

var _ auth.StepUpStore = (*StepUpStore)(nil)

// NewStepUpStore returns a grant store over pool.
func NewStepUpStore(pool *pgxpool.Pool) *StepUpStore {
	return &StepUpStore{pool: pool}
}

// Grant opens (or re-opens) the session's window. The upsert only replaces a
// row owned by the same subject; a row owned by another subject leaves the
// statement with no row to return, which is reported as ErrStepUpInvalid.
func (s *StepUpStore) Grant(ctx context.Context, sessionID, subject, method string, window time.Duration) (auth.StepUpGrant, error) {
	if err := auth.ValidateStepUpGrant(sessionID, subject, method, window); err != nil {
		return auth.StepUpGrant{}, err
	}
	const q = `
INSERT INTO step_up_grants (session_id, subject, method, granted_at, expires_at)
VALUES ($1, $2, $3, now(), now() + make_interval(secs => $4))
ON CONFLICT (session_id) DO UPDATE
   SET method = EXCLUDED.method,
       granted_at = EXCLUDED.granted_at,
       expires_at = EXCLUDED.expires_at
 WHERE step_up_grants.subject = EXCLUDED.subject
RETURNING session_id, subject, method, granted_at, expires_at`
	g, err := scanStepUpGrant(s.pool.QueryRow(ctx, q, sessionID, subject, method, window.Seconds()))
	if errors.Is(err, pgx.ErrNoRows) {
		return auth.StepUpGrant{}, fmt.Errorf("%w: session belongs to another subject", auth.ErrStepUpInvalid)
	}
	if err != nil {
		return auth.StepUpGrant{}, fmt.Errorf("granting step-up: %w", err)
	}
	return g, nil
}

// Active returns the session's unexpired grant when it belongs to subject.
func (s *StepUpStore) Active(ctx context.Context, sessionID, subject string) (auth.StepUpGrant, bool, error) {
	if sessionID == "" {
		return auth.StepUpGrant{}, false, nil
	}
	const q = `
SELECT session_id, subject, method, granted_at, expires_at
  FROM step_up_grants
 WHERE session_id = $1 AND subject = $2 AND expires_at > now()`
	g, err := scanStepUpGrant(s.pool.QueryRow(ctx, q, sessionID, subject))
	if errors.Is(err, pgx.ErrNoRows) {
		return auth.StepUpGrant{}, false, nil
	}
	if err != nil {
		return auth.StepUpGrant{}, false, fmt.Errorf("reading step-up grant: %w", err)
	}
	return g, true, nil
}

// Revoke deletes the session's grant, if any.
func (s *StepUpStore) Revoke(ctx context.Context, sessionID string) error {
	if _, err := s.pool.Exec(ctx, `DELETE FROM step_up_grants WHERE session_id = $1`, sessionID); err != nil {
		return fmt.Errorf("revoking step-up grant: %w", err)
	}
	return nil
}

// RevokeSubject deletes every grant the subject holds.
func (s *StepUpStore) RevokeSubject(ctx context.Context, subject string) error {
	if _, err := s.pool.Exec(ctx, `DELETE FROM step_up_grants WHERE subject = $1`, subject); err != nil {
		return fmt.Errorf("revoking step-up grants: %w", err)
	}
	return nil
}

// PurgeExpired deletes grants whose window has closed.
func (s *StepUpStore) PurgeExpired(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM step_up_grants WHERE expires_at <= now()`)
	if err != nil {
		return 0, fmt.Errorf("purging step-up grants: %w", err)
	}
	return tag.RowsAffected(), nil
}

func scanStepUpGrant(row pgx.Row) (auth.StepUpGrant, error) {
	var g auth.StepUpGrant
	err := row.Scan(&g.SessionID, &g.Subject, &g.Method, &g.GrantedAt, &g.ExpiresAt)
	return g, err
}
