package helm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"helm.sh/helm/v4/pkg/chart"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"

	"github.com/kubecenter/kubecenter/internal/audit"
)

func testDigest(version string) string { return "digest-of-" + version }

type allowAll struct{}

func (allowAll) CanAccessGroupResource(context.Context, string, string, []string, string, string, string, string) (bool, error) {
	return true, nil
}

// accessFunc answers each storage permission check, recording what was asked.
type accessFunc struct {
	mu    sync.Mutex
	asked []string
	fn    func(ctx context.Context, verb string) (bool, error)
}

func (a *accessFunc) CanAccessGroupResource(ctx context.Context, clusterID, username string, _ []string, verb, group, resource, ns string) (bool, error) {
	a.mu.Lock()
	a.asked = append(a.asked, strings.Join([]string{clusterID, username, verb, group, resource, ns}, " "))
	a.mu.Unlock()
	return a.fn(ctx, verb)
}

// shortBudget shrinks the pre-accept budget for one test.
func shortBudget(t *testing.T) {
	t.Helper()
	old := preAcceptBudget
	preAcceptBudget = 30 * time.Millisecond
	t.Cleanup(func() { preAcceptBudget = old })
}

func blockUntilDone(ctx context.Context, _ *Link, _, _ string) (chart.Charter, string, error) {
	<-ctx.Done()
	return nil, "", ctx.Err()
}

func TestUpgrade_SlowSourceAnswers504WithoutWriting(t *testing.T) {
	shortBudget(t)
	f := newUpgradeFixture(t, deployedWeb())
	f.h.fetchChart = blockUntilDone
	wantRefusal(t, f.apply(t, "local", UpgradeRequest{Version: "2", ExpectRevision: 1}), http.StatusGatewayTimeout, "source_timeout")
	wantRefusal(t, f.preview(t, "local", UpgradePreviewRequest{Version: "2"}), http.StatusGatewayTimeout, "source_timeout")
	if _, msg := errReason(t, f.apply(t, "local", UpgradeRequest{Version: "2", ExpectRevision: 1})); msg != "The chart source took too long; nothing was changed" {
		t.Errorf("message = %q", msg)
	}
	time.Sleep(20 * time.Millisecond)
	if c := f.ops.called(); slices.Contains(c, "upgrade") {
		t.Errorf("SDK calls = %v, want no upgrade", c)
	}
	if e := f.au.snapshot(); len(e) != 0 {
		t.Errorf("audit = %+v, want none", e)
	}
}

func TestRollback_SlowClusterAnswers504WithoutWriting(t *testing.T) {
	shortBudget(t)
	f := newRollbackFixture(t)
	f.h.SetAccessChecker(&accessFunc{fn: func(ctx context.Context, _ string) (bool, error) {
		<-ctx.Done()
		return false, ctx.Err()
	}})
	wantRefusal(t, f.rbApply(t, RollbackRequest{Revision: 1, ExpectRevision: 2}), http.StatusGatewayTimeout, "cluster_timeout")
	if c := f.ops.called(); slices.Contains(c, "rollback") {
		t.Errorf("SDK calls = %v, want no rollback", c)
	}
}

func TestWrite_NeedsStoragePermission(t *testing.T) {
	for _, denied := range []string{"create", "update"} {
		f := newRollbackFixture(t)
		acc := &accessFunc{fn: func(_ context.Context, verb string) (bool, error) { return verb != denied, nil }}
		f.h.SetAccessChecker(acc)
		rr := f.rbApply(t, RollbackRequest{Revision: 1, ExpectRevision: 2})
		wantRefusal(t, rr, http.StatusForbidden, "forbidden_storage")
		if _, msg := errReason(t, rr); msg != "You need permission to create and update Secrets in this namespace to change a Helm release" {
			t.Errorf("message = %q", msg)
		}
		wantRefusal(t, f.apply(t, "remote-1", UpgradeRequest{Version: "2", ExpectRevision: 2}), http.StatusForbidden, "forbidden_storage")
		if c := f.ops.called(); slices.Contains(c, "rollback") || slices.Contains(c, "upgrade") {
			t.Errorf("%s denied: SDK calls = %v", denied, c)
		}
		if !slices.Contains(acc.asked, "local alice "+denied+"  secrets a") || !slices.Contains(acc.asked, "remote-1 alice "+denied+"  secrets a") {
			t.Errorf("asked = %q", acc.asked)
		}
	}
}

