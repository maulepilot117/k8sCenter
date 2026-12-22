package helm

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"helm.sh/helm/v4/pkg/release/common"
	"k8s.io/client-go/kubernetes/fake"
)

func secretManifest(pw string) string {
	return "apiVersion: v1\nkind: Secret\nmetadata:\n  name: s\ndata:\n  password: " + pw + "\n---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: c\ndata:\n  key: visible\n"
}

func TestMaskSecrets_HidesValuesShowsChange(t *testing.T) {
	a, b := maskSecrets(secretManifest("a")), maskSecrets(secretManifest("b"))
	for _, out := range []string{a, b} {
		if strings.Contains(out, "password: a") || strings.Contains(out, "password: b") {
			t.Errorf("value leaked:\n%s", out)
		}
		if !strings.Contains(out, "key: visible") {
			t.Errorf("ConfigMap data changed:\n%s", out)
		}
	}
	if a == b {
		t.Error("digests of different values are equal")
	}
	if !strings.Contains(a, "(masked, sha256:") {
		t.Errorf("no placeholder:\n%s", a)
	}
}

func TestMaskSecrets_StringDataAndOrder(t *testing.T) {
	m := "kind: ConfigMap\nmetadata:\n  name: first\n---\nkind: Secret\nstringData:\n  k: topsecret\n"
	out := maskSecrets(m)
	if strings.Contains(out, "topsecret") || strings.Index(out, "first") > strings.Index(out, "stringData") {
		t.Errorf("out:\n%s", out)
	}
}

func TestMaskSecrets_UnparsableDocument(t *testing.T) {
	out := maskSecrets("kind: Secret\ndata: [unclosed\n  password: hunter2\n")
	if !strings.Contains(out, "# document 1 could not be shown") || strings.Contains(out, "hunter2") {
		t.Errorf("out:\n%s", out)
	}
}

func TestUnifiedDiff_Truncates(t *testing.T) {
	from := strings.Repeat("old line of text\n", 200000)
	to := strings.Repeat("new line of text\n", 200000)
	d, trunc := unifiedDiff(from, to, "a", "b")
	if !trunc || len(d) > 1<<20 {
		t.Errorf("truncated=%v len=%d", trunc, len(d))
	}
	if d, trunc := unifiedDiff("x\n", "y\n", "a", "b"); trunc || !strings.Contains(d, "-x") || !strings.Contains(d, "+y") {
		t.Errorf("small diff = %q (%v)", d, trunc)
	}
}

func managedManifest(meta string) string {
	return "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web\n" + meta
}

func TestGetRelease_ManagedBy(t *testing.T) {
	cases := []struct {
		name string
		meta string
		want *ManagedBy
	}{
		{"flux", "  labels:\n    helm.toolkit.fluxcd.io/name: web\n    helm.toolkit.fluxcd.io/namespace: flux-system\n", &ManagedBy{Tool: "flux", Namespace: "flux-system", Name: "web"}},
		{"argo tracking id", "  annotations:\n    argocd.argoproj.io/tracking-id: apps_web:apps/Deployment:a/web\n", &ManagedBy{Tool: "argocd", Namespace: "apps", Name: "web"}},
		{"argo tracking id without namespace", "  annotations:\n    argocd.argoproj.io/tracking-id: web:apps/Deployment:a/web\n", &ManagedBy{Tool: "argocd", Name: "web"}},
		{"argo instance label", "  labels:\n    argocd.argoproj.io/instance: web\n", &ManagedBy{Tool: "argocd", Name: "web"}},
		{"none", "", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cs := fake.NewClientset()
			store(t, cs, mkRelease("a", "web", 1, common.StatusDeployed, "1", managedManifest(c.meta), nil))
			d, err := GetRelease(context.Background(), cs.CoreV1(), "a", "web")
			if err != nil {
				t.Fatal(err)
			}
			if (d.ManagedBy == nil) != (c.want == nil) || (c.want != nil && *d.ManagedBy != *c.want) {
				t.Errorf("ManagedBy = %+v, want %+v", d.ManagedBy, c.want)
			}
		})
	}
}

func TestGetRelease_CountsUnreadableRevisions(t *testing.T) {
	cs := fake.NewClientset(gzipBombSecret(t, "a", "big", 2))
	store(t, cs, mkRelease("a", "big", 1, common.StatusSuperseded, "1", "", nil))
	d, err := GetRelease(context.Background(), cs.CoreV1(), "a", "big")
	if err != nil {
		t.Fatal(err)
	}
	if d.UnreadableRevisions != 1 {
		t.Errorf("UnreadableRevisions = %d", d.UnreadableRevisions)
	}
}

