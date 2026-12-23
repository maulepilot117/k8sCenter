package helm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/chart"
	"helm.sh/helm/v4/pkg/chart/common"
	chartv2 "helm.sh/helm/v4/pkg/chart/v2"
	rcommon "helm.sh/helm/v4/pkg/release/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"

	"github.com/kubecenter/kubecenter/internal/audit"
)

func (f *fakeOps) dryRunInstall(context.Context, string, chart.Charter, map[string]any) (*releasev1.Release, error) {
	f.record("dryRunInstall")
	return f.dry, f.dryErr
}

// install records the call and, unless upErr is set, makes the release exist.
func (f *fakeOps) install(_ context.Context, name string, ch chart.Charter, vals map[string]any) error {
	f.record("install")
	if f.upErr != nil {
		return f.upErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cur = &releasev1.Release{Name: name, Namespace: "a", Version: 1, Chart: ch.(*chartv2.Chart), Config: vals,
		Info: &releasev1.Info{Status: rcommon.StatusDeployed}}
	return nil
}

var ahSource = ChartSource{Kind: SourceArtifactHub, Ref: "example/web", Chart: "web-chart"}

// newInstallFixture is the upgrade fixture with no release named web yet
// and an Artifact Hub that knows every package.
func newInstallFixture(t *testing.T) *upgradeFixture {
	t.Helper()
	f := newUpgradeFixture(t)
	f.ops.cur = nil
	f.h.ah = &stubAH{}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "a"}}
	if _, err := f.h.clients.(*fakeClients).cs.CoreV1().Namespaces().Create(context.Background(), ns, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *upgradeFixture) install(t *testing.T, req InstallRequest) *httptest.ResponseRecorder {
	t.Helper()
	if req.Namespace == "" {
		req.Namespace = "a"
	}
	if req.Name == "" {
		req.Name = "web"
	}
	if req.Source == (ChartSource{}) {
		req.Source = ahSource
	}
	if req.Version == "" {
		req.Version = "2"
	}
	if req.ChartDigest == "" {
		req.ChartDigest = testDigest(req.Version)
	}
	return doReq(t, testUser, "local", http.MethodPost, "/helm/install", jsonBody(t, req), f.h.HandleInstall, nil)
}

func (f *upgradeFixture) installPreview(t *testing.T, req InstallRequest) *httptest.ResponseRecorder {
	t.Helper()
	req.Namespace, req.Name, req.Source, req.Version = "a", "web", ahSource, "2"
	return doReq(t, testUser, "local", http.MethodPost, "/helm/install/preview", jsonBody(t, req), f.h.HandleInstallPreview, nil)
}

func TestInstall_NameTakenRefused(t *testing.T) {
	f := newInstallFixture(t)
	f.ops.cur = deployedWeb()
	wantRefusal(t, f.install(t, InstallRequest{}), http.StatusConflict, "release_exists")
	if c := f.ops.called(); slices.Contains(c, "install") {
		t.Errorf("SDK calls = %v", c)
	}
}

func TestInstall_NeedsStoragePermission(t *testing.T) {
	f := newInstallFixture(t)
	f.h.SetAccessChecker(&accessFunc{fn: func(_ context.Context, verb string) (bool, error) { return verb != "create", nil }})
	fetched := false
	f.h.fetchChart = func(context.Context, *Link, string, string) (chart.Charter, string, error) {
		fetched = true
		return nil, "", errors.New("unreachable")
	}
	wantRefusal(t, f.install(t, InstallRequest{}), http.StatusForbidden, "forbidden_storage")
	if fetched {
		t.Error("chart fetched without storage permission")
	}
}

func TestInstall_InvalidName(t *testing.T) {
	for _, name := range []string{"Bad_Name", strings.Repeat("a", 54)} {
		f := newInstallFixture(t)
		if rr := f.install(t, InstallRequest{Name: name}); rr.Code != http.StatusBadRequest {
			t.Errorf("%q: status %d: %s", name, rr.Code, rr.Body)
		}
		if c := f.ops.called(); len(c) != 0 {
			t.Errorf("%q: SDK calls = %v", name, c)
		}
	}
	f := newInstallFixture(t)
	if rr := f.install(t, InstallRequest{Name: strings.Repeat("a", 53)}); rr.Code != http.StatusAccepted {
		t.Errorf("53 characters: status %d: %s", rr.Code, rr.Body)
	}
}