func TestWrite_TwoRunningRefusesAThird(t *testing.T) {
	for range cap(writeSlots) {
		writeSlots <- struct{}{}
	}
	defer func() {
		for range cap(writeSlots) {
			<-writeSlots
		}
	}()
	f := newRollbackFixture(t)
	rr := f.rbApply(t, RollbackRequest{Revision: 1, ExpectRevision: 2})
	wantRefusal(t, rr, http.StatusServiceUnavailable, "writes_busy")
	if _, msg := errReason(t, rr); msg != "Two Helm changes are already running; try again shortly" {
		t.Errorf("message = %q", msg)
	}
	f.ops.cur.Version = 2
	wantRefusal(t, f.apply(t, "local", UpgradeRequest{Version: "2", ExpectRevision: 2}), http.StatusServiceUnavailable, "writes_busy")
	if c := f.ops.called(); slices.Contains(c, "rollback") || slices.Contains(c, "upgrade") {
		t.Errorf("SDK calls = %v", c)
	}
}

func TestWrite_SlotFreedWhenTheWriteEnds(t *testing.T) {
	f := newRollbackFixture(t)
	for range 3 * cap(writeSlots) {
		if rr := f.rbApply(t, RollbackRequest{Revision: 1, ExpectRevision: 2}); rr.Code != http.StatusAccepted {
			t.Fatalf("status %d: %s", rr.Code, rr.Body)
		}
		waitLastWrite(t, f, "succeeded")
	}
}

func TestMemoryBounds(t *testing.T) {
	if cap(chartSlots) != 1 || maxChartDecompressed != 32<<20 || cap(writeSlots) != 2 {
		t.Errorf("chartSlots %d, maxChartDecompressed %d, writeSlots %d", cap(chartSlots), maxChartDecompressed, cap(writeSlots))
	}
}

func getLastWrite(t *testing.T, f *upgradeFixture) *LastWrite {
	t.Helper()
	rr := do(t, testUser, "local", "/helm/releases/a/web", f.h.HandleGetRelease, webParams)
	var got struct{ Data ReleaseDetail }
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rr.Body.String(), "SDK-SECRET-TEXT") {
		t.Fatalf("release detail leaks the SDK error: %s", rr.Body)
	}
	return got.Data.LastWrite
}