func TestMaskSecrets_WrapperKinds(t *testing.T) {
	for _, m := range []string{
		"kind: List\nitems:\n- kind: Secret\n  data:\n    p: hunter2\n  stringData:\n    q: hunter3\n",
		"kind: SecretList\nitems:\n- kind: Secret\n  data:\n    p: hunter2\n  stringData:\n    q: hunter3\n",
		"kind: SecretList\nitems:\n- data:\n    p: hunter2\n- kind: \"\"\n  stringData:\n    q: hunter3\n",
		"kind: List\nitems:\n- kind: SecretList\n  items:\n  - data: {p: hunter2}\n    stringData: {q: hunter3}\n",
	} {
		out := maskSecrets(m)
		if strings.Contains(out, "hunter") || strings.Count(out, "(masked, sha256:") != 2 {
			t.Errorf("out:\n%s", out)
		}
	}
}

func TestMaskSecrets_NonScalarValue(t *testing.T) {
	out := maskSecrets("kind: Secret\ndata:\n  p: {inner: hunter2}\n")
	if strings.Contains(out, "hunter2") {
		t.Errorf("out:\n%s", out)
	}
}

func TestGetRelease_ManagedByKeptWhenScanFails(t *testing.T) {
	m := managedManifest("  labels:\n    helm.toolkit.fluxcd.io/name: web\n") + "---\nkind: [unclosed\n"
	cs := fake.NewClientset()
	store(t, cs, mkRelease("a", "web", 1, common.StatusDeployed, "1", m, nil))
	d, err := GetRelease(context.Background(), cs.CoreV1(), "a", "web")
	if err != nil {
		t.Fatal(err)
	}
	if d.ResourcesError == "" || d.ManagedBy == nil || d.ManagedBy.Tool != "flux" {
		t.Errorf("detail = %+v", d)
	}
}

func TestGetRelease_NonStringMetadataValueKeepsObject(t *testing.T) {
	m := managedManifest("  annotations:\n    foo: 1\n  labels:\n    helm.toolkit.fluxcd.io/name: web\n")
	cs := fake.NewClientset()
	store(t, cs, mkRelease("a", "web", 1, common.StatusDeployed, "1", m, nil))
	d, err := GetRelease(context.Background(), cs.CoreV1(), "a", "web")
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Resources) != 1 || d.ManagedBy == nil || d.ManagedBy.Tool != "flux" {
		t.Errorf("detail = %+v", d)
	}
}

// The release holding these can be planted, and a preview masks its manifest.
func TestMaskSecrets_BoundsBombs(t *testing.T) {
	head, ok := "kind: ConfigMap\nmetadata:\n  name: x\n", "---\nkind: ConfigMap\nmetadata:\n  name: fine\n"
	for name, bomb := range map[string]string{
		"aliases": head + "data: {a: &a " + strings.Repeat("x", 100<<10) + ", b: [*a" + strings.Repeat(", *a", 2000) + "]}\n",
		"dense":   head + "data: [0" + strings.Repeat(",0", 2<<20) + "]\n",
	} {
		var out string
		peak := peakHeap(func() { out = maskSecrets(bomb + ok) })
		if !strings.Contains(out, "document 1 could not be shown") || !strings.Contains(out, "name: fine") || len(out) > 1<<10 {
			t.Errorf("%s: %d bytes out, want the bomb replaced and the next document kept", name, len(out))
		}
		if peak > 100 {
			t.Errorf("%s: peak +%d MiB, want at most 100", name, peak)
		}
	}
}

// A preview and the resource list read the last line whatever its length.
func TestManifest_KeepsTheLastLine(t *testing.T) {
	m := "kind: ConfigMap\nmetadata:\n  name: " + strings.Repeat("x", 4096-len("  name: "))
	if out := maskSecrets(m); !strings.Contains(out, "name: x") {
		t.Errorf("masked manifest lost its last line: %.80q", out)
	}
	if refs, err := resourceRefs(context.Background(), m); err != nil || len(refs) != 1 || refs[0].Name == "" {
		t.Errorf("refs %.80v, err %v; want the name kept", refs, err)
	}
}

// Only the first value of a document is masked, so a second must not be shown.
func TestMaskSecrets_SecondValueInADocument(t *testing.T) {
	secret := `{"kind":"Secret","data":{"p":"hunter2"}}`
	for _, m := range []string{"kind: ConfigMap\n...\nkind: Secret\ndata: {p: hunter2}\n", `{"kind":"ConfigMap"}` + "\n" + secret} {
		if out := maskSecrets(m); strings.Contains(out, "hunter2") {
			t.Errorf("leaked:\n%s", out)
		}
	}
	if out := maskSecrets(""); out != "" {
		t.Errorf("empty manifest gives %q", out)
	}
}

// A marker on an object that is not read must not leave the release writable.
func TestScanManifest_SecondObjectInADocument(t *testing.T) {
	owned := `{"kind":"ConfigMap","metadata":{"labels":{"argocd.argoproj.io/instance":"web"}}}`
	for _, first := range []string{`{"kind":"ConfigMap"}`, "[]", "# Source: a.yaml\n{\"kind\":\"ConfigMap\"}"} {
		if _, managed, err := scanManifest(context.Background(), first+"\n"+owned); managed == nil && err == nil {
			t.Errorf("after %q: neither an owner nor an error", first)
		}
	}
}

