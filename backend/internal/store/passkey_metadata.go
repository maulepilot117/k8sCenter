package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// passkey_metadata.go — the cached FIDO C-MDS provider names (passkey plan
// U9b, KTD15, migration 000036). The table holds one row; the whole name map
// is replaced at once, and next_attempt_at doubles as the refresh lease that
// keeps replicas from fetching together.

// maxProviderMetadataError caps the stored last_error, matching the column's
// CHECK.
const maxProviderMetadataError = 1024

// errProviderMetadataRowMissing means the seeded row is gone, which only
// happens if someone deleted it by hand.
var errProviderMetadataRowMissing = errors.New("passkey_provider_metadata row is missing; re-run migration 000036")

// ClaimProviderMetadataRefresh takes the refresh lease when it is free: it
// moves next_attempt_at retryAfter into the future and returns the cached
// serial, for the fetch's localCopySerial. claimed is false while another
// replica holds the lease or the cache is fresh. Concurrent claims serialize
// on the row, so only one wins.
func (s *PasskeyStore) ClaimProviderMetadataRefresh(ctx context.Context, retryAfter time.Duration) (serial int64, claimed bool, err error) {
	err = s.pool.QueryRow(ctx, `
UPDATE passkey_provider_metadata
   SET next_attempt_at = now() + make_interval(secs => $1)
 WHERE id = 1 AND next_attempt_at <= now()
RETURNING serial`, retryAfter.Seconds()).Scan(&serial)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("claiming the provider metadata refresh: %w", err)
	}
	return serial, true, nil
}

// SaveProviderMetadata stores a fetched copy and schedules the next refresh
// refreshAfter from now. The names are replaced only when serial is above the
// cached one, so a stale or replayed copy never rolls the cache back; saved
// reports whether they were. Either way the attempt counts as a success and
// clears last_error.
func (s *PasskeyStore) SaveProviderMetadata(ctx context.Context, serial int64, names map[string]string, refreshAfter time.Duration) (saved bool, err error) {
	if names == nil {
		names = map[string]string{}
	}
	encoded, err := json.Marshal(names)
	if err != nil {
		return false, fmt.Errorf("encoding provider names: %w", err)
	}
	err = s.pool.QueryRow(ctx, `
WITH prev AS (
    SELECT serial FROM passkey_provider_metadata WHERE id = 1 FOR UPDATE
)
UPDATE passkey_provider_metadata m
   SET names           = CASE WHEN prev.serial < $1 THEN $2::jsonb ELSE m.names END,
       fetched_at      = CASE WHEN prev.serial < $1 THEN now() ELSE m.fetched_at END,
       serial          = GREATEST(prev.serial, $1),
       next_attempt_at = now() + make_interval(secs => $3),
       last_error      = NULL
  FROM prev
 WHERE m.id = 1
RETURNING prev.serial < $1`, serial, encoded, refreshAfter.Seconds()).Scan(&saved)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, errProviderMetadataRowMissing
	}
	if err != nil {
		return false, fmt.Errorf("saving provider metadata: %w", err)
	}
	return saved, nil
}

// RecordProviderMetadataAttempt schedules the next refresh retryAfter from
// now without touching the names: after "not modified" with an empty
// failure, or after a failed fetch with its message, which is truncated to
// fit the column.
func (s *PasskeyStore) RecordProviderMetadataAttempt(ctx context.Context, retryAfter time.Duration, failure string) error {
	if len(failure) > maxProviderMetadataError {
		failure = truncateUTF8(failure, maxProviderMetadataError)
	}
	tag, err := s.pool.Exec(ctx, `
UPDATE passkey_provider_metadata
   SET next_attempt_at = now() + make_interval(secs => $1),
       last_error      = NULLIF($2, '')
 WHERE id = 1`, retryAfter.Seconds(), failure)
	if err != nil {
		return fmt.Errorf("recording the provider metadata attempt: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return errProviderMetadataRowMissing
	}
	return nil
}

// ProviderMetadataSerial returns the cached serial, so a replica can tell
// cheaply whether another one stored a newer copy.
func (s *PasskeyStore) ProviderMetadataSerial(ctx context.Context) (int64, error) {
	var serial int64
	err := s.pool.QueryRow(ctx, `SELECT serial FROM passkey_provider_metadata WHERE id = 1`).Scan(&serial)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, errProviderMetadataRowMissing
	}
	if err != nil {
		return 0, fmt.Errorf("reading the provider metadata serial: %w", err)
	}
	return serial, nil
}

// LoadProviderMetadata returns the cached serial and names. Before the first
// successful fetch that is serial 0 and an empty map.
func (s *PasskeyStore) LoadProviderMetadata(ctx context.Context) (int64, map[string]string, error) {
	var (
		serial int64
		raw    []byte
	)
	err := s.pool.QueryRow(ctx, `SELECT serial, names FROM passkey_provider_metadata WHERE id = 1`).Scan(&serial, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil, errProviderMetadataRowMissing
	}
	if err != nil {
		return 0, nil, fmt.Errorf("loading provider metadata: %w", err)
	}
	names := map[string]string{}
	if err := json.Unmarshal(raw, &names); err != nil {
		return 0, nil, fmt.Errorf("decoding provider names: %w", err)
	}
	return serial, names, nil
}

// truncateUTF8 cuts s to at most n bytes without splitting a rune.
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && n < len(s) && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n]
}
