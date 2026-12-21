package helm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	kcstore "github.com/kubecenter/kubecenter/internal/store"
)

const (
	testDatabaseURLEnv     = "KUBECENTER_TEST_DATABASE_URL"
	testDatabaseRequireEnv = "KUBECENTER_TEST_REQUIRE_DATABASE"
)

var (
	migrateOnce sync.Once
	migrateErr  error
)

// testStore returns a Store over the migrated test database, or skips when
// none is configured (KUBECENTER_TEST_REQUIRE_DATABASE turns the skip into a
// failure), as internal/notifications' harness does.
func testStore(t *testing.T) *Store {
	t.Helper()
	connString := strings.TrimSpace(os.Getenv(testDatabaseURLEnv))
	if connString == "" {
		switch strings.ToLower(strings.TrimSpace(os.Getenv(testDatabaseRequireEnv))) {
		case "", "0", "false", "no":
			t.Skipf("%s is not set; skipping PostgreSQL-backed helm test", testDatabaseURLEnv)
		default:
			t.Fatalf("%s is set but %s is empty; a database was required", testDatabaseRequireEnv, testDatabaseURLEnv)
		}
	}
	migrateOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		db, err := kcstore.New(ctx, connString, 0, 0, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			migrateErr = fmt.Errorf("connecting to %s and applying migrations: %w", testDatabaseURLEnv, err)
			return
		}
		db.Close()
	})
	if migrateErr != nil {
		t.Fatalf("test database unavailable: %v", migrateErr)
	}
	config, err := pgxpool.ParseConfig(connString)
	if err != nil {
		t.Fatalf("parsing %s: %v", testDatabaseURLEnv, err)
	}
	config.MaxConns = 4
	config.MinConns = 0
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatalf("creating test pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return NewStore(pool)
}

// uniqueNS isolates a test's rows from siblings and reruns sharing the database.
func uniqueNS(t *testing.T, s string) string {
	return fmt.Sprintf("%s-%s-%d", s, strings.ToLower(t.Name()), time.Now().UnixNano())
}

func rel(ns, name string) ReleaseSummary {
	return ReleaseSummary{
		Name: name, Namespace: ns, Chart: "nginx", ChartVersion: "1.2.3", AppVersion: "9.9", Icon: "http://i/x.png",
		Match: MatchMeta{Home: "https://h", Sources: []string{"https://s1", "https://s2"}, Maintainers: []string{"ann"}},
	}
}

func snapshotsIn(t *testing.T, s *Store, ns string) map[ReleaseKey]Snapshot {
	t.Helper()
	all, err := s.Snapshots(t.Context())
	if err != nil {
		t.Fatalf("Snapshots: %v", err)
	}
	out := map[ReleaseKey]Snapshot{}
	for _, sn := range all {
		if sn.Namespace == ns {
			out[ReleaseKey{sn.ClusterID, sn.Namespace, sn.Release}] = sn
		}
	}
	return out
}

func TestStore_SnapshotRoundTrip(t *testing.T) {
	s := testStore(t)
	ns := uniqueNS(t, "a")
	if _, err := s.UpsertSnapshots(t.Context(), "", []ReleaseSummary{rel(ns, "web")}); err != nil {
		t.Fatal(err)
	}
	got := snapshotsIn(t, s, ns)[ReleaseKey{"", ns, "web"}]
	if got.Chart != "nginx" || got.ChartVersion != "1.2.3" || got.AppVersion != "9.9" || got.Icon != "http://i/x.png" {
		t.Fatalf("chart fields: %+v", got)
	}
	if got.Match.Home != "https://h" || len(got.Match.Sources) != 2 || got.Match.Maintainers[0] != "ann" {
		t.Fatalf("match: %+v", got.Match)
	}
	if time.Since(got.LastSeen) > time.Minute || got.LastSeen.IsZero() {
		t.Fatalf("LastSeen %v", got.LastSeen)
	}
	// "local" is the same cluster as "".
	if _, err := s.UpsertSnapshots(t.Context(), "local", []ReleaseSummary{rel(ns, "web")}); err != nil {
		t.Fatal(err)
	}
	if n := len(snapshotsIn(t, s, ns)); n != 1 {
		t.Fatalf("local and empty must be one cluster, got %d snapshots", n)
	}
}

// registerCluster adds a clusters row for id, as registering a remote
// cluster does: Snapshots skips the releases of clusters with none.
func registerCluster(t *testing.T, s *Store, id string) {
	t.Helper()
	if _, err := s.pool.Exec(t.Context(), `INSERT INTO clusters (id, name, api_server_url, auth_data)
		VALUES ($1, $1, 'https://example.invalid', '\x00'::bytea) ON CONFLICT (id) DO NOTHING`, id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = s.pool.Exec(context.Background(), `DELETE FROM clusters WHERE id = $1`, id) })
}

