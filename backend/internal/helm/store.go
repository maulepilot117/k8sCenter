package helm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kubecenter/kubecenter/internal/k8s"
)

// SourceKind is where a release's upstream versions are read from.
type SourceKind string

const (
	SourceArtifactHub SourceKind = "artifacthub"
	SourceRepo        SourceKind = "repo"
)

// LinkMethod says how a link was made.
type LinkMethod string

const (
	LinkMatched LinkMethod = "matched"
	LinkManual  LinkMethod = "manual"
)

// ReleaseKey identifies one release. ClusterID "" or "local" is the local cluster.
type ReleaseKey struct{ ClusterID, Namespace, Release string }

// Snapshot is the last-seen state of a release.
type Snapshot struct {
	ClusterID, Namespace, Release, Chart, ChartVersion, AppVersion, Icon string
	Match                                                                MatchMeta
	LastSeen                                                             time.Time
}

// Link ties a release to its upstream source.
type Link struct {
	Kind     SourceKind `json:"kind"`
	Ref      string     `json:"ref"` // "repoName/packageName" or the repo URL
	Chart    string     `json:"chart"`
	Method   LinkMethod `json:"method"`
	LinkedBy string     `json:"linkedBy"`
	LinkedAt time.Time  `json:"linkedAt"`
}

// Candidate is one possible source when a match is ambiguous.
type Candidate struct {
	Ref         string `json:"ref"`
	DisplayName string `json:"displayName"`
	Publisher   string `json:"publisher"`
	Verified    bool   `json:"verified"`
}

// Check statuses set by a link change rather than a check.
const (
	StatusPending  = "pending"  // linked, not checked since
	StatusUnlinked = "unlinked" // the user removed the link; do not auto-match
)

// ErrNoSnapshot is returned by ReplaceLink for a release with no snapshot.
var ErrNoSnapshot = errors.New("helm release has no snapshot")

// CheckState is the outcome of the last version check.
type CheckState struct {
	Status       string // "linked", "ambiguous", "none", "unreachable", "error"
	Latest       string
	CheckedAt    time.Time
	Detail       string
	LastNotified string
	Candidates   []Candidate
}

// Tracking is a release's link and check state; either may be nil.
type Tracking struct {
	Link     *Link
	State    *CheckState
	LastSeen time.Time
}

// Store persists snapshots, links and checks in PostgreSQL.
type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// normCluster stores the local cluster as ” like the notification feed.
func normCluster(id string) string {
	if k8s.IsLocalClusterID(id) {
		return ""
	}
	return id
}

// UpsertSnapshots records rels as seen now on clusterID.
func (s *Store) UpsertSnapshots(ctx context.Context, clusterID string, rels []ReleaseSummary) error {
	if len(rels) == 0 {
		return nil
	}
	cid := normCluster(clusterID)
	batch := &pgx.Batch{}
	for _, r := range rels {
		match, err := json.Marshal(r.Match)
		if err != nil {
			return fmt.Errorf("encode match metadata: %w", err)
		}
		batch.Queue(`
			INSERT INTO helm_release_snapshots (cluster_id, namespace, release, chart, chart_version, app_version, icon, match, last_seen_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,now())
			ON CONFLICT (cluster_id, namespace, release) DO UPDATE SET
				chart = EXCLUDED.chart, chart_version = EXCLUDED.chart_version, app_version = EXCLUDED.app_version,
				icon = EXCLUDED.icon, match = EXCLUDED.match, last_seen_at = now()`,
			cid, r.Namespace, r.Name, r.Chart, r.ChartVersion, r.AppVersion, r.Icon, match)
	}
	br := s.pool.SendBatch(ctx, batch)
	defer br.Close()
	for range rels {
		if _, err := br.Exec(); err != nil {
			return fmt.Errorf("upsert helm snapshot: %w", err)
		}
	}
	return nil
}

// PruneSnapshots deletes the snapshots of clusterID (limited to namespace
// unless it is "") that are not in keep. Their links and checks go with them.
func (s *Store) PruneSnapshots(ctx context.Context, clusterID, namespace string, keep []ReleaseSummary) error {
	nss, names := make([]string, len(keep)), make([]string, len(keep))
	for i, r := range keep {
		nss[i], names[i] = r.Namespace, r.Name
	}
	_, err := s.pool.Exec(ctx, `
		DELETE FROM helm_release_snapshots h
		WHERE h.cluster_id = $1 AND ($2 = '' OR h.namespace = $2)
		  AND NOT EXISTS (SELECT 1 FROM unnest($3::text[], $4::text[]) AS k(ns, name)
		                  WHERE k.ns = h.namespace AND k.name = h.release)`,
		normCluster(clusterID), namespace, nss, names)
	if err != nil {
		return fmt.Errorf("prune helm snapshots: %w", err)
	}
	return nil
}

