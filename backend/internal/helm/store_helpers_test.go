package helm

import (
	"context"
	"encoding/json"
	"fmt"
)

// Test-only writers. They bypass CommitCheck's checks (SaveCheck can drop
// last_notified, SetLink does not reset the check), so production code must
// use ReplaceLink and CommitCheck; these only set up a state to test.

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
