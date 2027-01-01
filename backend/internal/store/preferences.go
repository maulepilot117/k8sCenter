package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PreferenceKind is the user_preferences.kind enum.
type PreferenceKind string

const (
	PreferenceKindSavedView PreferenceKind = "saved_view"
	PreferenceKindPin       PreferenceKind = "pin"
	// PreferenceKindDashboardLayout stores one layout per (owner, cluster,
	// scope). dedup_key carries the scope, so the existing unique index on
	// (owner_id, kind, cluster_id, dedup_key) is what enforces the "one".
	PreferenceKindDashboardLayout PreferenceKind = "dashboard_layout"
)

// Sentinel errors. Handlers map these onto HTTP status + reason codes;
// they must never be returned to a caller verbatim.
var (
	ErrPreferenceNotFound  = errors.New("preference not found")
	ErrPreferenceConflict  = errors.New("preference revision conflict")
	ErrPreferenceDuplicate = errors.New("preference already exists")
	ErrPreferenceLimit     = errors.New("preference limit reached")
)

// pgUniqueViolation is PostgreSQL's SQLSTATE for a unique-constraint breach.
const pgUniqueViolation = "23505"

// pgCheckViolation is PostgreSQL's SQLSTATE for a CHECK-constraint breach.
// The kind allowlist is a CHECK, so this is how a rejected kind arrives.
const pgCheckViolation = "23514"

// PreferenceRecord is one row of user_preferences.
//
// Three fields are server-derived and must never be taken from a request
// body: OwnerID (the authenticated identity), DedupKey (derived from the
// record's own contents), and ClusterID (the value the cluster-context
// middleware resolved from the X-Cluster-ID header). The first two carry
// `json:"-"` and cannot be set by a client at all. ClusterID cannot: it is
// part of the response shape a client reads back. So the handler layer MUST
// decode request bodies into its own request type that has no clusterId
// field, rather than decoding directly into this struct — decoding into this
// struct would let a caller file a record against any cluster label it liked.
type PreferenceRecord struct {
	ID            uuid.UUID       `json:"id"`
	OwnerID       string          `json:"-"`
	Kind          PreferenceKind  `json:"kind"`
	Name          string          `json:"name"`
	ClusterID     string          `json:"clusterId"`
	DedupKey      string          `json:"-"`
	SchemaVersion int             `json:"schemaVersion"`
	Revision      int64           `json:"revision"`
	Config        json.RawMessage `json:"config"`
	CreatedAt     time.Time       `json:"createdAt"`
	UpdatedAt     time.Time       `json:"updatedAt"`
}

// PreferenceStore handles owner-scoped CRUD for user_preferences.
//
// Authorization contract for callers: every method takes ownerID and every
// statement constrains on it. A record id belonging to another owner is
// indistinguishable from a nonexistent one — callers MUST NOT probe for
// existence outside this store.
//
// The store performs no field-level validation of Config: the allowlist that
// decides which keys may be stored lives in the handler layer, which runs
// before any write reaches here. The DDL's CHECK constraints (kind enum,
// length bounds, 8 KiB config ceiling) are the database's own backstop and
// surface as ordinary wrapped errors, not as one of the sentinels above.
type PreferenceStore struct {
	pool *pgxpool.Pool
}

// NewPreferenceStore creates a preference store backed by PostgreSQL.
func NewPreferenceStore(pool *pgxpool.Pool) *PreferenceStore {
	return &PreferenceStore{pool: pool}
}

// preferenceColumns is the column list every read and RETURNING clause
// shares, in the order scanPreference expects.
const preferenceColumns = `id, owner_id, kind, name, cluster_id, dedup_key,
	       schema_version, revision, config, created_at, updated_at`

// rowScanner is satisfied by both pgx.Row and pgx.Rows.
type rowScanner interface {
	Scan(dest ...any) error
}