// Snapshots returns every snapshot on every cluster.
func (s *Store) Snapshots(ctx context.Context) ([]Snapshot, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT cluster_id, namespace, release, chart, chart_version, app_version, icon, match, last_seen_at
		FROM helm_release_snapshots ORDER BY cluster_id, namespace, release`)
	if err != nil {
		return nil, fmt.Errorf("list helm snapshots: %w", err)
	}
	defer rows.Close()
	var out []Snapshot
	for rows.Next() {
		var sn Snapshot
		var match []byte
		if err := rows.Scan(&sn.ClusterID, &sn.Namespace, &sn.Release, &sn.Chart, &sn.ChartVersion, &sn.AppVersion, &sn.Icon, &match, &sn.LastSeen); err != nil {
			return nil, fmt.Errorf("scan helm snapshot: %w", err)
		}
		if err := json.Unmarshal(match, &sn.Match); err != nil {
			return nil, fmt.Errorf("decode match metadata: %w", err)
		}
		out = append(out, sn)
	}
	return out, rows.Err()
}

// Tracking returns the link and check of each of keys that has a snapshot on
// clusterID, keyed by the key as the caller gave it.
func (s *Store) Tracking(ctx context.Context, clusterID string, keys []ReleaseKey) (map[ReleaseKey]Tracking, error) {
	out := map[ReleaseKey]Tracking{}
	if len(keys) == 0 {
		return out, nil
	}
	nss, names := make([]string, len(keys)), make([]string, len(keys))
	byNorm := make(map[ReleaseKey]ReleaseKey, len(keys))
	for i, k := range keys {
		nss[i], names[i] = k.Namespace, k.Release
		byNorm[ReleaseKey{normCluster(clusterID), k.Namespace, k.Release}] = k
	}
	rows, err := s.pool.Query(ctx, `
		SELECT h.namespace, h.release, h.last_seen_at,
		       l.kind, l.ref, l.chart, l.method, l.linked_by, l.linked_at,
		       c.status, c.latest, c.checked_at, c.detail, c.last_notified, c.candidates
		FROM helm_release_snapshots h
		LEFT JOIN helm_source_links l USING (cluster_id, namespace, release)
		LEFT JOIN helm_version_checks c USING (cluster_id, namespace, release)
		WHERE h.cluster_id = $1
		  AND EXISTS (SELECT 1 FROM unnest($2::text[], $3::text[]) AS k(ns, name)
		              WHERE k.ns = h.namespace AND k.name = h.release)`,
		normCluster(clusterID), nss, names)
	if err != nil {
		return nil, fmt.Errorf("read helm tracking: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var ns, name string
		var t Tracking
		var lKind, lRef, lChart, lMethod, lBy *string
		var lAt, cAt *time.Time
		var cStatus, cLatest, cDetail, cNotified *string
		var cands []byte
		if err := rows.Scan(&ns, &name, &t.LastSeen, &lKind, &lRef, &lChart, &lMethod, &lBy, &lAt,
			&cStatus, &cLatest, &cAt, &cDetail, &cNotified, &cands); err != nil {
			return nil, fmt.Errorf("scan helm tracking: %w", err)
		}
		if lKind != nil {
			t.Link = &Link{Kind: SourceKind(*lKind), Ref: *lRef, Chart: *lChart, Method: LinkMethod(*lMethod), LinkedBy: *lBy, LinkedAt: *lAt}
		}
		if cStatus != nil {
			t.State = &CheckState{Status: *cStatus, Latest: *cLatest, CheckedAt: *cAt, Detail: *cDetail, LastNotified: *cNotified}
			if err := json.Unmarshal(cands, &t.State.Candidates); err != nil {
				return nil, fmt.Errorf("decode helm candidates: %w", err)
			}
		}
		out[byNorm[ReleaseKey{normCluster(clusterID), ns, name}]] = t
	}
	return out, rows.Err()
}

// SetLink saves link for k, or with nil deletes the link and the check state
// so the next check matches afresh. A release with no snapshot is a no-op.
func (s *Store) SetLink(ctx context.Context, k ReleaseKey, link *Link) error {
	cid := normCluster(k.ClusterID)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin helm link: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	if link == nil {
		if _, err := tx.Exec(ctx, `DELETE FROM helm_version_checks WHERE cluster_id=$1 AND namespace=$2 AND release=$3`, cid, k.Namespace, k.Release); err != nil {
			return fmt.Errorf("clear helm check: %w", err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM helm_source_links WHERE cluster_id=$1 AND namespace=$2 AND release=$3`, cid, k.Namespace, k.Release); err != nil {
			return fmt.Errorf("delete helm link: %w", err)
		}
		return tx.Commit(ctx)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO helm_source_links (cluster_id, namespace, release, kind, ref, chart, method, linked_by, linked_at)
		SELECT $1,$2,$3,$4,$5,$6,$7,$8,now()
		WHERE EXISTS (SELECT 1 FROM helm_release_snapshots WHERE cluster_id=$1 AND namespace=$2 AND release=$3)
		ON CONFLICT (cluster_id, namespace, release) DO UPDATE SET
			kind=EXCLUDED.kind, ref=EXCLUDED.ref, chart=EXCLUDED.chart, method=EXCLUDED.method,
			linked_by=EXCLUDED.linked_by, linked_at=now()`,
		cid, k.Namespace, k.Release, string(link.Kind), link.Ref, link.Chart, string(link.Method), link.LinkedBy); err != nil {
		return fmt.Errorf("save helm link: %w", err)
	}
	return tx.Commit(ctx)
}

// SaveCheck stores the outcome of a version check for k, stamping CheckedAt now.
// A release with no snapshot is a no-op.
func (s *Store) SaveCheck(ctx context.Context, k ReleaseKey, st CheckState) error {
	cands := st.Candidates
	if cands == nil {
		cands = []Candidate{}
	}
	b, err := json.Marshal(cands)
	if err != nil {
		return fmt.Errorf("encode helm candidates: %w", err)
	}
	cid := normCluster(k.ClusterID)
	_, err = s.pool.Exec(ctx, `
		INSERT INTO helm_version_checks (cluster_id, namespace, release, status, latest, checked_at, detail, last_notified, candidates)
		SELECT $1,$2,$3,$4,$5,now(),$6,$7,$8
		WHERE EXISTS (SELECT 1 FROM helm_release_snapshots WHERE cluster_id=$1 AND namespace=$2 AND release=$3)
		ON CONFLICT (cluster_id, namespace, release) DO UPDATE SET
			status=EXCLUDED.status, latest=EXCLUDED.latest, checked_at=now(), detail=EXCLUDED.detail,
			last_notified=EXCLUDED.last_notified, candidates=EXCLUDED.candidates`,
		cid, k.Namespace, k.Release, st.Status, st.Latest, st.Detail, st.LastNotified, b)
	if err != nil {
		return fmt.Errorf("save helm check: %w", err)
	}
	return nil
}

// ReplaceLink, in one transaction, sets k's link (nil removes it) and resets
// its check state to StatusPending (StatusUnlinked for nil), keeping
// last_notified so a version already announced is not announced again. The
// snapshot row is locked so a concurrent prune cannot drop it mid-way.
func (s *Store) ReplaceLink(ctx context.Context, k ReleaseKey, link *Link) error {
	cid := normCluster(k.ClusterID)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin helm link: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	var one int
	err = tx.QueryRow(ctx, `SELECT 1 FROM helm_release_snapshots WHERE cluster_id=$1 AND namespace=$2 AND release=$3 FOR UPDATE`,
		cid, k.Namespace, k.Release).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNoSnapshot
	} else if err != nil {
		return fmt.Errorf("lock helm snapshot: %w", err)
	}
	status := StatusUnlinked
	if link == nil {
		_, err = tx.Exec(ctx, `DELETE FROM helm_source_links WHERE cluster_id=$1 AND namespace=$2 AND release=$3`, cid, k.Namespace, k.Release)
	} else {
		status = StatusPending
		_, err = tx.Exec(ctx, `
			INSERT INTO helm_source_links (cluster_id, namespace, release, kind, ref, chart, method, linked_by, linked_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,now())
			ON CONFLICT (cluster_id, namespace, release) DO UPDATE SET
				kind=EXCLUDED.kind, ref=EXCLUDED.ref, chart=EXCLUDED.chart, method=EXCLUDED.method,
				linked_by=EXCLUDED.linked_by, linked_at=now()`,
			cid, k.Namespace, k.Release, string(link.Kind), link.Ref, link.Chart, string(link.Method), link.LinkedBy)
	}
	if err != nil {
		return fmt.Errorf("save helm link: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO helm_version_checks (cluster_id, namespace, release, status) VALUES ($1,$2,$3,$4)
		ON CONFLICT (cluster_id, namespace, release) DO UPDATE SET
			status=EXCLUDED.status, latest='', checked_at=now(), detail='', candidates='[]'`,
		cid, k.Namespace, k.Release, status); err != nil {
		return fmt.Errorf("reset helm check: %w", err)
	}
	return tx.Commit(ctx)
}

