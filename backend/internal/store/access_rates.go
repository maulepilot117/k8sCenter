package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"math"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// AccessRateStore uses the same primary as the managed session store.
type AccessRateStore struct{ pool *pgxpool.Pool }

func NewAccessRateStore(pool *pgxpool.Pool) *AccessRateStore { return &AccessRateStore{pool: pool} }

// ConsumeAccessRate serializes a single bucket with one PostgreSQL upsert.
// The counter saturates at rate+1, distinguishing the final allowed request
// from a denial without moving the expiry forward on subsequent attempts.
func (s *AccessRateStore) ConsumeAccessRate(ctx context.Context, scope, key string, rate int, window time.Duration) (bool, int, error) {
	if s == nil || s.pool == nil || scope == "" || rate < 1 || rate >= math.MaxInt32 || window < time.Microsecond {
		return false, 0, errors.New("invalid shared rate configuration")
	}
	fingerprint := sha256.Sum256([]byte(scope + "\x00" + key))
	var allowed bool
	var retry int
	err := s.pool.QueryRow(ctx, `
    INSERT INTO access_rates AS r (fingerprint, attempts, expires_at)
    VALUES ($1, 1, statement_timestamp() + $2::bigint * interval '1 microsecond')
    ON CONFLICT (fingerprint) DO UPDATE SET
      attempts = CASE WHEN r.expires_at <= statement_timestamp() THEN 1
                      ELSE LEAST(r.attempts::bigint + 1, $3::bigint + 1) END,
      expires_at = CASE WHEN r.expires_at <= statement_timestamp()
                        THEN excluded.expires_at ELSE r.expires_at END
    RETURNING attempts <= $3::bigint,
              GREATEST(1, CEIL(EXTRACT(epoch FROM expires_at - clock_timestamp())))::bigint`,
		fingerprint[:], window.Microseconds(), rate).Scan(&allowed, &retry)
	if err != nil {
		return false, 0, err
	}
	if allowed {
		return true, 0, nil
	}
	return false, retry, nil
}

// CleanAccessRates can run on every replica. Each sweep takes only unlocked,
// expired buckets and correctness never depends on cleanup timing.
func (s *AccessRateStore) CleanAccessRates(ctx context.Context) error {
	_, err := s.pool.Exec(ctx, `
    WITH expired AS (
      SELECT fingerprint FROM access_rates WHERE expires_at <= statement_timestamp()
      ORDER BY expires_at LIMIT 1000 FOR UPDATE SKIP LOCKED
    )
    DELETE FROM access_rates USING expired WHERE access_rates.fingerprint = expired.fingerprint`)
	return err
}