// scanPreference reads one row in preferenceColumns order. config is scanned
// through []byte because pgx hands JSONB back as raw bytes; the copy becomes
// the record's json.RawMessage.
func scanPreference(row rowScanner) (PreferenceRecord, error) {
	var (
		rec PreferenceRecord
		raw []byte
	)
	err := row.Scan(
		&rec.ID, &rec.OwnerID, &rec.Kind, &rec.Name, &rec.ClusterID, &rec.DedupKey,
		&rec.SchemaVersion, &rec.Revision, &raw, &rec.CreatedAt, &rec.UpdatedAt,
	)
	if err != nil {
		return PreferenceRecord{}, err
	}
	rec.Config = json.RawMessage(raw)
	return rec, nil
}

// configOrEmpty normalises a nil or empty config to an empty JSON object so
// the NOT NULL column always receives valid JSONB.
func configOrEmpty(config json.RawMessage) []byte {
	if len(config) == 0 {
		return []byte(`{}`)
	}
	return config
}

// isUniqueViolation reports whether err is PostgreSQL's unique-constraint
// breach — for this table, always the (owner_id, kind, cluster_id, dedup_key)
// index.
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolation
}

// List returns every record of one kind owned by ownerID, across all
// clusters, most recently updated first. An owner with no records gets an
// empty slice and a nil error.
func (s *PreferenceStore) List(ctx context.Context, ownerID string, kind PreferenceKind) ([]PreferenceRecord, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT `+preferenceColumns+`
		FROM user_preferences
		WHERE owner_id = $1 AND kind = $2
		ORDER BY updated_at DESC, id`,
		ownerID, kind)
	if err != nil {
		return nil, fmt.Errorf("query user_preferences: %w", err)
	}
	defer rows.Close()

	var records []PreferenceRecord
	for rows.Next() {
		rec, err := scanPreference(rows)
		if err != nil {
			return nil, fmt.Errorf("scan user_preferences: %w", err)
		}
		records = append(records, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("query user_preferences: %w", err)
	}
	return records, nil
}

// PreferenceListItem keeps the target, revision and complete config needed to
// apply or rename a view and to detect a replaced pin without a second read.
type PreferenceListItem struct {
	ID        uuid.UUID       `json:"id"`
	Name      string          `json:"name"`
	ClusterID string          `json:"clusterId"`
	Revision  int64           `json:"revision"`
	Config    json.RawMessage `json:"config"`
}

// Use the same owner scope and recency order for both projections. As in
// List, break timestamp ties by ID so changing the query plan cannot reorder
// rows. Keep other clusters available when the user switches.
const compactPreferenceRows = `
		FROM user_preferences
		WHERE owner_id = $1 AND kind = $2
		  AND ($3::text = '' OR config->>'resourceKind' = $3)
		ORDER BY updated_at DESC, id`

// PinTarget is the read-only navigation and replacement-check projection.
// Create and legacy list responses keep the full persisted record.
type PinTarget struct {
	ID        uuid.UUID `json:"id"`
	ClusterID string    `json:"clusterId"`
	Config    struct {
		SchemaVersion json.RawMessage `json:"schemaVersion"`
		ResourceKind  string          `json:"resourceKind"`
		Namespace     string          `json:"namespace"`
		Name          string          `json:"name"`
		UID           string          `json:"uid"`
		DisplayKind   string          `json:"displayKind"`
	} `json:"config"`
}

// ListPinTargets projects only the fields pin-v1 consumes. Keep the original
// JSON schema version alongside the UID so an unknown schema stays unverified.
// Read scalar columns directly instead of rebuilding every JSON object in SQL.
func (s *PreferenceStore) ListPinTargets(ctx context.Context, ownerID, resourceKind string) ([]PinTarget, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, cluster_id, config->'schemaVersion',
		       COALESCE(config->>'resourceKind', ''), COALESCE(config->>'namespace', ''),
		       COALESCE(config->>'name', ''), COALESCE(config->>'uid', ''),
		       COALESCE(config->>'displayKind', '')`+compactPreferenceRows,
		ownerID, PreferenceKindPin, resourceKind)
	if err != nil {
		return nil, fmt.Errorf("query pin targets: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (PinTarget, error) {
		var p PinTarget
		c := &p.Config
		err := row.Scan(&p.ID, &p.ClusterID, &c.SchemaVersion, &c.ResourceKind,
			&c.Namespace, &c.Name, &c.UID, &c.DisplayKind)
		return p, err
	})
}

