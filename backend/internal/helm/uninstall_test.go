package helm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"helm.sh/helm/v4/pkg/release/common"

	"github.com/kubecenter/kubecenter/internal/audit"
)

func (f *upgradeFixture) uninstall(t *testing.T, cluster string, req UninstallRequest) *httptest.ResponseRecorder {
	t.Helper()
	return doReq(t, testUser, cluster, http.MethodPost, "/helm/releases/a/web/uninstall", jsonBody(t, req), f.h.HandleUninstall, webParams)
}

func noUninstall(t *testing.T, f *upgradeFixture) {
	t.Helper()
	if c := f.ops.called(); slices.Contains(c, "uninstall") {
		t.Errorf("SDK calls = %v, want no uninstall", c)
	}
}

func TestUninstall_ReadOnlyRefused(t *testing.T) {
	flux := `---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  namespace: a
  labels:
    helm.toolkit.fluxcd.io/name: web
    helm.toolkit.fluxcd.io/namespace: flux-system
`
	f := newUpgradeFixture(t, mkRelease("a", "web", 1, common.StatusDeployed, "1", flux, nil))
	wantRefusal(t, f.uninstall(t, "local", UninstallRequest{ExpectRevision: 1}), http.StatusConflict, "release_read_only")
	noUninstall(t, f)
}

func TestUninstall_SelfRefused(t *testing.T) {
	f := newUpgradeFixture(t, deployedWeb())
	f.h.SetSelfRelease("web", "a")
	wantRefusal(t, f.uninstall(t, "local", UninstallRequest{ExpectRevision: 1}), http.StatusConflict, "release_read_only")
	noUninstall(t, f)
}

func TestUninstall_ChangedRefused(t *testing.T) {
	f := newUpgradeFixture(t,
		mkRelease("a", "web", 2, common.StatusSuperseded, "1", "", nil),
		mkRelease("a", "web", 3, common.StatusDeployed, "1", "", nil))
	wantRefusal(t, f.uninstall(t, "local", UninstallRequest{ExpectRevision: 2}), http.StatusConflict, "release_changed")
	noUninstall(t, f)
}

func TestUninstall_NeedsDeleteOnSecrets(t *testing.T) {
	f := newUpgradeFixture(t, deployedWeb())
	acc := &accessFunc{fn: func(_ context.Context, verb string) (bool, error) { return verb != "delete", nil }}
	f.h.SetAccessChecker(acc)
	rr := f.uninstall(t, "local", UninstallRequest{ExpectRevision: 1})
	wantRefusal(t, rr, http.StatusForbidden, "forbidden_storage")
	if _, msg := errReason(t, rr); msg != "You need permission to delete Secrets in this namespace to change a Helm release" {
		t.Errorf("message = %q", msg)
	}
	if !slices.Contains(acc.asked, "local alice delete  secrets a") {
		t.Errorf("asked = %v", acc.asked)
	}
	noUninstall(t, f)
}

func TestUninstall_RemovesSnapshot(t *testing.T) {
	f := newUpgradeFixture(t, deployedWeb())
	rr := f.uninstall(t, "local", UninstallRequest{ExpectRevision: 1})
	if rr.Code != http.StatusAccepted {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	e := waitAudit(t, f.au, 2)
	if e[0].Action != audit.ActionHelmUninstall || e[1].Action != audit.ActionHelmUninstall ||
		e[1].Result != audit.ResultSuccess || e[1].Detail != "revision 1" {
		t.Fatalf("audit = %+v", e)
	}
	if c := f.ops.called(); !slices.Contains(c, "uninstall") {
		t.Errorf("SDK calls = %v, want uninstall", c)
	}
	// The snapshot goes inside the write, before its outcome is audited.
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	k := fkey("local", "a", "web")
	if _, ok := f.fs.snaps[k]; ok {
		t.Error("snapshot still recorded")
	}
	if _, ok := f.fs.links[k]; ok {
		t.Error("link still recorded")
	}
	// The remote cluster's release of the same name is untouched.
	if _, ok := f.fs.snaps[fkey("remote-1", "a", "web")]; !ok {
		t.Error("remote-1 snapshot deleted")
	}
}