func waitLastWrite(t *testing.T, f *upgradeFixture, state string) *LastWrite {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		lw := getLastWrite(t, f)
		if lw != nil && lw.State == state {
			return lw
		}
		if time.Now().After(deadline) {
			t.Fatalf("lastWrite = %+v, want state %q", lw, state)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestLastWrite_ReportsTheOutcome(t *testing.T) {
	f := newUpgradeFixture(t, deployedWeb())
	if lw := getLastWrite(t, f); lw != nil {
		t.Fatalf("lastWrite before any write = %+v", lw)
	}
	if rr := f.apply(t, "local", UpgradeRequest{Version: "2", ExpectRevision: 1}); rr.Code != http.StatusAccepted {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	if lw := waitLastWrite(t, f, "succeeded"); lw.Action != "upgrade" || lw.FromRevision != 1 || lw.Message != "" {
		t.Errorf("lastWrite = %+v", lw)
	}

	f = newUpgradeFixture(t, deployedWeb())
	f.ops.upErr = errors.New("SDK-SECRET-TEXT: timed out")
	if rr := f.apply(t, "local", UpgradeRequest{Version: "2", ExpectRevision: 1}); rr.Code != http.StatusAccepted {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	if lw := waitLastWrite(t, f, "failed"); lw.Action != "upgrade" || lw.FromRevision != 1 || lw.Message != "Helm reported an error; the server log has the details" {
		t.Errorf("lastWrite = %+v", lw)
	}

	// A write that never gets to Helm (the release moved after the 202) is failed too.
	f = newRollbackFixture(t)
	f.ops.currentFn = func(n int) *releasev1.Release { r := *f.ops.byRev[2]; r.Version = 2 + n; return &r }
	if rr := f.rbApply(t, RollbackRequest{Revision: 1, ExpectRevision: 2}); rr.Code != http.StatusAccepted {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	if lw := waitLastWrite(t, f, "failed"); lw.Action != "rollback" || lw.FromRevision != 2 || !strings.Contains(lw.Message, "changed") {
		t.Errorf("lastWrite = %+v", lw)
	}
}

func TestLastWrite_ShutdownCancelsTheWrite(t *testing.T) {
	f := newUpgradeFixture(t, deployedWeb())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f.h.SetBaseContext(ctx)
	if rr := f.apply(t, "local", UpgradeRequest{Version: "2", ExpectRevision: 1}); rr.Code != http.StatusAccepted {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	if lw := waitLastWrite(t, f, "failed"); lw.Message != "k8sCenter shut down before the change finished" {
		t.Errorf("lastWrite = %+v", lw)
	}
	if e := waitAudit(t, f.au, 2); len(e) != 2 || e[1].Result != audit.ResultFailure {
		t.Errorf("audit = %+v", e)
	}
}

func TestWriteLog_EvictsOldEntries(t *testing.T) {
	var l writeLog
	old, fresh := ReleaseKey{"local", "a", "old"}, ReleaseKey{"local", "a", "new"}
	l.set(old, LastWrite{State: "succeeded", At: time.Now().Add(-lastWriteTTL - time.Minute)})
	if l.get(old) != nil {
		t.Error("an entry older than the TTL is still served")
	}
	l.set(fresh, LastWrite{State: "running", At: time.Now()})
	l.mu.Lock()
	_, kept := l.m[old]
	l.mu.Unlock()
	if kept || l.get(fresh) == nil {
		t.Errorf("old kept %v, fresh %+v", kept, l.get(fresh))
	}
}

func TestUpgrade_ChartDigestPinned(t *testing.T) {
	f := newUpgradeFixture(t, deployedWeb())
	rr := f.preview(t, "local", UpgradePreviewRequest{Version: "2"})
	var resp struct{ Data UpgradePreview }
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if rr.Code != http.StatusOK || resp.Data.ChartDigest != testDigest("2") {
		t.Fatalf("status %d, chartDigest %q", rr.Code, resp.Data.ChartDigest)
	}

	rr = f.apply(t, "local", UpgradeRequest{Version: "2", ExpectRevision: 1, ChartDigest: "something-else"})
	wantRefusal(t, rr, http.StatusConflict, "chart_changed")
	if _, msg := errReason(t, rr); msg != "The source now serves a different chart for this version; preview again" {
		t.Errorf("message = %q", msg)
	}
	body := `{"version":"2","values":"","expectRevision":1}`
	if rr := doReq(t, testUser, "local", http.MethodPost, "/x", body, f.h.HandleUpgrade, webParams); rr.Code != http.StatusBadRequest {
		t.Errorf("no digest: status %d: %s", rr.Code, rr.Body)
	}
	time.Sleep(20 * time.Millisecond)
	if c := f.ops.called(); slices.Contains(c, "upgrade") {
		t.Errorf("SDK calls = %v, want no upgrade", c)
	}
}

func TestCanWriteStorage_FailsClosed(t *testing.T) {
	h := newTestHandler(t, &fakeClients{cs: seeded(t)})
	rr := httptest.NewRecorder()
	if h.canWriteStorage(rr, t.Context(), testUser, "local", "a", []string{"create"}) || rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("no checker: status %d", rr.Code)
	}
	if _, msg := errReason(t, rr); msg != "Helm changes are not available" {
		t.Errorf("message = %q", msg)
	}
	h.SetAccessChecker(allowAll{})
	for _, verbs := range [][]string{nil, {}} {
		rr = httptest.NewRecorder()
		if h.canWriteStorage(rr, t.Context(), testUser, "local", "a", verbs) || rr.Code != http.StatusInternalServerError {
			t.Errorf("verbs %v: allowed, status %d", verbs, rr.Code)
		}
	}
	// Each call gets its own slice, so no caller can change another's check.
	v := storageWriteVerbs()
	v[0] = "get"
	if got := storageWriteVerbs(); !slices.Equal(got, []string{"create", "update"}) {
		t.Errorf("storageWriteVerbs() = %v", got)
	}
}
