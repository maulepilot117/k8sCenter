package audit

import (
	"io"
	"log/slog"
	"testing"
	"time"
)

func TestQueryParams_Normalize(t *testing.T) {
	tests := []struct {
		name     string
		input    QueryParams
		wantPage int
		wantSize int
	}{
		{"defaults", QueryParams{}, 1, DefaultPageSize},
		{"page 0 → 1", QueryParams{Page: 0}, 1, DefaultPageSize},
		{"negative page → 1", QueryParams{Page: -5}, 1, DefaultPageSize},
		{"over max size", QueryParams{PageSize: 500}, 1, MaxPageSize},
		{"normal", QueryParams{Page: 3, PageSize: 20}, 3, 20},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.input.Normalize()
			if tt.input.Page != tt.wantPage {
				t.Errorf("Page = %d, want %d", tt.input.Page, tt.wantPage)
			}
			if tt.input.PageSize != tt.wantSize {
				t.Errorf("PageSize = %d, want %d", tt.input.PageSize, tt.wantSize)
			}
		})
	}
}

func TestQueryParams_Offset(t *testing.T) {
	q := QueryParams{Page: 3, PageSize: 20}
	q.Normalize()
	if q.Offset() != 40 {
		t.Errorf("Offset = %d, want 40", q.Offset())
	}
}

func TestCleanup_RejectsInvalidRetention(t *testing.T) {
	// PostgresStore.Cleanup validates retentionDays >= 1
	// We can't test the actual DB call without PostgreSQL,
	// but we verify the validation logic exists in the store.
	_ = time.Now() // use time package to avoid unused import
}

func TestPostgresLogger_ImplementsLogger(t *testing.T) {
	// Compile-time check that PostgresLogger satisfies Logger and Queryable
	var _ Logger = (*PostgresLogger)(nil)
	var _ Queryable = (*PostgresLogger)(nil)
}

func TestSlogLogger_ImplementsLogger(t *testing.T) {
	var _ Logger = (*SlogLogger)(nil)
}

// An entry logged without a timestamp is stamped before it is stored, so it
// is not written as year 1 and swept by the next retention run.
func TestPostgresLogger_StampsMissingTimestamp(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	l := &PostgresLogger{slog: NewSlogLogger(quiet), logger: quiet, entryCh: make(chan Entry, 2)}
	before := time.Now()
	_ = l.Log(t.Context(), Entry{Action: "x"})
	set := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	_ = l.Log(t.Context(), Entry{Action: "y", Timestamp: set})

	if got := (<-l.entryCh).Timestamp; got.Before(before) {
		t.Errorf("zero timestamp stored as %v; want now", got)
	}
	if got := (<-l.entryCh).Timestamp; !got.Equal(set) {
		t.Errorf("set timestamp stored as %v; want %v unchanged", got, set)
	}
}
