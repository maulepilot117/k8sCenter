package helm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"helm.sh/helm/v4/pkg/chart"
	chartcommon "helm.sh/helm/v4/pkg/chart/common"
	chartv2 "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/engine"
	"helm.sh/helm/v4/pkg/release/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage/driver"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"

	"github.com/kubecenter/kubecenter/internal/audit"
)

type fakeREST struct{}

func (fakeREST) RESTConfigForCluster(context.Context, string, string, []string) (*rest.Config, error) {
	return &rest.Config{Host: "https://cluster.invalid"}, nil
}

// fakeOps stands in for the Helm SDK and records each call.
type fakeOps struct {
	mu     sync.Mutex
	calls  []string
	cur    *releasev1.Release
	dry    *releasev1.Release
	upErr  error
	dryErr error // answers both dry runs
	// currentFn, when set, answers the nth (0-based) current call instead of cur.
	currentFn func(n int) *releasev1.Release
	nCurrent  int
	// byRev, when set, answers a current call for a nonzero revision.
	byRev map[int]*releasev1.Release
}

func (f *fakeOps) record(c string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, c)
}

func (f *fakeOps) called() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *fakeOps) current(_ context.Context, _ string, rev int) (*releasev1.Release, error) {
	f.record("current")
	if r, ok := f.byRev[rev]; ok && rev != 0 {
		return r, nil
	}
	f.mu.Lock()
	n := f.nCurrent
	f.nCurrent++
	f.mu.Unlock()
	if f.currentFn != nil {
		return f.currentFn(n), nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cur == nil {
		return nil, driver.ErrReleaseNotFound
	}
	return f.cur, nil
}

func (f *fakeOps) dryRunUpgrade(context.Context, string, chart.Charter, map[string]any) (*releasev1.Release, error) {
	f.record("dryRunUpgrade")
	return f.dry, f.dryErr
}

func (f *fakeOps) upgrade(ctx context.Context, _ string, _ chart.Charter, _ map[string]any) error {
	f.record("upgrade")
	if err := ctx.Err(); err != nil {
		return err
	}
	return f.upErr
}

func (f *fakeOps) rollback(context.Context, string, int) error {
	f.record("rollback")
	return nil
}

func (f *fakeOps) uninstall(context.Context, string) error {
	f.record("uninstall")
	return f.upErr
}

func testChart(name, version string) *chartv2.Chart {
	return &chartv2.Chart{
		Metadata: &chartv2.Metadata{
			APIVersion: "v2", Name: name, Version: version, Home: "https://example.com/" + name,
			Annotations: map[string]string{"artifacthub.io/changes": "- kind: fixed\n  description: a bug\n"},
		},
		Values: map[string]any{"replicas": 1, "image": "web:2"},
	}
}

type upgradeFixture struct {
	h   *Handler
	fs  *fakeStore
	ops *fakeOps
	au  *fakeAudit
}

// upgradeFixture serves rels from the fake clientset, links a/web to a
// repository on the local cluster and remote-1, and fakes the SDK and chart
// download.
func newUpgradeFixture(t *testing.T, rels ...*releasev1.Release) *upgradeFixture {
	t.Helper()
	cs := fake.NewClientset()
	store(t, cs, rels...)
	return newUpgradeFixtureCS(t, cs)
}

func newUpgradeFixtureCS(t *testing.T, cs *fake.Clientset) *upgradeFixture {
	t.Helper()
	h, fs := trackedHandler(t, cs)
	for _, cid := range []string{"local", "remote-1"} {
		k := fkey(cid, "a", "web")
		fs.snaps[k] = ReleaseSummary{Namespace: "a", Name: "web"}
		fs.links[k] = &Link{Kind: SourceRepo, Ref: "https://charts.example.com", Chart: "web-chart"}
	}
	cur := mkRelease("a", "web", 1, common.StatusDeployed, "1", secretManifest("b2xk"), map[string]any{"replicas": 3})
	cur.Chart.Values = map[string]any{"replicas": 1, "image": "web:1"}
	ops := &fakeOps{cur: cur, dry: mkRelease("a", "web", 2, common.StatusPendingUpgrade, "2", secretManifest("c2VjcmV0"), nil)}
	au := &fakeAudit{}
	h.audit = au
	h.SetRESTConfigs(fakeREST{})
	h.SetAccessChecker(allowAll{})
	h.newOps = func(*rest.Config, string) (releaseOps, error) { return ops, nil }
	h.fetchChart = func(_ context.Context, _ *Link, name, version string) (chart.Charter, string, error) {
		return testChart(name, version), testDigest(version), nil
	}
	return &upgradeFixture{h, fs, ops, au}
}

func deployedWeb() *releasev1.Release {
	return mkRelease("a", "web", 1, common.StatusDeployed, "1", "", map[string]any{"replicas": 3})
}

func jsonBody(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// apply sends req, with the digest the fixture's source serves for its version
// unless req names one.
func (f *upgradeFixture) apply(t *testing.T, cluster string, req UpgradeRequest) *httptest.ResponseRecorder {
	t.Helper()
	if req.ChartDigest == "" {
		req.ChartDigest = testDigest(req.Version)
	}
	return doReq(t, testUser, cluster, http.MethodPost, "/helm/releases/a/web/upgrade", jsonBody(t, req), f.h.HandleUpgrade, webParams)
}

func (f *upgradeFixture) preview(t *testing.T, cluster string, req UpgradePreviewRequest) *httptest.ResponseRecorder {
	t.Helper()
	return doReq(t, testUser, cluster, http.MethodPost, "/helm/releases/a/web/upgrade/preview", jsonBody(t, req), f.h.HandleUpgradePreview, webParams)
}

func errReason(t *testing.T, rr *httptest.ResponseRecorder) (string, string) {
	t.Helper()
	var resp struct {
		Error struct {
			Message string `json:"message"`
			Reason  string `json:"reason"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	return resp.Error.Reason, resp.Error.Message
}

func wantRefusal(t *testing.T, rr *httptest.ResponseRecorder, status int, reason string) {
	t.Helper()
	if got, _ := errReason(t, rr); rr.Code != status || got != reason {
		t.Fatalf("got %d %q, want %d %q: %s", rr.Code, got, status, reason, rr.Body)
	}
}

func TestUpgradeApply_ReleaseChanged(t *testing.T) {
	f := newUpgradeFixture(t,
		mkRelease("a", "web", 1, common.StatusSuperseded, "1", "", nil),
		mkRelease("a", "web", 2, common.StatusDeployed, "1", "", nil))
	wantRefusal(t, f.apply(t, "local", UpgradeRequest{Version: "2", ExpectRevision: 1}), http.StatusConflict, "release_changed")
	if c := f.ops.called(); len(c) != 0 {
		t.Errorf("SDK calls = %v, want none", c)
	}
}

func TestUpgradeApply_Busy(t *testing.T) {
	f := newUpgradeFixture(t,
		mkRelease("a", "web", 1, common.StatusDeployed, "1", "", nil),
		mkRelease("a", "web", 2, common.StatusPendingUpgrade, "2", "", nil))
	wantRefusal(t, f.apply(t, "local", UpgradeRequest{Version: "2", ExpectRevision: 2}), http.StatusConflict, "release_busy")
	wantRefusal(t, f.preview(t, "local", UpgradePreviewRequest{Version: "2"}), http.StatusConflict, "release_busy")
	if c := f.ops.called(); len(c) != 0 {
		t.Errorf("SDK calls = %v, want none", c)
	}
}

func TestUpgradePreview_UnreadableRefusedBeforeSDK(t *testing.T) {
	cs := fake.NewClientset(gzipBombSecret(t, "a", "web", 2))
	store(t, cs, mkRelease("a", "web", 1, common.StatusSuperseded, "1", "", nil))
	f := newUpgradeFixtureCS(t, cs)
	opsBuilt := false
	f.h.newOps = func(*rest.Config, string) (releaseOps, error) { opsBuilt = true; return f.ops, nil }
	wantRefusal(t, f.preview(t, "local", UpgradePreviewRequest{Version: "2"}), http.StatusUnprocessableEntity, "release_unreadable")
	if c := f.ops.called(); len(c) != 0 || opsBuilt {
		t.Errorf("SDK calls = %v (config built %v), want none", c, opsBuilt)
	}
}

func TestUpgradeApply_ReadOnly(t *testing.T) {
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
	wantRefusal(t, f.apply(t, "local", UpgradeRequest{Version: "2", ExpectRevision: 1}), http.StatusConflict, "release_read_only")
	if c := f.ops.called(); len(c) != 0 {
		t.Errorf("flux: SDK calls = %v, want none", c)
	}

	f = newUpgradeFixture(t, deployedWeb())
	f.h.SetSelfRelease("web", "a")
	wantRefusal(t, f.apply(t, "local", UpgradeRequest{Version: "2", ExpectRevision: 1}), http.StatusConflict, "release_read_only")
	if c := f.ops.called(); len(c) != 0 {
		t.Errorf("self: SDK calls = %v, want none", c)
	}
	rr := do(t, testUser, "local", "/helm/releases/a/web", f.h.HandleGetRelease, webParams)
	var got struct{ Data ReleaseDetail }
	_ = json.Unmarshal(rr.Body.Bytes(), &got)
	if got.Data.ManagedBy == nil || got.Data.ManagedBy.Tool != "k8scenter" {
		t.Errorf("self release detail managedBy = %+v", got.Data.ManagedBy)
	}

	// The same name on a remote cluster is another release.
	if rr := f.apply(t, "remote-1", UpgradeRequest{Version: "2", ExpectRevision: 1}); rr.Code != http.StatusAccepted {
		t.Fatalf("remote: %d %s", rr.Code, rr.Body)
	}
}

func TestUpgrade_ValuesRejected(t *testing.T) {
	bomb := "a: &a [x,x,x,x,x,x,x,x,x]\nb: &b [*a,*a,*a,*a,*a,*a,*a,*a,*a]\nc: &c [*b,*b,*b,*b,*b,*b,*b,*b,*b]\nd: &d [*c,*c,*c,*c,*c,*c,*c,*c,*c]\ne: &e [*d,*d,*d,*d,*d,*d,*d,*d,*d]\nf: &f [*e,*e,*e,*e,*e,*e,*e,*e,*e]\ng: [*f,*f,*f,*f,*f,*f,*f,*f,*f]\n"
	for name, v := range map[string]string{
		"list":      "- a\n- b",
		"too big":   "k: " + strings.Repeat("x", maxValuesBytes-2),
		"bomb":      bomb,
		"long bomb": "a: &a " + strings.Repeat("x", 100<<10) + "\nb: [*a" + strings.Repeat(", *a", 2000) + "]\n",
		"dense":     "a: [0" + strings.Repeat(",0", 200_000) + "]\n",
		"bad tag":   "a: !!python/object:os.system x",
		"not yaml":  "a: [",
	} {
		t.Run(name, func(t *testing.T) {
			f := newUpgradeFixture(t, deployedWeb())
			wantRefusal(t, f.preview(t, "local", UpgradePreviewRequest{Version: "2", Values: &v}), http.StatusBadRequest, "invalid_values")
			wantRefusal(t, f.apply(t, "local", UpgradeRequest{Version: "2", Values: v, ExpectRevision: 1}), http.StatusBadRequest, "invalid_values")
			if c := f.ops.called(); len(c) != 0 {
				t.Errorf("SDK calls = %v, want none", c)
			}
		})
	}
}

func TestParseValues_Accepts(t *testing.T) {
	for _, raw := range []string{"", "  \n", "# only a comment\n", "null"} {
		if v, err := parseValues(raw); err != nil || v == nil || len(v) != 0 {
			t.Errorf("%q: %v %v, want an empty mapping", raw, v, err)
		}
	}
	if v, err := parseValues("replicas: 2\nimage:\n  tag: v2\n"); err != nil || v["replicas"] != float64(2) {
		t.Errorf("mapping: %v %v", v, err)
	}
}

func TestUpgradePreview_MasksAndAudits(t *testing.T) {
	f := newUpgradeFixture(t, deployedWeb())
	rr := f.preview(t, "local", UpgradePreviewRequest{Version: "2"})
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	body := rr.Body.String()
	if strings.Contains(body, "c2VjcmV0") || strings.Contains(body, "b2xk") {
		t.Errorf("response leaks Secret data: %s", body)
	}
	var resp struct{ Data UpgradePreview }
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	p := resp.Data
	if p.FromVersion != "1" || p.ToVersion != "2" || p.Revision != 1 || p.Home != "https://example.com/web-chart" ||
		!strings.Contains(p.Changelog, "a bug") || !strings.Contains(p.Values, "replicas: 3") ||
		!strings.Contains(p.ValuesDiff, "+image: web:2") || !strings.Contains(p.ManifestDiff, "masked, sha256:") {
		t.Errorf("preview = %+v", p)
	}
	if c := f.ops.called(); !slices.Equal(c, []string{"current", "dryRunUpgrade"}) {
		t.Errorf("SDK calls = %v", c)
	}
	e := f.au.snapshot()
	if len(e) != 1 || e[0].Action != audit.ActionHelmValuesReveal || e[0].ResourceName != "web" || e[0].Result != audit.ResultSuccess {
		t.Errorf("audit = %+v", e)
	}
}

// refusal is what Helm's own engine reports for a chart whose template calls fail.
func refusal(t *testing.T) error {
	t.Helper()
	ch := testChart("web-chart", "2")
	ch.Templates = []*chartcommon.File{{Name: "templates/check.yaml", Data: []byte(`{{ fail "\nremove: old policies\n" }}`)}}
	_, err := engine.Render(ch, chartcommon.Values{"Values": map[string]any{}})
	if err == nil {
		t.Fatal("the chart rendered")
	}
	return err
}

func TestUpgradePreview_ChartRefusalShown(t *testing.T) {
	f := newUpgradeFixture(t, deployedWeb())
	f.ops.dryErr = refusal(t)
	rr := f.preview(t, "local", UpgradePreviewRequest{Version: "2"})
	wantRefusal(t, rr, http.StatusUnprocessableEntity, "chart_refused")
	if _, msg := errReason(t, rr); msg != "The chart refused these values or this cluster: remove: old policies" {
		t.Errorf("message = %q", msg)
	}
	// The current values come along, so they can be edited and tried again.
	var resp struct {
		Error struct{ Extra struct{ Values string } }
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil || resp.Error.Extra.Values != "replicas: 3\n" {
		t.Errorf("values = %q, %v", resp.Error.Extra.Values, err)
	}
	if e := f.au.snapshot(); len(e) != 1 || e[0].Action != audit.ActionHelmValuesReveal {
		t.Errorf("audit = %+v", e)
	}
}

func TestUpgradePreview_OtherSDKErrorStaysFixedText(t *testing.T) {
	f := newUpgradeFixture(t, deployedWeb())
	f.ops.dryErr = errors.New("template: web/x.yaml:1:2: executing at <.Values.password>: internal detail")
	rr := f.preview(t, "local", UpgradePreviewRequest{Version: "2"})
	if _, msg := errReason(t, rr); rr.Code != http.StatusInternalServerError || msg != "Upgrade preview failed" {
		t.Errorf("got %d: %s", rr.Code, rr.Body)
	}
}

// A chart can quote a secret value in its refusal: the log says where the
// chart refused, never what it wrote.
func TestChartRefusal_TextNotLogged(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	check := func(what string) {
		t.Helper()
		if out := buf.String(); strings.Contains(out, "old policies") || !strings.Contains(out, "templates/check.yaml:1") {
			t.Errorf("%s logged %s", what, out)
		}
		buf.Reset()
	}
	f := newUpgradeFixture(t, deployedWeb())
	f.h.logger, f.ops.dryErr, f.ops.upErr = logger, refusal(t), refusal(t)
	f.preview(t, "local", UpgradePreviewRequest{Version: "2"})
	check("upgrade preview")

	i := newInstallFixture(t)
	i.h.logger, i.ops.dryErr = logger, refusal(t)
	i.installPreview(t, InstallRequest{})
	check("install preview")

	n := len(f.au.snapshot())
	if rr := f.apply(t, "local", UpgradeRequest{Version: "2", ExpectRevision: 1}); rr.Code != http.StatusAccepted {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	waitAudit(t, f.au, n+2) // the outcome is audited after it is logged
	check("upgrade")
	if msg := failureText(f.ops.upErr); msg != "The chart refused to render; preview the change to see why" {
		t.Errorf("failure text = %q", msg)
	}
}

func waitAudit(t *testing.T, au *fakeAudit, n int) []audit.Entry {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		e := au.snapshot()
		if len(e) >= n || time.Now().After(deadline) {
			return e
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestUpgradeApply_AcceptedThenAudited(t *testing.T) {
	f := newUpgradeFixture(t,
		mkRelease("a", "web", 1, common.StatusSuperseded, "1", "", nil),
		mkRelease("a", "web", 2, common.StatusDeployed, "1", "", nil))
	f.ops.cur.Version = 2
	rr := f.apply(t, "local", UpgradeRequest{Version: "2", Values: "replicas: 2", ExpectRevision: 2})
	if rr.Code != http.StatusAccepted {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	var resp struct{ Data WriteAccepted }
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if resp.Data.Revision != 2 {
		t.Errorf("accepted = %s", rr.Body)
	}
	e := waitAudit(t, f.au, 2)
	if len(e) != 2 || e[0].Action != audit.ActionHelmUpgrade || e[1].Action != audit.ActionHelmUpgrade ||
		e[1].Result != audit.ResultSuccess {
		t.Fatalf("audit = %+v", e)
	}

	f = newUpgradeFixture(t, deployedWeb())
	f.ops.upErr = errors.New("SDK-SECRET-TEXT: timed out")
	rr = f.apply(t, "local", UpgradeRequest{Version: "2", ExpectRevision: 1})
	if rr.Code != http.StatusAccepted || strings.Contains(rr.Body.String(), "SDK-SECRET-TEXT") {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	e = waitAudit(t, f.au, 2)
	if len(e) != 2 || e[1].Result != audit.ResultFailure || strings.Contains(e[1].Detail, "SDK-SECRET-TEXT") {
		t.Fatalf("failure audit = %+v", e)
	}
}

func TestUpgradeSourceErrors(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		msg    string
	}{
		{errRepoGone, http.StatusUnprocessableEntity, "The linked repository was removed"},
		{fmt.Errorf("x: %w", errChartNotInSource), http.StatusUnprocessableEntity, "The source does not offer this version"},
		{errChartMismatch, http.StatusUnprocessableEntity, "The source served a different chart than requested"},
		{errChartTooLarge, http.StatusUnprocessableEntity, "The chart is too large"},
		{errChartUnreadable, http.StatusUnprocessableEntity, "The chart source returned a chart that could not be used"},
		{fmt.Errorf("%w: HTTP 503", ErrUnreachable), http.StatusBadGateway, "Chart source unreachable"},
	} {
		f := newUpgradeFixture(t, deployedWeb())
		f.h.fetchChart = func(context.Context, *Link, string, string) (chart.Charter, string, error) { return nil, "", tc.err }
		for _, rr := range []*httptest.ResponseRecorder{
			f.preview(t, "local", UpgradePreviewRequest{Version: "2"}),
			f.apply(t, "local", UpgradeRequest{Version: "2", ExpectRevision: 1}),
		} {
			if _, msg := errReason(t, rr); rr.Code != tc.status || msg != tc.msg {
				t.Errorf("%v: got %d %q, want %d %q", tc.err, rr.Code, msg, tc.status, tc.msg)
			}
		}
		if c := f.ops.called(); slices.Contains(c, "upgrade") || slices.Contains(c, "dryRunUpgrade") {
			t.Errorf("%v: SDK calls = %v", tc.err, c)
		}
	}
}

func TestVersions_NoSource(t *testing.T) {
	f := newUpgradeFixture(t, deployedWeb())
	delete(f.fs.links, fkey("local", "a", "web"))
	rr := do(t, testUser, "local", "/helm/releases/a/web/versions", f.h.HandleVersions, webParams)
	wantRefusal(t, rr, http.StatusConflict, "no_source")
}

func TestVersions_LookupFailureIsLogged(t *testing.T) {
	f := newUpgradeFixture(t, deployedWeb())
	var buf bytes.Buffer
	f.h.logger = slog.New(slog.NewTextHandler(&buf, nil))
	allowLoopback(t)
	validateURL = func(context.Context, string) error {
		return &net.DNSError{Err: "server misbehaving", Name: "charts.example.com"}
	}
	rr := do(t, testUser, "local", "/helm/releases/a/web/versions", f.h.HandleVersions, webParams)
	if _, msg := errReason(t, rr); rr.Code != http.StatusBadGateway || msg != msgSourceUnreachable {
		t.Errorf("status %d: %s", rr.Code, rr.Body)
	}
	if !strings.Contains(buf.String(), "server misbehaving") {
		t.Errorf("log = %q", buf.String())
	}
}

func TestNewestFirst(t *testing.T) {
	in := []string{"1.0.0", "2.0.0-rc.1", "v1.10.0", "not-semver", "1.2.0"}
	if got := newestFirst("1.0.0", in); !slices.Equal(got, []string{"v1.10.0", "1.2.0", "1.0.0"}) {
		t.Errorf("stable deployed: %v", got)
	}
	if got := newestFirst("1.0.0-beta.1", in); !slices.Equal(got, []string{"2.0.0-rc.1", "v1.10.0", "1.2.0", "1.0.0"}) {
		t.Errorf("prerelease deployed: %v", got)
	}
}

func TestUpgrade_EmptyKubernetesUserRefused(t *testing.T) {
	f := newUpgradeFixture(t, deployedWeb())
	u := *testUser
	u.KubernetesUsername = ""
	rr := doReq(t, &u, "local", http.MethodPost, "/x", jsonBody(t, UpgradePreviewRequest{Version: "2"}), f.h.HandleUpgradePreview, webParams)
	if rr.Code != http.StatusForbidden || len(f.ops.called()) != 0 {
		t.Fatalf("status %d, calls %v", rr.Code, f.ops.called())
	}
}

func TestUpgrade_UnscannableManifestUnreadable(t *testing.T) {
	f := newUpgradeFixture(t, mkRelease("a", "web", 1, common.StatusDeployed, "1", "kind: [unclosed", nil))
	wantRefusal(t, f.preview(t, "local", UpgradePreviewRequest{Version: "2"}), http.StatusUnprocessableEntity, "release_unreadable")
	wantRefusal(t, f.apply(t, "local", UpgradeRequest{Version: "2", ExpectRevision: 1}), http.StatusUnprocessableEntity, "release_unreadable")
	if c := f.ops.called(); len(c) != 0 {
		t.Errorf("SDK calls = %v, want none", c)
	}
}

func TestUpgradePreview_RevisionIsTheOneDiffed(t *testing.T) {
	f := newUpgradeFixture(t, deployedWeb())
	f.ops.cur.Version = 3 // the SDK read a newer revision than the bounded read
	rr := f.preview(t, "local", UpgradePreviewRequest{Version: "2"})
	var resp struct{ Data UpgradePreview }
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if rr.Code != http.StatusOK || resp.Data.Revision != 3 || !strings.Contains(resp.Data.ValuesDiff, "revision 3") {
		t.Errorf("status %d, preview = %+v", rr.Code, resp.Data)
	}
}

func TestUpgradeApply_ReleaseChangedDuringDownload(t *testing.T) {
	f := newUpgradeFixture(t, deployedWeb())
	fetch := f.h.fetchChart
	f.h.fetchChart = func(ctx context.Context, l *Link, name, version string) (chart.Charter, string, error) {
		f.ops.mu.Lock()
		f.ops.cur.Version = 2 // another upgrade completed meanwhile
		f.ops.mu.Unlock()
		return fetch(ctx, l, name, version)
	}
	wantRefusal(t, f.apply(t, "local", UpgradeRequest{Version: "2", ExpectRevision: 1}), http.StatusConflict, "release_changed")
	if c := f.ops.called(); slices.Contains(c, "upgrade") {
		t.Errorf("SDK calls = %v", c)
	}

	f = newUpgradeFixture(t, deployedWeb())
	f.ops.cur.Info.Status = common.StatusPendingRollback
	wantRefusal(t, f.apply(t, "local", UpgradeRequest{Version: "2", ExpectRevision: 1}), http.StatusConflict, "release_busy")
}

func TestUpgradeApply_ReleaseChangedAfterAccept(t *testing.T) {
	f := newUpgradeFixture(t, deployedWeb())
	f.ops.currentFn = func(n int) *releasev1.Release {
		r := *f.ops.cur
		r.Version = 1 + n // the second read, in the background, sees revision 2
		return &r
	}
	if rr := f.apply(t, "local", UpgradeRequest{Version: "2", ExpectRevision: 1}); rr.Code != http.StatusAccepted {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	e := waitAudit(t, f.au, 2)
	if len(e) != 2 || e[1].Result != audit.ResultFailure {
		t.Fatalf("audit = %+v", e)
	}
	if c := f.ops.called(); slices.Contains(c, "upgrade") {
		t.Errorf("SDK calls = %v, want no upgrade", c)
	}
}

func TestDownloadChart_FullSlotsAnswer503WhenTheBudgetEnds(t *testing.T) {
	for range cap(chartSlots) {
		chartSlots <- struct{}{}
	}
	defer func() {
		for range cap(chartSlots) {
			<-chartSlots
		}
	}()
	f := newUpgradeFixture(t, deployedWeb())
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	rr := httptest.NewRecorder()
	if _, _, ok := f.h.downloadChart(rr, ctx, &Link{Kind: SourceRepo}, "web-chart", "2"); ok {
		t.Fatal("download went ahead with every slot taken")
	}
	wantRefusal(t, rr, http.StatusServiceUnavailable, "chart_slots_busy")
}