// ListCompact lists one owner's views or pins across clusters. An optional
// resource kind narrows the chooser to one table, including its disabled rows
// for other clusters. Layouts require separate namespace filtering.
func (s *PreferenceStore) ListCompact(ctx context.Context, ownerID string, kind PreferenceKind, resourceKind string) ([]PreferenceListItem, error) {
	if kind != PreferenceKindSavedView && kind != PreferenceKindPin {
		return nil, errors.New("unsupported compact preference kind")
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, name, cluster_id, revision, config`+compactPreferenceRows,
		ownerID, kind, resourceKind)
	if err != nil {
		return nil, fmt.Errorf("query compact preferences: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (PreferenceListItem, error) {
		var item PreferenceListItem
		err := row.Scan(&item.ID, &item.Name, &item.ClusterID, &item.Revision, &item.Config)
		return item, err
	})
}

// Get returns one record by id. A record owned by somebody else returns
// ErrPreferenceNotFound, exactly as a nonexistent id does.
func (s *PreferenceStore) Get(ctx context.Context, ownerID string, id uuid.UUID) (*PreferenceRecord, error) {
	rec, err := scanPreference(s.pool.QueryRow(ctx, `
		SELECT `+preferenceColumns+`
		FROM user_preferences
		WHERE owner_id = $1 AND id = $2`,
		ownerID, id))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrPreferenceNotFound
		}
		return nil, fmt.Errorf("get user_preference: %w", err)
	}
	return &rec, nil
}

// GetByDedupKey returns the one record an owner holds of a kind under a dedup
// key in a cluster, or ErrPreferenceNotFound.
//
// This is how a record addressed by its own identity rather than by an id is
// read — a dashboard layout's address is its scope, so the client never has to
// learn an id to fetch or replace one. idx_user_preferences_dedup covers
// exactly these four columns and is unique over them, so at most one row can
// match; a second row under one key is not a case this has to resolve because
// the database will not hold one.
//
// Every component is part of the key for the same reason every other statement
// here carries owner_id: a record belonging to another owner, another cluster
// or another kind must be indistinguishable from one that does not exist.
func (s *PreferenceStore) GetByDedupKey(ctx context.Context, ownerID string,
	kind PreferenceKind, clusterID, dedupKey string,
) (*PreferenceRecord, error) {
	rec, err := scanPreference(s.pool.QueryRow(ctx, `
		SELECT `+preferenceColumns+`
		FROM user_preferences
		WHERE owner_id = $1 AND kind = $2 AND cluster_id = $3 AND dedup_key = $4`,
		ownerID, kind, clusterID, dedupKey))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrPreferenceNotFound
		}
		return nil, fmt.Errorf("get user_preference by dedup key: %w", err)
	}
	return &rec, nil
}

// Create inserts a new record for rec.OwnerID and returns the stored row. The
// ceiling counts every record of the kind the owner holds, across all clusters
// — the shape saved views and pins want, because both are listed that way and
// both carry a ceiling generous enough that the cluster is irrelevant to it.
//
// The per-user ceiling is enforced by counting the owner's existing records
// inside the INSERT, under an advisory lock held for the transaction. The lock
// is what makes the ceiling hold: PostgreSQL's default READ COMMITTED
// isolation gives each statement its own snapshot, so without it concurrent
// creates each count a pre-insert state, all pass the "< maxPerKind" test, and
// the owner ends up over the ceiling. UserStore.CreateFirstUser closes the
// same INSERT-guarded-by-a-subquery hole the same way.
//
// The lock is keyed on exactly what the count covers, so it only ever
// serializes one owner's own creates of one kind; a hash collision between two
// unrelated keys costs a brief wait and nothing else. It is released when the
// transaction ends.
//
// A dedup-key collision surfaces as ErrPreferenceDuplicate whether or not the
// owner is also at the ceiling, because it is the fact that blocks the write;
// a filtered row with no collision surfaces as ErrPreferenceLimit.
func (s *PreferenceStore) Create(ctx context.Context, rec PreferenceRecord, maxPerKind int) (*PreferenceRecord, error) {
	return s.create(ctx, rec, maxPerKind, false)
}

// CreateInCluster is Create with the ceiling counted inside rec.ClusterID
// rather than across every cluster.
//
// Dashboard layouts need this and saved views do not. A layout is a singleton
// per (owner, cluster, scope), so its ceiling is the number of scopes — a
// number that is exactly right within one cluster and catastrophically wrong
// across them: counted globally, one saved layout anywhere would refuse the
// user's first layout on every other cluster they manage. Narrowing the count
// is what keeps that derived ceiling correct rather than coincidental.
func (s *PreferenceStore) CreateInCluster(ctx context.Context, rec PreferenceRecord, maxPerKindPerCluster int) (*PreferenceRecord, error) {
	return s.create(ctx, rec, maxPerKindPerCluster, true)
}

// create is the shared body of the two entry points. perCluster narrows both
// the count and the advisory lock to rec.ClusterID; the two must move
// together, or the tightest ceiling in the table is the one left unserialized.
func (s *PreferenceStore) create(ctx context.Context, rec PreferenceRecord, maxPerKind int, perCluster bool) (*PreferenceRecord, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin create user_preference: %w", err)
	}
	defer tx.Rollback(ctx)

	lockKey := rec.OwnerID + ":" + string(rec.Kind)
	if perCluster {
		lockKey += ":" + rec.ClusterID
	}

	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtext($1))`, lockKey); err != nil {
		return nil, fmt.Errorf("lock user_preference quota: %w", err)
	}

	created, err := scanPreference(tx.QueryRow(ctx, `
		INSERT INTO user_preferences (owner_id, kind, name, cluster_id, dedup_key, schema_version, config)
		SELECT $1, $2, $3, $4, $5, $6, $7
		WHERE (SELECT count(*) FROM user_preferences
		        WHERE owner_id = $1 AND kind = $2
		          AND (NOT $9::boolean OR cluster_id = $4)) < $8
		RETURNING `+preferenceColumns,
		rec.OwnerID, rec.Kind, rec.Name, rec.ClusterID, rec.DedupKey,
		rec.SchemaVersion, configOrEmpty(rec.Config), maxPerKind, perCluster))
	if err != nil {
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			// The WHERE clause filtered the row out, which is ambiguous: the
			// owner is at the ceiling, or a row already exists under this
			// dedup key and would have collided with the unique index had it
			// survived the filter. Both can be true at once, and for a kind
			// whose ceiling equals its key space -- a dashboard layout, where
			// the ceiling is the number of scopes -- re-creating an existing
			// key ALWAYS exhausts the count first, so the collision would
			// never be reported at all.
			//
			// Resolved here rather than by the caller, and inside this
			// transaction, because this is where the answer is authoritative:
			// the advisory lock is still held, so no concurrent create can
			// change it between the INSERT and this read. A caller probing
			// afterwards races that window and has to treat its own failure as
			// an answer.
			return nil, classifyFilteredInsert(ctx, tx, rec)
		case isUniqueViolation(err):
			return nil, ErrPreferenceDuplicate
		default:
			return nil, fmt.Errorf("create user_preference: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit create user_preference: %w", err)
	}
	return &created, nil
}

