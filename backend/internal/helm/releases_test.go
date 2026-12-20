package helm

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	chartv2 "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/release/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage/driver"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const twoObjectManifest = `---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  namespace: a
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: web-reader
`

func mkRelease(ns, name string, rev int, status common.Status, chartVersion, manifest string, config map[string]any) *releasev1.Release {
	t := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(rev) * time.Hour)
	return &releasev1.Release{
		Name:      name,
		Namespace: ns,
		Version:   rev,
		Info: &releasev1.Info{
			FirstDeployed: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
			LastDeployed:  t,
			Status:        status,
			Description:   fmt.Sprintf("rev %d", rev),
		},
		Chart: &chartv2.Chart{Metadata: &chartv2.Metadata{
			Name: name + "-chart", Version: chartVersion, AppVersion: "app-" + chartVersion,
		}},
		Config:   config,
		Manifest: manifest,
	}
}

// store writes releases the way Helm does, so tests exercise Helm's real encoding.
func store(t *testing.T, cs *fake.Clientset, rels ...*releasev1.Release) {
	t.Helper()
	for _, r := range rels {
		d := driver.NewSecrets(cs.CoreV1().Secrets(r.Namespace))
		if err := d.Create(fmt.Sprintf("sh.helm.release.v1.%s.v%d", r.Name, r.Version), r); err != nil {
			t.Fatalf("create %s/%s v%d: %v", r.Namespace, r.Name, r.Version, err)
		}
	}
}

