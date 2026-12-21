package helm

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"helm.sh/helm/v4/pkg/release/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/kubecenter/kubecenter/internal/audit"
)

// rollbackFixture holds web at revisions 1 (superseded) and 2 (deployed);
// the fake SDK serves both by revision.
func newRollbackFixture(t *testing.T) *upgradeFixture {
	t.Helper()
	r1 := mkRelease("a", "web", 1, common.StatusSuperseded, "1", secretManifest("b2xk"), map[string]any{"replicas": 1})
	r2 := mkRelease("a", "web", 2, common.StatusDeployed, "2", secretManifest("c2VjcmV0"), map[string]any{"replicas": 3})
	f := newUpgradeFixture(t, r1, r2)
	f.ops.cur = r2
	f.ops.byRev = map[int]*releasev1.Release{1: r1, 2: r2}
	return f
}

func (f *upgradeFixture) rbPreview(t *testing.T, req RollbackPreviewRequest) *httptest.ResponseRecorder {
	t.Helper()
	return doReq(t, testUser, "local", http.MethodPost, "/helm/releases/a/web/rollback/preview", jsonBody(t, req), f.h.HandleRollbackPreview, webParams)
}

func (f *upgradeFixture) rbApply(t *testing.T, req RollbackRequest) *httptest.ResponseRecorder {
	t.Helper()
	return doReq(t, testUser, "local", http.MethodPost, "/helm/releases/a/web/rollback", jsonBody(t, req), f.h.HandleRollback, webParams)
}

func TestRollbackPreview_DiffsRevisions(t *testing.T) {
	f := newRollbackFixture(t)
	rr := f.rbPreview(t, RollbackPreviewRequest{Revision: 1})
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	if b := rr.Body.String(); strings.Contains(b, "c2VjcmV0") || strings.Contains(b, "b2xk") {
		t.Errorf("response leaks Secret data: %s", b)
	}
	var resp struct{ Data RollbackPreview }
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	p := resp.Data
	if p.FromRevision != 2 || p.ToRevision != 1 || p.FromVersion != "2" || p.ToVersion != "1" ||
		!strings.Contains(p.ValuesDiff, "-replicas: 3") || !strings.Contains(p.ValuesDiff, "+replicas: 1") ||
		!strings.Contains(p.ManifestDiff, "masked, sha256:") {
		t.Errorf("preview = %+v", p)
	}
	e := f.au.snapshot()
	if len(e) != 1 || e[0].Action != audit.ActionHelmValuesReveal || e[0].Result != audit.ResultSuccess {
		t.Errorf("audit = %+v", e)
	}
	if c := f.ops.called(); slices.Contains(c, "rollback") {
		t.Errorf("SDK calls = %v", c)
	}
}

func TestRollbackPreview_BadRevision(t *testing.T) {
	f := newRollbackFixture(t)
	for _, rev := range []int{0, -1, 2, 5} {
		wantRefusal(t, f.rbPreview(t, RollbackPreviewRequest{Revision: rev}), http.StatusBadRequest, "invalid_revision")
		wantRefusal(t, f.rbApply(t, RollbackRequest{Revision: rev, ExpectRevision: 2}), http.StatusBadRequest, "invalid_revision")
	}
	// Revision 1 must be absent from the history, not just from the SDK.
	f = newUpgradeFixture(t, mkRelease("a", "web", 3, common.StatusDeployed, "3", "", nil))
	wantRefusal(t, f.rbPreview(t, RollbackPreviewRequest{Revision: 2}), http.StatusNotFound, "revision_not_found")
	wantRefusal(t, f.rbApply(t, RollbackRequest{Revision: 2, ExpectRevision: 3}), http.StatusNotFound, "revision_not_found")
	if c := f.ops.called(); len(c) != 0 {
		t.Errorf("SDK calls = %v, want none", c)
	}
}

