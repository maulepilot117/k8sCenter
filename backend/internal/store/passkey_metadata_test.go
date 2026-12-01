package store

// passkey_metadata_test.go — migration 000036 and the cached C-MDS provider
// names. The table is a single shared row, so every test migrates its own
// throwaway database (migrationScratchDB) instead of the shared test one.

import (
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const providerMetadataTable = "passkey_provider_metadata"

func providerMetadataDB(t *testing.T) (*PasskeyStore, *pgxpool.Pool) {
	t.Helper()
	m, pool := migrationScratchDB(t)
	if err := m.Migrate(36); err != nil {
		t.Fatalf("migrating to 000036: %v", err)
	}
	return NewPasskeyStore(pool), pool
}

// nextAttemptWithin reports whether next_attempt_at lies between lo and hi
// from the database's now().
func nextAttemptWithin(t *testing.T, pool *pgxpool.Pool, lo, hi time.Duration) bool {
	t.Helper()
	var ok bool
	if err := pool.QueryRow(t.Context(), `SELECT next_attempt_at - now()
		BETWEEN make_interval(secs => $1) AND make_interval(secs => $2)
		FROM passkey_provider_metadata WHERE id = 1`, lo.Seconds(), hi.Seconds()).Scan(&ok); err != nil {
		t.Fatal(err)
	}
	return ok
}

func lastError(t *testing.T, pool *pgxpool.Pool) *string {
	t.Helper()
	var msg *string
	if err := pool.QueryRow(t.Context(), `SELECT last_error FROM passkey_provider_metadata WHERE id = 1`).Scan(&msg); err != nil {
		t.Fatal(err)
	}
	return msg
}

func TestMigration000036_RoundTrip(t *testing.T) {
	m, pool := migrationScratchDB(t)
	ctx := t.Context()
	if err := m.Migrate(36); err != nil {
		t.Fatalf("migrating to 000036: %v", err)
	}
	s := NewPasskeyStore(pool)
	serial, names, err := s.LoadProviderMetadata(ctx)
	if err != nil || serial != 0 || len(names) != 0 {
		t.Fatalf("seeded row = %d, %v, %v; want serial 0 and no names", serial, names, err)
	}
	var due bool
	if err := pool.QueryRow(ctx, `SELECT next_attempt_at <= now() FROM passkey_provider_metadata WHERE id = 1`).Scan(&due); err != nil || !due {
		t.Errorf("fresh row due = %v, %v; want due, or the first refresh would wait", due, err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO passkey_provider_metadata (id) VALUES (2)`); !isPgError(err, "23514") {
		t.Errorf("a second row = %v; want a check_violation", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE passkey_provider_metadata SET names = '[]'`); !isPgError(err, "23514") {
		t.Errorf("names as an array = %v; want a check_violation", err)
	}

	// Re-running the up file keeps the cached copy rather than reseeding it.
	if _, err := s.SaveProviderMetadata(ctx, 7, map[string]string{"a": "A"}, time.Hour); err != nil {
		t.Fatal(err)
	}
	up, err := os.ReadFile("migrations/000036_create_passkey_provider_metadata.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(up)); err != nil {
		t.Fatalf("re-running the up file: %v", err)
	}
	if serial, names, err := s.LoadProviderMetadata(ctx); err != nil || serial != 7 || names["a"] != "A" {
		t.Errorf("after re-running up = %d, %v, %v; want the cached copy kept", serial, names, err)
	}

	if err := m.Migrate(35); err != nil {
		t.Fatalf("rolling back to 000035: %v", err)
	}
	if tableExists(t, pool, providerMetadataTable) {
		t.Error("passkey_provider_metadata survived the down migration")
	}
	if err := m.Migrate(36); err != nil {
		t.Fatalf("re-applying 000036: %v", err)
	}
	if serial, _, err := s.LoadProviderMetadata(ctx); err != nil || serial != 0 {
		t.Errorf("after down and up = %d, %v; want a fresh row", serial, err)
	}
}

// Only one of several replicas claiming at once may fetch.
func TestProviderMetadata_ClaimIsExclusive(t *testing.T) {
	s, pool := providerMetadataDB(t)
	ctx := t.Context()

	const replicas = 8
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		winners int
	)
	start := make(chan struct{})
	for range replicas {
		wg.Go(func() {
			<-start
			_, claimed, err := s.ClaimProviderMetadataRefresh(ctx, time.Hour)
			if err != nil {
				t.Error(err)
				return
			}
			if claimed {
				mu.Lock()
				winners++
				mu.Unlock()
			}
		})
	}
	close(start)
	wg.Wait()
	if winners != 1 {
		t.Fatalf("%d of %d concurrent claims won; want exactly 1", winners, replicas)
	}
	if !nextAttemptWithin(t, pool, 59*time.Minute, 61*time.Minute) {
		t.Error("the claim did not hold the lease for an hour")
	}
	if _, claimed, err := s.ClaimProviderMetadataRefresh(ctx, time.Hour); err != nil || claimed {
		t.Errorf("claim while leased = %v, %v; want not claimed", claimed, err)
	}

	// The claim hands back the cached serial for localCopySerial.
	if _, err := s.SaveProviderMetadata(ctx, 42, nil, time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE passkey_provider_metadata SET next_attempt_at = '-infinity'`); err != nil {
		t.Fatal(err)
	}
	if serial, claimed, err := s.ClaimProviderMetadataRefresh(ctx, time.Hour); err != nil || !claimed || serial != 42 {
		t.Errorf("claim after expiry = %d, %v, %v; want serial 42, claimed", serial, claimed, err)
	}
}

// A copy replaces the names only when its serial is newer, and every save
// schedules the next refresh and clears the last failure.
func TestProviderMetadata_SaveOnlyAdvances(t *testing.T) {
	s, pool := providerMetadataDB(t)
	ctx := t.Context()
	first := map[string]string{"cb69481e-8ff7-4039-93ec-0a2729a154a8": "YubiKey 5 Series"}

	if saved, err := s.SaveProviderMetadata(ctx, 10, first, 24*time.Hour); err != nil || !saved {
		t.Fatalf("first save = %v, %v; want saved", saved, err)
	}
	if !nextAttemptWithin(t, pool, 23*time.Hour+59*time.Minute, 24*time.Hour+time.Minute) {
		t.Error("a save did not schedule the next refresh a day ahead")
	}
	if serial, _ := s.ProviderMetadataSerial(ctx); serial != 10 {
		t.Errorf("serial = %d; want 10", serial)
	}

	for _, older := range []int64{10, 9, 0} {
		if err := s.RecordProviderMetadataAttempt(ctx, time.Hour, "boom"); err != nil {
			t.Fatal(err)
		}
		saved, err := s.SaveProviderMetadata(ctx, older, map[string]string{"x": "replayed"}, 24*time.Hour)
		if err != nil || saved {
			t.Errorf("save of serial %d over 10 = %v, %v; want not saved", older, saved, err)
		}
		serial, names, err := s.LoadProviderMetadata(ctx)
		if err != nil || serial != 10 || len(names) != 1 || names["cb69481e-8ff7-4039-93ec-0a2729a154a8"] != "YubiKey 5 Series" {
			t.Errorf("after serial %d = %d, %v, %v; want serial 10 with the first names", older, serial, names, err)
		}
		if msg := lastError(t, pool); msg != nil {
			t.Errorf("last_error after a successful fetch = %q; want cleared", *msg)
		}
	}

	if saved, err := s.SaveProviderMetadata(ctx, 11, map[string]string{"y": "Newer"}, 24*time.Hour); err != nil || !saved {
		t.Fatalf("newer save = %v, %v; want saved", saved, err)
	}
	if serial, names, _ := s.LoadProviderMetadata(ctx); serial != 11 || len(names) != 1 || names["y"] != "Newer" {
		t.Errorf("after serial 11 = %d, %v; want only the newer names", serial, names)
	}
}

func TestProviderMetadata_RecordAttempt(t *testing.T) {
	s, pool := providerMetadataDB(t)
	ctx := t.Context()

	// A long multi-byte message is cut on a rune boundary to fit the column.
	long := strings.Repeat("é", maxProviderMetadataError)
	if err := s.RecordProviderMetadataAttempt(ctx, time.Hour, long); err != nil {
		t.Fatalf("recording a long failure: %v", err)
	}
	msg := lastError(t, pool)
	if msg == nil || len(*msg) > maxProviderMetadataError || !strings.HasPrefix(long, *msg) || len(*msg)%2 != 0 {
		t.Errorf("stored failure = %v; want a whole-rune prefix of at most %d bytes", msg, maxProviderMetadataError)
	}
	if !nextAttemptWithin(t, pool, 59*time.Minute, 61*time.Minute) {
		t.Error("a failure did not schedule the retry an hour ahead")
	}
	if _, claimed, _ := s.ClaimProviderMetadataRefresh(ctx, time.Hour); claimed {
		t.Error("claimed during the retry wait")
	}

	// "Not modified" clears the failure and waits a day.
	if err := s.RecordProviderMetadataAttempt(ctx, 24*time.Hour, ""); err != nil {
		t.Fatal(err)
	}
	if msg := lastError(t, pool); msg != nil {
		t.Errorf("last_error after not modified = %q; want NULL", *msg)
	}
	if !nextAttemptWithin(t, pool, 23*time.Hour+59*time.Minute, 24*time.Hour+time.Minute) {
		t.Error("not modified did not wait a day")
	}
}

func TestTruncateUTF8(t *testing.T) {
	for _, tc := range []struct {
		in   string
		n    int
		want string
	}{
		{"abc", 5, "abc"},
		{"abc", 2, "ab"},
		{"aé", 2, "a"},
		{"aé", 3, "aé"},
		{"€", 2, ""},
	} {
		if got := truncateUTF8(tc.in, tc.n); got != tc.want {
			t.Errorf("truncateUTF8(%q, %d) = %q; want %q", tc.in, tc.n, got, tc.want)
		}
	}
}