func TestInstall_RecordsInstalledLink(t *testing.T) {
	f := newInstallFixture(t)
	ck := &fakeChecker{}
	f.h.SetChecker(ck)
	rr := f.install(t, InstallRequest{Values: "replicas: 2"})
	if rr.Code != http.StatusAccepted {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	var resp struct{ Data WriteAccepted }
	if _ = json.Unmarshal(rr.Body.Bytes(), &resp); resp.Data.Revision != 0 {
		t.Errorf("accepted = %s", rr.Body)
	}
	e := waitAudit(t, f.au, 2)
	if len(e) != 2 || e[0].Action != audit.ActionHelmInstall || e[1].Action != audit.ActionHelmInstall || e[1].Result != audit.ResultSuccess {
		t.Fatalf("audit = %+v", e)
	}
	f.fs.mu.Lock()
	l, snap := f.fs.links[fkey("local", "a", "web")], f.fs.snaps[fkey("local", "a", "web")]
	f.fs.mu.Unlock()
	if l == nil || l.Method != LinkInstalled || l.Kind != ahSource.Kind || l.Ref != ahSource.Ref || l.Chart != "web-chart" || l.LinkedBy != testUser.Username {
		t.Errorf("link = %+v", l)
	}
	if snap.Chart != "web-chart" || snap.ChartVersion != "2" || snap.Revision != 1 {
		t.Errorf("snapshot = %+v", snap)
	}
	if len(ck.one) != 1 || ck.one[0] != (ReleaseKey{"local", "a", "web"}) {
		t.Errorf("checks triggered = %v", ck.one)
	}
	if c := f.ops.called(); !slices.Contains(c, "install") {
		t.Errorf("SDK calls = %v", c)
	}
}

func TestInstall_DigestPinned(t *testing.T) {
	f := newInstallFixture(t)
	wantRefusal(t, f.install(t, InstallRequest{ChartDigest: "digest-of-something-else"}), http.StatusConflict, "chart_changed")
	if c := f.ops.called(); slices.Contains(c, "install") {
		t.Errorf("SDK calls = %v", c)
	}
}

func TestInstall_SlowSourceAnswersSourceTimeout(t *testing.T) {
	shortBudget(t)
	f := newInstallFixture(t)
	f.h.fetchChart = blockUntilDone
	wantRefusal(t, f.install(t, InstallRequest{}), http.StatusGatewayTimeout, "source_timeout")
}

func TestInstallPreview_MasksSecrets(t *testing.T) {
	f := newInstallFixture(t)
	f.ops.dry = mkRelease("a", "web", 1, rcommon.StatusPendingInstall, "2", secretManifest("c2VjcmV0"), nil)
	f.ops.dry.Info.Notes = "Thanks for installing"
	rr := f.installPreview(t, InstallRequest{})
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	if strings.Contains(rr.Body.String(), "c2VjcmV0") {
		t.Errorf("response leaks Secret data: %s", rr.Body)
	}
	var resp struct{ Data InstallPreview }
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if p := resp.Data; !strings.Contains(p.Manifest, "masked, sha256:") || p.Notes != "Thanks for installing" || p.ChartDigest != testDigest("2") {
		t.Errorf("preview = %+v", p)
	}
}

func TestInstallPreview_ChartRefusalShown(t *testing.T) {
	f := newInstallFixture(t)
	f.ops.dryErr = refusal(t)
	rr := f.installPreview(t, InstallRequest{})
	wantRefusal(t, rr, http.StatusUnprocessableEntity, "chart_refused")
	if !strings.Contains(rr.Body.String(), "remove: old policies") {
		t.Errorf("body = %s", rr.Body)
	}
}

func TestInstallPreview_ShowsHooksMasked(t *testing.T) {
	f := newInstallFixture(t)
	f.ops.dry = mkRelease("a", "web", 1, rcommon.StatusPendingInstall, "2", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: c\n", nil)
	f.ops.dry.Hooks = []*releasev1.Hook{{Path: "web/templates/hook.yaml", Manifest: "apiVersion: v1\nkind: Secret\nmetadata:\n  name: hook-secret\ndata:\n  token: aG9va3NlY3JldA==\n"}}
	rr := f.installPreview(t, InstallRequest{})
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	if strings.Contains(rr.Body.String(), "aG9va3NlY3JldA==") {
		t.Errorf("response leaks hook Secret data: %s", rr.Body)
	}
	var resp struct{ Data InstallPreview }
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if m := resp.Data.Manifest; !strings.Contains(m, "hook-secret") || !strings.Contains(m, "masked, sha256:") || !strings.Contains(m, "name: c") {
		t.Errorf("manifest = %s", m)
	}
}

func TestGetRelease_404CarriesLastWrite(t *testing.T) {
	f := newInstallFixture(t)
	f.ops.upErr = errors.New("SDK-SECRET-TEXT")
	if rr := f.install(t, InstallRequest{}); rr.Code != http.StatusAccepted {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	waitAudit(t, f.au, 2)
	rr := do(t, testUser, "local", "/helm/releases/a/web", f.h.HandleGetRelease, webParams)
	var resp struct {
		Error struct {
			Reason string `json:"reason"`
			Extra  struct {
				LastWrite LastWrite `json:"lastWrite"`
			} `json:"extra"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	lw := resp.Error.Extra.LastWrite
	if rr.Code != http.StatusNotFound || resp.Error.Reason != "release_not_found" || lw.State != writeFailed || lw.Action != "install" ||
		strings.Contains(rr.Body.String(), "SDK-SECRET-TEXT") {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	// Another release with no write keeps the plain 404.
	rr = do(t, testUser, "local", "/helm/releases/a/other", f.h.HandleGetRelease, map[string]string{"namespace": "a", "name": "other"})
	if rr.Code != http.StatusNotFound || strings.Contains(rr.Body.String(), "lastWrite") {
		t.Errorf("other: %d %s", rr.Code, rr.Body)
	}
}

func TestChartVersions_NewestFirstAndCapped(t *testing.T) {
	f := newInstallFixture(t)
	vs := []string{"1.0.0", "1.2.0", "1.1.0"}
	for i := range 300 {
		vs = append(vs, fmt.Sprintf("0.%d.0", i))
	}
	f.h.ah = &versionsAH{versions: vs}
	rr := doReq(t, testUser, "local", http.MethodPost, "/helm/charts/versions", jsonBody(t, map[string]any{"source": ahSource}), f.h.HandleChartVersions, nil)
	var resp struct{ Data struct{ Versions []string } }
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if rr.Code != http.StatusOK || len(resp.Data.Versions) != maxChartVersions || !slices.Equal(resp.Data.Versions[:3], []string{"1.2.0", "1.1.0", "1.0.0"}) {
		t.Errorf("status %d, %d versions, first %v", rr.Code, len(resp.Data.Versions), resp.Data.Versions[:min(3, len(resp.Data.Versions))])
	}
	rr = doReq(t, testUser, "local", http.MethodPost, "/helm/charts/versions", jsonBody(t, map[string]any{"source": ChartSource{Kind: SourceArtifactHub, Ref: "example/web", Chart: "../x"}}), f.h.HandleChartVersions, nil)
	if rr.Code != http.StatusBadRequest {
		t.Errorf("bad chart name: %d", rr.Code)
	}
}

type versionsAH struct {
	stubAH
	versions []string
}

func (v *versionsAH) Package(_ context.Context, ref string) (*AHPackage, error) {
	return &AHPackage{Ref: ref, Versions: v.versions}, nil
}

func TestChartDefaults_ValuesText(t *testing.T) {
	f := newInstallFixture(t)
	raw := "# replicas to run\nreplicas: 1\n"
	f.h.fetchChart = func(_ context.Context, _ *Link, name, version string) (chart.Charter, string, error) {
		ch := testChart(name, version)
		ch.Metadata.Description = "A web server"
		ch.Raw = []*common.File{{Name: "values.yaml", Data: []byte(raw)}}
		return ch, testDigest(version), nil
	}
	rr := doReq(t, testUser, "local", http.MethodPost, "/helm/charts/defaults", jsonBody(t, map[string]any{"source": ahSource, "version": "2"}), f.h.HandleChartDefaults, nil)
	var resp struct{ Data ChartDefaults }
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if d := resp.Data; rr.Code != http.StatusOK || d.Values != raw || d.ChartDigest != testDigest("2") || d.Description != "A web server" || d.Home != "https://example.com/web-chart" {
		t.Errorf("status %d: %+v", rr.Code, d)
	}

	f.h.fetchChart = func(_ context.Context, _ *Link, name, version string) (chart.Charter, string, error) {
		ch := testChart(name, version)
		ch.Raw = []*common.File{{Name: "values.yaml", Data: []byte(strings.Repeat("#", maxValuesBytes+1))}}
		return ch, testDigest(version), nil
	}
	rr = doReq(t, testUser, "local", http.MethodPost, "/helm/charts/defaults", jsonBody(t, map[string]any{"source": ahSource, "version": "2"}), f.h.HandleChartDefaults, nil)
	if rr.Code != http.StatusUnprocessableEntity {
		t.Errorf("oversized values: %d", rr.Code)
	}
}

func TestStartWrite_TimeoutTextByKind(t *testing.T) {
	f := newInstallFixture(t)
	for kind, want := range map[string]string{
		"install": "source_timeout", "upgrade": "source_timeout",
		"rollback": "cluster_timeout", "uninstall": "cluster_timeout",
	} {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		rr := httptest.NewRecorder()
		f.h.startWrite(rr, httptest.NewRequest(http.MethodPost, "/", nil).WithContext(ctx), testUser, "local", kind,
			audit.ActionHelmInstall, &ReleaseDetail{}, "", func(context.Context) error { t.Errorf("%s ran", kind); return nil })
		cancel()
		wantRefusal(t, rr, http.StatusGatewayTimeout, want)
	}
}

func TestNewInstall_Settings(t *testing.T) {
	i := (&sdkOps{cfg: action.NewConfiguration(), namespace: "a"}).newInstall("web")
	if i.Namespace != "a" || i.ReleaseName != "web" || !i.ServerSideApply || i.CreateNamespace || i.Replace || i.TakeOwnership {
		t.Errorf("install = %+v", i)
	}
}

func TestInstall_MissingNamespaceRefusedBeforeDownload(t *testing.T) {
	f := newInstallFixture(t)
	fetched := false
	f.h.fetchChart = func(context.Context, *Link, string, string) (chart.Charter, string, error) {
		fetched = true
		return nil, "", errors.New("unreachable")
	}
	wantRefusal(t, f.install(t, InstallRequest{Namespace: "missing"}), http.StatusUnprocessableEntity, "namespace_not_found")
	req := InstallRequest{Namespace: "missing", Name: "web", Source: ahSource, Version: "2"}
	rr := doReq(t, testUser, "local", http.MethodPost, "/helm/install/preview", jsonBody(t, req), f.h.HandleInstallPreview, nil)
	wantRefusal(t, rr, http.StatusUnprocessableEntity, "namespace_not_found")
	if _, msg := errReason(t, rr); msg != "Namespace missing does not exist" {
		t.Errorf("message = %q", msg)
	}
	if fetched || len(f.ops.called()) != 0 {
		t.Errorf("fetched %v, SDK calls %v", fetched, f.ops.called())
	}
}

func TestInstall_NamespaceReadForbiddenProceeds(t *testing.T) {
	f := newInstallFixture(t)
	f.h.clients.(*fakeClients).cs.PrependReactor("get", "namespaces", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "namespaces"}, "a", errors.New("no"))
	})
	if rr := f.install(t, InstallRequest{}); rr.Code != http.StatusAccepted {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	waitAudit(t, f.au, 2)
}

func TestStartWrite_InProgressRefused(t *testing.T) {
	f := newInstallFixture(t)
	release := make(chan struct{})
	d := &ReleaseDetail{ReleaseSummary: ReleaseSummary{Namespace: "a", Name: "web", Revision: 1}}
	start := func(d *ReleaseDetail, fn func(context.Context) error) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		f.h.startWrite(rr, httptest.NewRequest(http.MethodPost, "/", nil), testUser, "local", "upgrade", audit.ActionHelmUpgrade, d, "", fn)
		return rr
	}
	if rr := start(d, func(context.Context) error { <-release; return nil }); rr.Code != http.StatusAccepted {
		t.Fatalf("first: %d %s", rr.Code, rr.Body)
	}
	wantRefusal(t, start(d, func(context.Context) error { t.Error("second write ran"); return nil }), http.StatusConflict, "write_in_progress")
	if lw := f.h.writes.get(ReleaseKey{"local", "a", "web"}); lw == nil || lw.State != writeRunning {
		t.Errorf("lastWrite = %+v, want running", lw)
	}
	if e := f.au.snapshot(); len(e) != 1 {
		t.Errorf("audit = %+v, want only the first start", e)
	}
	other := &ReleaseDetail{ReleaseSummary: ReleaseSummary{Namespace: "a", Name: "db", Revision: 1}}
	if rr := start(other, func(context.Context) error { return nil }); rr.Code != http.StatusAccepted {
		t.Errorf("other release: %d %s", rr.Code, rr.Body)
	}
	close(release)
	waitAudit(t, f.au, 4)
}