// Many lines repeated in another order take a longest-match diff minutes.
func TestUnifiedDiff_RepeatedLines(t *testing.T) {
	var from, to strings.Builder
	for i := range maxDiffLines/2 - 1 {
		fmt.Fprintf(&from, "line %d\n", i*7%101)
		fmt.Fprintf(&to, "line %d\n", i*13%103)
	}
	start := time.Now()
	if d, _ := unifiedDiff(from.String(), to.String(), "a", "b"); !strings.HasPrefix(d, "--- a\n+++ b\n@@ ") {
		t.Errorf("diff starts %.60q", d)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("took %s", took)
	}
}

func TestUnifiedDiff_TooManyLines(t *testing.T) {
	if d, cut := unifiedDiff(strings.Repeat("a\n", maxDiffLines), "b\n", "a", "b"); !cut || d != "# too large to compare\n" {
		t.Errorf("cut %v, %d bytes", cut, len(d))
	}
	if d, cut := unifiedDiff(strings.Repeat("a\n", 100), "b\n", "a", "b"); cut || !strings.Contains(d, "+b") {
		t.Errorf("small diff: cut %v, %q", cut, d)
	}
}

func secretOf(values int) string {
	var b strings.Builder
	b.WriteString("---\nkind: Secret\ndata: {z: b")
	for i := range values - 1 {
		fmt.Fprintf(&b, ", a%d: b", i)
	}
	return b.String() + "}\n"
}

func TestMaskSecrets_ValueLimit(t *testing.T) {
	// The Secret itself counts as one.
	if out := maskSecrets(secretOf(maxMaskedValues - 1)); strings.Count(out, "masked, sha256:") != maxMaskedValues-1 {
		t.Errorf("at the limit: %.80q", out)
	}
	if out := maskSecrets(secretOf(maxMaskedValues)); !strings.HasPrefix(out, "---\n# document 1 could not be shown (sha256:") || strings.Count(out, "\n") != 2 {
		t.Errorf("over the limit: %.80q", out)
	}
}

// A document refused in both versions must not read as "no changes".
func TestMaskSecrets_RefusedDocumentsStillDiffer(t *testing.T) {
	alias := "kind: ConfigMap\ndata: {a: &a " + strings.Repeat("x", 100<<10) + ", b: [*a" + strings.Repeat(", *a", 2000) + "], c: %s}\n"
	for name, v := range map[string][2]string{
		"masked values": {secretOf(maxMaskedValues), strings.Replace(secretOf(maxMaskedValues), "z: b", "z: c", 1)},
		"aliases":       {fmt.Sprintf(alias, "old"), fmt.Sprintf(alias, "new")},
		"bad separator": {"--- x\na: old\n", "--- x\na: new\n"},
		"not YAML":      {"a: [old\n", "a: [new\n"},
	} {
		from, to := maskSecrets(v[0]), maskSecrets(v[1])
		if !strings.Contains(from, "could not be shown") {
			t.Fatalf("%s: not refused: %.80q", name, from)
		}
		if d, _ := unifiedDiff(from, to, "a", "b"); !strings.Contains(d, "+# document 1") {
			t.Errorf("%s: changed document gives diff %q", name, d)
		}
		if d, _ := unifiedDiff(from, maskSecrets(v[0]), "a", "b"); d != "" {
			t.Errorf("%s: unchanged document gives diff %q", name, d)
		}
	}
}

// Placeholders outgrow tiny values. A manifest cut for that must not compare
// as unchanged.
func TestMaskSecrets_StopsAtTheLimit(t *testing.T) {
	out := maskSecrets(strings.Repeat(secretOf(15_000), 40))
	if len(out) <= maxMaskedBytes || len(out) > maxMaskedBytes+(1<<20) {
		t.Errorf("masked to %d bytes, want just past %d", len(out), maxMaskedBytes)
	}
	// Few lines each, so that only the size can refuse it.
	long := strings.Repeat("x", maxMaskedBytes+1)
	if d, cut := unifiedDiff(long, "a\n", "a", "b"); !cut || d != "# too large to compare\n" { // one side is enough
		t.Errorf("cut %v, %.40q; want it reported as not compared", cut, d)
	}
}

// Each document may grow by aliases, but not all of them by the full amount.
func TestMaskSecrets_BoundsAliasesOverAllDocuments(t *testing.T) {
	doc := "a: &a " + strings.Repeat("x", 100<<10) + "\nb: [" + strings.Repeat("*a,", 35) + "*a]\n---\n"
	if out := maskSecrets(doc); strings.Contains(out, "could not be shown") {
		t.Error("one document refused")
	}
	if out := maskSecrets(strings.Repeat(doc, 8)); !strings.Contains(out, "could not be shown") {
		t.Error("eight documents, 28 MiB of aliased text, all accepted")
	}
}