func TestRollbackApply_GuardsAndAccepts(t *testing.T) {
	// changed since the preview
	f := newRollbackFixture(t)
	wantRefusal(t, f.rbApply(t, RollbackRequest{Revision: 1, ExpectRevision: 1}), http.StatusConflict, "release_changed")
	// read-only
	f = newRollbackFixture(t)
	f.h.SetSelfRelease("web", "a")
	wantRefusal(t, f.rbApply(t, RollbackRequest{Revision: 1, ExpectRevision: 2}), http.StatusConflict, "release_read_only")
	// busy
	f = newUpgradeFixture(t,
		mkRelease("a", "web", 1, common.StatusSuperseded, "1", "", nil),
		mkRelease("a", "web", 2, common.StatusPendingUpgrade, "2", "", nil))
	wantRefusal(t, f.rbApply(t, RollbackRequest{Revision: 1, ExpectRevision: 2}), http.StatusConflict, "release_busy")
	wantRefusal(t, f.rbPreview(t, RollbackPreviewRequest{Revision: 1}), http.StatusConflict, "release_busy")
	// unreadable
	cs := fake.NewClientset(gzipBombSecret(t, "a", "web", 2))
	store(t, cs, mkRelease("a", "web", 1, common.StatusSuperseded, "1", "", nil))
	f = newUpgradeFixtureCS(t, cs)
	wantRefusal(t, f.rbApply(t, RollbackRequest{Revision: 1, ExpectRevision: 2}), http.StatusUnprocessableEntity, "release_unreadable")
	wantRefusal(t, f.rbPreview(t, RollbackPreviewRequest{Revision: 1}), http.StatusUnprocessableEntity, "release_unreadable")
	if c := f.ops.called(); len(c) != 0 {
		t.Errorf("SDK calls = %v, want none", c)
	}

	f = newRollbackFixture(t)
	rr := f.rbApply(t, RollbackRequest{Revision: 1, ExpectRevision: 2})
	if rr.Code != http.StatusAccepted {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	var resp struct{ Data WriteAccepted }
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if resp.Data.Revision != 2 {
		t.Errorf("accepted = %s", rr.Body)
	}
	e := waitAudit(t, f.au, 2)
	if len(e) != 2 || e[0].Action != audit.ActionHelmRollback || e[1].Action != audit.ActionHelmRollback || e[1].Result != audit.ResultSuccess {
		t.Fatalf("audit = %+v", e)
	}
	if c := f.ops.called(); !slices.Contains(c, "rollback") {
		t.Errorf("SDK calls = %v, want rollback", c)
	}
}

func TestRollback_NoLinkNoStore(t *testing.T) {
	f := newRollbackFixture(t)
	f.h.store = nil
	if rr := f.rbPreview(t, RollbackPreviewRequest{Revision: 1}); rr.Code != http.StatusOK {
		t.Fatalf("preview %d: %s", rr.Code, rr.Body)
	}
	if rr := f.rbApply(t, RollbackRequest{Revision: 1, ExpectRevision: 2}); rr.Code != http.StatusAccepted {
		t.Fatalf("apply %d: %s", rr.Code, rr.Body)
	}
	waitAudit(t, f.au, 3)
}

func TestRollbackApply_ReleaseChangedBeforeAndAfterAccept(t *testing.T) {
	f := newRollbackFixture(t)
	r := *f.ops.cur
	r.Version = 3 // another change landed after the guard read
	f.ops.cur = &r
	wantRefusal(t, f.rbApply(t, RollbackRequest{Revision: 1, ExpectRevision: 2}), http.StatusConflict, "release_changed")
	if c := f.ops.called(); slices.Contains(c, "rollback") {
		t.Errorf("SDK calls = %v", c)
	}

	f = newRollbackFixture(t)
	base := *f.ops.cur
	f.ops.currentFn = func(n int) *releasev1.Release {
		r := base
		r.Version = 2 + n // the background read sees a newer revision
		return &r
	}
	if rr := f.rbApply(t, RollbackRequest{Revision: 1, ExpectRevision: 2}); rr.Code != http.StatusAccepted {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	e := waitAudit(t, f.au, 2)
	if len(e) != 2 || e[1].Result != audit.ResultFailure {
		t.Fatalf("audit = %+v", e)
	}
	if c := f.ops.called(); slices.Contains(c, "rollback") {
		t.Errorf("SDK calls = %v, want no rollback", c)
	}
}

func TestRollbackPreview_NilTargetChart(t *testing.T) {
	f := newRollbackFixture(t)
	r1 := *f.ops.byRev[1]
	r1.Chart = nil
	f.ops.byRev[1] = &r1
	if rr := f.rbPreview(t, RollbackPreviewRequest{Revision: 1}); rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
}