// CommitCheck saves st as k's check state, and link (when not nil) as its
// link, only if k is still as the check saw it in seen: the same link (kind,
// ref and link time), not unlinked by the user when it had none, and the
// same last_notified. The snapshot row is locked as ReplaceLink locks it, so
// a link change by a user or a second checker cannot interleave; a check
// never undoes a user's link change, and a version is announced at most once.
// It reports whether it saved; a pruned release is not saved either.
func (s *Store) CommitCheck(ctx context.Context, k ReleaseKey, seen Tracking, link *Link, st CheckState) (bool, error) {
	cid := normCluster(k.ClusterID)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin helm check: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	// Lock first, then read in a separate statement: under READ COMMITTED a
	// statement's snapshot predates its wait for the lock, and ReplaceLink
	// does not update the locked row, so reading the link and check in the
	// locking statement would see them as they were before the wait.
	var one int
	err = tx.QueryRow(ctx, `SELECT 1 FROM helm_release_snapshots WHERE cluster_id=$1 AND namespace=$2 AND release=$3 FOR UPDATE`,
		cid, k.Namespace, k.Release).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("lock helm snapshot: %w", err)
	}
	var kind, ref, status, notified *string
	var linkedAt *time.Time
	if err := tx.QueryRow(ctx, `
		SELECT l.kind, l.ref, l.linked_at, c.status, c.last_notified
		FROM helm_release_snapshots h
		LEFT JOIN helm_source_links l USING (cluster_id, namespace, release)
		LEFT JOIN helm_version_checks c USING (cluster_id, namespace, release)
		WHERE h.cluster_id=$1 AND h.namespace=$2 AND h.release=$3`,
		cid, k.Namespace, k.Release).Scan(&kind, &ref, &linkedAt, &status, &notified); err != nil {
		return false, fmt.Errorf("read helm tracking: %w", err)
	}
	seenNotified := ""
	if seen.State != nil {
		seenNotified = seen.State.LastNotified
	}
	switch {
	case deref(notified) != seenNotified:
		return false, nil
	case seen.Link == nil && (kind != nil || deref(status) == StatusUnlinked):
		return false, nil
	case seen.Link != nil && (kind == nil || SourceKind(*kind) != seen.Link.Kind || *ref != seen.Link.Ref || !linkedAt.Equal(seen.Link.LinkedAt)):
		return false, nil
	}
	if link != nil {
		if _, err := tx.Exec(ctx, `
			INSERT INTO helm_source_links (cluster_id, namespace, release, kind, ref, chart, method, linked_by, linked_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,now())`,
			cid, k.Namespace, k.Release, string(link.Kind), link.Ref, link.Chart, string(link.Method), link.LinkedBy); err != nil {
			return false, fmt.Errorf("save helm link: %w", err)
		}
	}
	cands := st.Candidates
	if cands == nil {
		cands = []Candidate{}
	}
	b, err := json.Marshal(cands)
	if err != nil {
		return false, fmt.Errorf("encode helm candidates: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO helm_version_checks (cluster_id, namespace, release, status, latest, checked_at, detail, last_notified, candidates)
		VALUES ($1,$2,$3,$4,$5,now(),$6,$7,$8)
		ON CONFLICT (cluster_id, namespace, release) DO UPDATE SET
			status=EXCLUDED.status, latest=EXCLUDED.latest, checked_at=now(), detail=EXCLUDED.detail,
			last_notified=EXCLUDED.last_notified, candidates=EXCLUDED.candidates`,
		cid, k.Namespace, k.Release, st.Status, st.Latest, st.Detail, st.LastNotified, b); err != nil {
		return false, fmt.Errorf("save helm check: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit helm check: %w", err)
	}
	return true, nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