// classifyFilteredInsert decides which sentinel a count-filtered INSERT owes
// the caller: a collision under this dedup key, or a genuine ceiling.
//
// It reads through tx, so it runs under the same advisory lock the INSERT did
// and sees the same committed state. The four columns are exactly those of
// idx_user_preferences_dedup, so "a row exists here" means precisely "the
// INSERT would have violated that index".
//
// A collision outranks the ceiling because it is the blocking fact: the row
// could not be inserted at any ceiling, and "you have reached the maximum"
// would send the owner to delete something that would not help. An owner who
// is at the ceiling AND sent a duplicate key is told about the duplicate, and
// discovers the ceiling on their next distinct key.
func classifyFilteredInsert(ctx context.Context, tx pgx.Tx, rec PreferenceRecord) error {
	var exists int
	err := tx.QueryRow(ctx, `
		SELECT 1 FROM user_preferences
		WHERE owner_id = $1 AND kind = $2 AND cluster_id = $3 AND dedup_key = $4`,
		rec.OwnerID, rec.Kind, rec.ClusterID, rec.DedupKey).Scan(&exists)
	switch {
	case err == nil:
		return ErrPreferenceDuplicate
	case errors.Is(err, pgx.ErrNoRows):
		return ErrPreferenceLimit
	default:
		// The classification itself failed, so neither sentinel is known to be
		// true. Saying either one would be a guess presented as a diagnosis.
		return fmt.Errorf("classify filtered user_preference insert: %w", err)
	}
}