func TestListReleases_LatestRevisionOnly(t *testing.T) {
	cs := fake.NewClientset()
	store(t, cs,
		mkRelease("a", "web", 1, common.StatusSuperseded, "1.0.0", "", nil),
		mkRelease("a", "web", 2, common.StatusDeployed, "1.1.0", "", nil),
	)
	got, err := ListReleases(context.Background(), cs.CoreV1(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d releases, want 1: %+v", len(got), got)
	}
	r := got[0]
	if r.Revision != 2 || r.ChartVersion != "1.1.0" || r.Status != "deployed" || r.Chart != "web-chart" || r.AppVersion != "app-1.1.0" {
		t.Errorf("unexpected summary %+v", r)
	}
}

func TestListReleases_HidesUninstalled(t *testing.T) {
	cs := fake.NewClientset()
	store(t, cs,
		mkRelease("a", "old", 1, common.StatusUninstalled, "1.0.0", "", nil),
		mkRelease("a", "live", 1, common.StatusDeployed, "1.0.0", "", nil),
	)
	got, err := ListReleases(context.Background(), cs.CoreV1(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Name != "live" {
		t.Fatalf("got %+v, want only live", got)
	}
}

func TestListReleases_AllNamespacesSorted(t *testing.T) {
	cs := fake.NewClientset()
	store(t, cs,
		mkRelease("b", "x", 1, common.StatusDeployed, "1", "", nil),
		mkRelease("a", "z", 1, common.StatusDeployed, "1", "", nil),
		mkRelease("a", "y", 1, common.StatusDeployed, "1", "", nil),
	)
	names := func(rs []ReleaseSummary) string {
		var s []string
		for _, r := range rs {
			s = append(s, r.Namespace+"/"+r.Name)
		}
		return strings.Join(s, ",")
	}
	all, err := ListReleases(context.Background(), cs.CoreV1(), "")
	if err != nil {
		t.Fatal(err)
	}
	if got := names(all); got != "a/y,a/z,b/x" {
		t.Errorf("all namespaces = %s", got)
	}
	inA, err := ListReleases(context.Background(), cs.CoreV1(), "a")
	if err != nil {
		t.Fatal(err)
	}
	if got := names(inA); got != "a/y,a/z" {
		t.Errorf("namespace a = %s", got)
	}
}

func TestListReleases_ApplyMethodDefault(t *testing.T) {
	cs := fake.NewClientset()
	csa := mkRelease("a", "csa", 1, common.StatusDeployed, "1", "", nil)
	ssa := mkRelease("a", "ssa", 1, common.StatusDeployed, "1", "", nil)
	ssa.ApplyMethod = "ssa"
	store(t, cs, csa, ssa)
	got, err := ListReleases(context.Background(), cs.CoreV1(), "a")
	if err != nil {
		t.Fatal(err)
	}
	if got[0].ApplyMethod != "csa" || got[1].ApplyMethod != "ssa" {
		t.Errorf("apply methods = %q, %q", got[0].ApplyMethod, got[1].ApplyMethod)
	}
}

func TestGetRelease_HistoryAndResources(t *testing.T) {
	cs := fake.NewClientset()
	store(t, cs,
		mkRelease("a", "web", 1, common.StatusSuperseded, "1.0.0", twoObjectManifest, nil),
		mkRelease("a", "web", 2, common.StatusSuperseded, "1.1.0", twoObjectManifest, nil),
		mkRelease("a", "web", 3, common.StatusDeployed, "1.2.0", twoObjectManifest, nil),
		mkRelease("a", "other", 1, common.StatusDeployed, "9", "", nil),
	)
	d, err := GetRelease(context.Background(), cs.CoreV1(), "a", "web")
	if err != nil {
		t.Fatal(err)
	}
	var revs []int
	for _, h := range d.History {
		revs = append(revs, h.Revision)
	}
	if fmt.Sprint(revs) != "[3 2 1]" {
		t.Errorf("history revisions = %v", revs)
	}
	if d.Revision != 3 || d.ChartVersion != "1.2.0" || d.Description != "rev 3" {
		t.Errorf("summary = %+v", d.ReleaseSummary)
	}
	want := []ResourceRef{
		{APIVersion: "apps/v1", Kind: "Deployment", Namespace: "a", Name: "web"},
		{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "ClusterRole", Name: "web-reader"},
	}
	if fmt.Sprint(d.Resources) != fmt.Sprint(want) {
		t.Errorf("resources = %+v, want %+v", d.Resources, want)
	}
	if d.ResourcesError != "" {
		t.Errorf("unexpected resources error %q", d.ResourcesError)
	}
}

func TestGetRelease_NotFound(t *testing.T) {
	cs := fake.NewClientset()
	store(t, cs, mkRelease("a", "web", 1, common.StatusDeployed, "1", "", nil))
	_, err := GetRelease(context.Background(), cs.CoreV1(), "a", "nope")
	if !errors.Is(err, ErrReleaseNotFound) {
		t.Fatalf("err = %v, want ErrReleaseNotFound", err)
	}
}

func TestGetRelease_NoValuesOrManifestText(t *testing.T) {
	manifest := `---
apiVersion: v1
kind: Secret
metadata:
  name: creds
  namespace: a
data:
  token: c2VjcmV0LXNlbnRpbmVs
`
	cs := fake.NewClientset()
	store(t, cs, mkRelease("a", "web", 1, common.StatusDeployed, "1", manifest, map[string]any{"password": "hunter2-sentinel"}))

	d, err := GetRelease(context.Background(), cs.CoreV1(), "a", "web")
	if err != nil {
		t.Fatal(err)
	}
	list, err := ListReleases(context.Background(), cs.CoreV1(), "")
	if err != nil {
		t.Fatal(err)
	}
	for label, v := range map[string]any{"detail": d, "list": list} {
		b, _ := json.Marshal(v)
		for _, secret := range []string{"hunter2-sentinel", "c2VjcmV0LXNlbnRpbmVs"} {
			if strings.Contains(string(b), secret) {
				t.Errorf("%s JSON leaks %q: %s", label, secret, b)
			}
		}
	}
	if len(d.Resources) != 1 || d.Resources[0].Kind != "Secret" {
		t.Errorf("resources = %+v", d.Resources)
	}
}

func TestGetRelease_BadManifest(t *testing.T) {
	cs := fake.NewClientset()
	store(t, cs, mkRelease("a", "web", 1, common.StatusDeployed, "1", "kind: [unclosed", nil))
	d, err := GetRelease(context.Background(), cs.CoreV1(), "a", "web")
	if err != nil {
		t.Fatal(err)
	}
	if d.Resources == nil || len(d.Resources) != 0 {
		t.Errorf("resources = %#v, want empty non-nil", d.Resources)
	}
	if d.ResourcesError != "the release manifest could not be parsed" {
		t.Errorf("resourcesError = %q", d.ResourcesError)
	}
	if len(d.History) != 1 {
		t.Errorf("history = %+v", d.History)
	}
}

func TestGetRelease_EmptyManifest(t *testing.T) {
	cs := fake.NewClientset()
	store(t, cs, mkRelease("a", "hooks-only", 1, common.StatusDeployed, "1", "", nil))
	d, err := GetRelease(context.Background(), cs.CoreV1(), "a", "hooks-only")
	if err != nil {
		t.Fatal(err)
	}
	if d.Resources == nil || len(d.Resources) != 0 || d.ResourcesError != "" {
		t.Errorf("resources = %#v, err = %q; want empty, no error", d.Resources, d.ResourcesError)
	}
}

// listSelectors returns the label selectors of every Secret list the fake saw.
func listSelectors(cs *fake.Clientset) []string {
	var out []string
	for _, a := range cs.Actions() {
		if la, ok := a.(k8stesting.ListAction); ok && a.GetResource().Resource == "secrets" {
			out = append(out, la.GetListRestrictions().Labels.String())
		}
	}
	return out
}

// gzipBombSecret is a release Secret, labelled as Helm labels them, whose
// payload inflates past maxDecodedRelease.
func gzipBombSecret(t *testing.T, ns, name string, rev int) *corev1.Secret {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(bytes.Repeat([]byte{' '}, maxDecodedRelease+1024)); err != nil {
		t.Fatal(err)
	}
	_ = zw.Close()
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("sh.helm.release.v1.%s.v%d", name, rev),
			Namespace: ns,
			Labels:    map[string]string{"owner": "helm", "name": name, "status": "deployed", "version": strconv.Itoa(rev)},
		},
		Type: "helm.sh/release.v1",
		Data: map[string][]byte{"release": []byte(base64.StdEncoding.EncodeToString(buf.Bytes()))},
	}
}

func TestListReleases_SkipsSupersededRevisions(t *testing.T) {
	cs := fake.NewClientset()
	store(t, cs, mkRelease("a", "web", 1, common.StatusDeployed, "1", "", nil))
	cs.ClearActions()
	if _, err := ListReleases(context.Background(), cs.CoreV1(), ""); err != nil {
		t.Fatal(err)
	}
	sels := listSelectors(cs)
	if len(sels) != 1 || !strings.Contains(sels[0], "status!=superseded") || !strings.Contains(sels[0], "owner=helm") {
		t.Errorf("list selectors = %v, want one owner=helm,status!=superseded list", sels)
	}
}

func TestListReleases_OversizeReleaseListedFromLabels(t *testing.T) {
	cs := fake.NewClientset(gzipBombSecret(t, "a", "big", 3))
	got, err := ListReleases(context.Background(), cs.CoreV1(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("got %+v, want the oversize release listed", got)
	}
	r := got[0]
	if r.Name != "big" || r.Namespace != "a" || r.Revision != 3 || r.Status != "deployed" || r.Chart != "" {
		t.Errorf("summary = %+v", r)
	}
}

func TestGetRelease_QueriesOnlyThatRelease(t *testing.T) {
	cs := fake.NewClientset()
	store(t, cs, mkRelease("a", "web", 1, common.StatusDeployed, "1", "", nil))
	cs.ClearActions()
	if _, err := GetRelease(context.Background(), cs.CoreV1(), "a", "web"); err != nil {
		t.Fatal(err)
	}
	sels := listSelectors(cs)
	if len(sels) != 1 || !strings.Contains(sels[0], "name=web") || !strings.Contains(sels[0], "owner=helm") {
		t.Errorf("list selectors = %v, want one owner=helm,name=web list", sels)
	}
}

func TestGetRelease_OversizeRevision(t *testing.T) {
	cs := fake.NewClientset(gzipBombSecret(t, "a", "big", 2))
	store(t, cs, mkRelease("a", "big", 1, common.StatusSuperseded, "1", "", nil))
	d, err := GetRelease(context.Background(), cs.CoreV1(), "a", "big")
	if err != nil {
		t.Fatal(err)
	}
	if d.Revision != 2 || d.ResourcesError == "" || len(d.History) != 2 || d.History[1].ChartVersion != "1" {
		t.Errorf("detail = %+v", d)
	}
}