func TestStore_SameReleaseTwoClusters(t *testing.T) {
	s := testStore(t)
	ns := uniqueNS(t, "a")
	registerCluster(t, s, "c2")
	for _, c := range []string{"", "c2"} {
		if _, err := s.UpsertSnapshots(t.Context(), c, []ReleaseSummary{rel(ns, "web")}); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(snapshotsIn(t, s, ns)); n != 2 {
		t.Fatalf("want 2 snapshots, got %d", n)
	}
	k1, k2 := ReleaseKey{"", ns, "web"}, ReleaseKey{"c2", ns, "web"}
	if err := s.SetLink(t.Context(), k1, &Link{Kind: "artifacthub", Ref: "r/p", Chart: "nginx", Method: "matched"}); err != nil {
		t.Fatal(err)
	}
	got1, err := s.Tracking(t.Context(), "", []ReleaseKey{k1})
	if err != nil {
		t.Fatal(err)
	}
	got2, err := s.Tracking(t.Context(), "c2", []ReleaseKey{k2})
	if err != nil {
		t.Fatal(err)
	}
	if got1[k1].Link == nil || got1[k1].Link.Ref != "r/p" {
		t.Fatalf("k1 link: %+v", got1[k1])
	}
	if _, ok := got2[k2]; !ok || got2[k2].Link != nil {
		t.Fatalf("k2 must exist and stay unlinked: %+v", got2)
	}
}

func TestStore_PruneNamespaceKeepsOthers(t *testing.T) {
	s := testStore(t)
	a, b := uniqueNS(t, "a"), uniqueNS(t, "b")
	if _, err := s.UpsertSnapshots(t.Context(), "", []ReleaseSummary{rel(a, "x"), rel(a, "y"), rel(b, "x")}); err != nil {
		t.Fatal(err)
	}
	if err := s.PruneSnapshots(t.Context(), "", a, []ReleaseSummary{rel(a, "x")}, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n := len(snapshotsIn(t, s, a)); n != 1 {
		t.Fatalf("namespace a: want 1 (x kept, y pruned), got %d", n)
	}
	if n := len(snapshotsIn(t, s, b)); n != 1 {
		t.Fatalf("namespace b must be untouched, got %d", n)
	}
}

// A prune works from a list read earlier: a release recorded or linked after
// that read must survive it, or a just-saved link is cascaded away.
func TestStore_PruneSparesRowsSeenAfterTheList(t *testing.T) {
	s := testStore(t)
	ns := uniqueNS(t, "a")
	if _, err := s.UpsertSnapshots(t.Context(), "", []ReleaseSummary{rel(ns, "old"), rel(ns, "relinked")}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	listedAt := time.Now()
	time.Sleep(50 * time.Millisecond)
	if _, err := s.UpsertSnapshots(t.Context(), "", []ReleaseSummary{rel(ns, "late")}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetLink(t.Context(), ReleaseKey{"", ns, "relinked"}, &Link{Kind: "repo", Ref: "https://r", Method: "manual", LinkedBy: "u"}); err != nil {
		t.Fatal(err)
	}
	if err := s.PruneSnapshots(t.Context(), "", ns, nil, listedAt); err != nil {
		t.Fatal(err)
	}
	got := snapshotsIn(t, s, ns)
	if _, ok := got[ReleaseKey{"", ns, "old"}]; ok {
		t.Fatal("old: last seen before the list, must be pruned")
	}
	for _, name := range []string{"late", "relinked"} {
		if _, ok := got[ReleaseKey{"", ns, name}]; !ok {
			t.Fatalf("%s: recorded or linked after the list, must survive the prune", name)
		}
	}
	t.Cleanup(func() { _ = s.PruneSnapshots(context.Background(), "", ns, nil, time.Now().Add(time.Hour)) })
}

func TestStore_PruneCascades(t *testing.T) {
	s := testStore(t)
	ns := uniqueNS(t, "a")
	k := ReleaseKey{"", ns, "web"}
	if _, err := s.UpsertSnapshots(t.Context(), "", []ReleaseSummary{rel(ns, "web")}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetLink(t.Context(), k, &Link{Kind: "repo", Ref: "https://r", Method: "manual", LinkedBy: "u"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveCheck(t.Context(), k, CheckState{Status: "linked", Latest: "2.0.0"}); err != nil {
		t.Fatal(err)
	}
	if err := s.PruneSnapshots(t.Context(), "", ns, nil, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, err := s.Tracking(t.Context(), "", []ReleaseKey{k})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("link and check must be gone: %+v", got)
	}
}

func TestStore_LinkThenUnlink(t *testing.T) {
	s := testStore(t)
	ns := uniqueNS(t, "a")
	k := ReleaseKey{"", ns, "web"}
	if _, err := s.UpsertSnapshots(t.Context(), "", []ReleaseSummary{rel(ns, "web")}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetLink(t.Context(), k, &Link{Kind: "artifacthub", Ref: "r/p", Chart: "nginx", Method: "manual", LinkedBy: "u"}); err != nil {
		t.Fatal(err)
	}
	want := CheckState{Status: "ambiguous", Latest: "2.0.0", Detail: "d", LastNotified: "2.0.0",
		Candidates: []Candidate{{Ref: "r/p", DisplayName: "P", Publisher: "pub", Verified: true}}}
	if err := s.SaveCheck(t.Context(), k, want); err != nil {
		t.Fatal(err)
	}
	got, err := s.Tracking(t.Context(), "", []ReleaseKey{k})
	if err != nil {
		t.Fatal(err)
	}
	tr := got[k]
	if tr.Link == nil || tr.Link.LinkedBy != "u" || tr.Link.LinkedAt.IsZero() || tr.LastSeen.IsZero() {
		t.Fatalf("link: %+v", tr)
	}
	if tr.State == nil || tr.State.Status != "ambiguous" || tr.State.LastNotified != "2.0.0" ||
		len(tr.State.Candidates) != 1 || !tr.State.Candidates[0].Verified || tr.State.CheckedAt.IsZero() {
		t.Fatalf("state: %+v", tr.State)
	}
	if err := s.SetLink(t.Context(), k, nil); err != nil {
		t.Fatal(err)
	}
	got, err = s.Tracking(t.Context(), "", []ReleaseKey{k})
	if err != nil {
		t.Fatal(err)
	}
	if got[k].Link != nil || got[k].State != nil {
		t.Fatalf("unlink must clear link and check: %+v", got[k])
	}
	if got[k].LastSeen.IsZero() {
		t.Fatal("snapshot must remain")
	}
}

func TestStore_ReplaceLinkKeepsLastNotified(t *testing.T) {
	s := testStore(t)
	ns := uniqueNS(t, "a")
	k := ReleaseKey{"", ns, "web"}
	if err := s.ReplaceLink(t.Context(), k, &Link{Kind: "repo", Ref: "https://x", Method: "manual"}); !errors.Is(err, ErrNoSnapshot) {
		t.Fatalf("no snapshot: err = %v, want ErrNoSnapshot", err)
	}
	if _, err := s.UpsertSnapshots(t.Context(), "", []ReleaseSummary{rel(ns, "web")}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetLink(t.Context(), k, &Link{Kind: "artifacthub", Ref: "old/p", Chart: "nginx", Method: "matched"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveCheck(t.Context(), k, CheckState{Status: "linked", Latest: "2.0.0", Detail: "d", LastNotified: "2.0.0",
		Candidates: []Candidate{{Ref: "r/p"}}}); err != nil {
		t.Fatal(err)
	}
	read := func() Tracking {
		t.Helper()
		got, err := s.Tracking(t.Context(), "", []ReleaseKey{k})
		if err != nil {
			t.Fatal(err)
		}
		return got[k]
	}

	if err := s.ReplaceLink(t.Context(), k, &Link{Kind: "artifacthub", Ref: "new/p", Chart: "nginx", Method: "manual", LinkedBy: "u"}); err != nil {
		t.Fatal(err)
	}
	tr := read()
	if tr.Link == nil || tr.Link.Ref != "new/p" || tr.Link.Method != "manual" || tr.Link.LinkedBy != "u" {
		t.Errorf("link = %+v", tr.Link)
	}
	if st := tr.State; st == nil || st.Status != StatusPending || st.Latest != "" || st.Detail != "" || len(st.Candidates) != 0 || st.LastNotified != "2.0.0" {
		t.Errorf("state after relink = %+v", st)
	}

	if err := s.ReplaceLink(t.Context(), k, nil); err != nil {
		t.Fatal(err)
	}
	tr = read()
	if tr.Link != nil || tr.State == nil || tr.State.Status != StatusUnlinked || tr.State.LastNotified != "2.0.0" {
		t.Errorf("after unlink: link %+v state %+v", tr.Link, tr.State)
	}
}

// I3: deleting a cluster removes its releases, links and checks, and only its.
func TestStore_DeleteClusterRemovesOnlyThatCluster(t *testing.T) {
	s := testStore(t)
	ns := uniqueNS(t, "a")
	gone, other := "gone-"+ns, "other-"+ns
	for _, c := range []string{"", gone, other} {
		if _, err := s.UpsertSnapshots(t.Context(), c, []ReleaseSummary{rel(ns, "web")}); err != nil {
			t.Fatal(err)
		}
		if err := s.ReplaceLink(t.Context(), ReleaseKey{c, ns, "web"}, &Link{Kind: SourceArtifactHub, Ref: "r/p", Chart: "nginx", Method: LinkManual}); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, c := range []string{"", other} {
			_ = s.PruneSnapshots(context.Background(), c, ns, nil, time.Now().Add(time.Hour))
		}
	})
	if err := s.DeleteCluster(t.Context(), gone); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteCluster(t.Context(), "local"); err != nil { // never the local cluster's rows
		t.Fatal(err)
	}
	for _, table := range []string{"helm_release_snapshots", "helm_source_links", "helm_version_checks"} {
		var n int
		if err := s.pool.QueryRow(t.Context(), `SELECT count(*) FROM `+table+` WHERE cluster_id = $1`, gone).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Errorf("%s: %d rows left for the deleted cluster", table, n)
		}
	}
	for _, c := range []string{"", other} {
		k := ReleaseKey{c, ns, "web"}
		tr, err := s.Tracking(t.Context(), c, []ReleaseKey{k})
		if err != nil {
			t.Fatal(err)
		}
		if tr[k].Link == nil || tr[k].State == nil {
			t.Errorf("cluster %q lost its release: %+v", c, tr[k])
		}
	}
}

// I3: the checker reads no release of a cluster that is not registered (an
// orphan of a cluster deleted before DeleteCluster ran on delete).
func TestStore_SnapshotsSkipUnregisteredClusters(t *testing.T) {
	s := testStore(t)
	ns := uniqueNS(t, "a")
	reg, orphan := "reg-"+ns, "orphan-"+ns
	registerCluster(t, s, reg)
	for _, c := range []string{"", reg, orphan} {
		if _, err := s.UpsertSnapshots(t.Context(), c, []ReleaseSummary{rel(ns, "web")}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = s.DeleteCluster(context.Background(), c)
			_ = s.PruneSnapshots(context.Background(), c, ns, nil, time.Now().Add(time.Hour))
		})
	}
	got := snapshotsIn(t, s, ns)
	if _, ok := got[ReleaseKey{orphan, ns, "web"}]; ok || len(got) != 2 {
		t.Errorf("snapshots = %v, want the local and the registered cluster's only", got)
	}
}

// I4: UpsertSnapshots reports whether it inserted a row.
func TestStore_UpsertReportsNewRows(t *testing.T) {
	s := testStore(t)
	ns := uniqueNS(t, "a")
	t.Cleanup(func() { _ = s.PruneSnapshots(context.Background(), "", ns, nil, time.Now().Add(time.Hour)) })
	for i, want := range []bool{true, false} {
		got, err := s.UpsertSnapshots(t.Context(), "", []ReleaseSummary{rel(ns, "web")})
		if err != nil || got != want {
			t.Fatalf("upsert %d: inserted=%v err=%v, want %v", i, got, err, want)
		}
	}
	if got, err := s.UpsertSnapshots(t.Context(), "", []ReleaseSummary{rel(ns, "web"), rel(ns, "db")}); err != nil || !got {
		t.Fatalf("one old, one new: inserted=%v err=%v, want true", got, err)
	}
}

func TestStore_DeleteSnapshotCascadesOnlyThatRelease(t *testing.T) {
	s := testStore(t)
	ns := uniqueNS(t, "a")
	k, other := ReleaseKey{"", ns, "web"}, ReleaseKey{"", ns, "db"}
	if _, err := s.UpsertSnapshots(t.Context(), "", []ReleaseSummary{rel(ns, "web"), rel(ns, "db")}); err != nil {
		t.Fatal(err)
	}
	for _, key := range []ReleaseKey{k, other} {
		if err := s.SetLink(t.Context(), key, &Link{Kind: "repo", Ref: "https://r", Method: "manual", LinkedBy: "u"}); err != nil {
			t.Fatal(err)
		}
		if err := s.SaveCheck(t.Context(), key, CheckState{Status: "linked", Latest: "2.0.0"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.DeleteSnapshot(t.Context(), k); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteSnapshot(t.Context(), k); err != nil { // already gone is not an error
		t.Fatal(err)
	}
	got, err := s.Tracking(t.Context(), "", []ReleaseKey{k, other})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got[k]; ok {
		t.Errorf("deleted release still tracked: %+v", got[k])
	}
	if o, ok := got[other]; !ok || o.Link == nil || o.State == nil {
		t.Errorf("other release lost its tracking: %+v", got)
	}
}