// Update rewrites a record's mutable fields if it still carries
// expectedRevision, bumping revision and updated_at.
//
// Zero rows updated is ambiguous — wrong revision, wrong owner, or no such
// record — so it is disambiguated by an owner-scoped existence probe:
// ErrPreferenceConflict when the caller owns a record at a different
// revision, ErrPreferenceNotFound otherwise. The probe carries owner_id for
// the same reason every other statement does: without it, a guessed id
// belonging to another user would answer 409 instead of 404 and confirm that
// the record exists.
func (s *PreferenceStore) Update(ctx context.Context, ownerID string, id uuid.UUID, expectedRevision int64,
	name, dedupKey string, schemaVersion int, config json.RawMessage,
) (*PreferenceRecord, error) {
	updated, err := scanPreference(s.pool.QueryRow(ctx, `
		UPDATE user_preferences
		SET name = $4, dedup_key = $5, schema_version = $6, config = $7,
		    revision = revision + 1, updated_at = now()
		WHERE id = $1 AND owner_id = $2 AND revision = $3
		RETURNING `+preferenceColumns,
		id, ownerID, expectedRevision, name, dedupKey, schemaVersion, configOrEmpty(config)))
	if err != nil {
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return nil, s.classifyMissingUpdate(ctx, ownerID, id)
		case isUniqueViolation(err):
			return nil, ErrPreferenceDuplicate
		default:
			return nil, fmt.Errorf("update user_preference: %w", err)
		}
	}
	return &updated, nil
}

// classifyMissingUpdate decides whether an update that matched no row was a
// revision conflict or a missing record, without disclosing anything about
// records owned by other users.
func (s *PreferenceStore) classifyMissingUpdate(ctx context.Context, ownerID string, id uuid.UUID) error {
	var exists int
	err := s.pool.QueryRow(ctx,
		`SELECT 1 FROM user_preferences WHERE id = $1 AND owner_id = $2`,
		id, ownerID).Scan(&exists)
	switch {
	case err == nil:
		return ErrPreferenceConflict
	case errors.Is(err, pgx.ErrNoRows):
		return ErrPreferenceNotFound
	default:
		return fmt.Errorf("probe user_preference: %w", err)
	}
}

// Delete removes one record. A record owned by somebody else returns
// ErrPreferenceNotFound and is left untouched.
func (s *PreferenceStore) Delete(ctx context.Context, ownerID string, id uuid.UUID) error {
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM user_preferences WHERE id = $1 AND owner_id = $2`,
		id, ownerID)
	if err != nil {
		return fmt.Errorf("delete user_preference: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrPreferenceNotFound
	}
	return nil
}

// CountByKind returns how many records of one kind the owner holds, across
// all clusters. Handlers use it to report remaining quota; Create does not
// depend on it, because the ceiling is enforced inside the INSERT.
func (s *PreferenceStore) CountByKind(ctx context.Context, ownerID string, kind PreferenceKind) (int, error) {
	var n int
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM user_preferences WHERE owner_id = $1 AND kind = $2`,
		ownerID, kind).Scan(&n); err != nil {
		return 0, fmt.Errorf("count user_preferences: %w", err)
	}
	return n, nil
}
