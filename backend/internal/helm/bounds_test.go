package helm

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"helm.sh/helm/v4/pkg/release/common"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	k8syaml "github.com/kubecenter/kubecenter/internal/yaml"
)

// rawSecret is a release Secret, labelled as Helm labels them, holding
// payload (release JSON) gzipped and base64-encoded as Helm stores it.
func rawSecret(t *testing.T, ns, name string, rev int, payload []byte) *corev1.Secret {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(payload); err != nil {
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

// A small gzip payload can expand into millions of tiny items, each taking
// many times its JSON's memory once built. Decoding must not build them, or
// one Secret OOMs the backend.
func TestDecodeRelease_DoesNotBuildPlantedItems(t *testing.T) {
	const values, sources, maintainers = `"config":{"v":[`, `"chart":{"metadata":{"sources":[`, `"chart":{"metadata":{"maintainers":[`
	for _, tc := range []struct{ what, open, item, end string }{
		{"values", values, `0`, `]}`},
		{"sources", sources, `""`, `]}}`},
		{"sources of the wrong type", sources, `0`, `]}}`},
		{"maintainers", maintainers, `{}`, `]}}`},
	} {
		t.Run(tc.what, func(t *testing.T) {
			var b bytes.Buffer
			b.WriteString(`{"version":1,"info":{"status":"deployed"},` + tc.open + tc.item)
			b.Write(bytes.Repeat([]byte(","+tc.item), 12<<20/(len(tc.item)+1))) // 12 MiB, under the decode cap
			b.WriteString(tc.end + `}`)
			s := rawSecret(t, "a", "web", 1, b.Bytes())

			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			_, err := decodeRelease(context.Background(), s)
			runtime.ReadMemStats(&after)
			if !errors.Is(err, k8syaml.ErrTooManyItems) {
				t.Fatalf("err = %v, want too many items", err)
			}
			if got := after.TotalAlloc - before.TotalAlloc; got > 64<<20 {
				t.Errorf("decode allocated %d MiB, want under 64 MiB", got>>20)
			}
		})
	}
}

// Only items outside strings count: a manifest is one string however long.
func TestDecodeRelease_ItemLimit(t *testing.T) {
	rel := func(items int) []byte {
		// 9 items besides the zeros' commas; \\" and \\\\ must not end the string.
		return []byte(`{"version":1,"info":{"status":"deployed"},"manifest":"\"` + strings.Repeat(",[{:", 100_000) +
			`\\","config":[0` + strings.Repeat(",0", items-11) + `]}`)
	}
	if _, err := decodeRelease(context.Background(), rawSecret(t, "a", "web", 1, rel(k8syaml.MaxItems))); err != nil {
		t.Errorf("at the limit: %v", err)
	}
	if _, err := decodeRelease(context.Background(), rawSecret(t, "a", "web", 1, rel(k8syaml.MaxItems+1))); !errors.Is(err, k8syaml.ErrTooManyItems) {
		t.Errorf("over the limit: err %v", err)
	}
}

func TestDecodeRelease_WaitsForADecodeSlot(t *testing.T) {
	if !decodeSlots.TryAcquire(decodeSlotCount) {
		t.Fatal("decode slots busy")
	}
	defer decodeSlots.Release(decodeSlotCount)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := decodeRelease(ctx, rawSecret(t, "a", "web", 1, []byte(`{"info":{}}`)))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the deadline while every slot is taken", err)
	}
}

func TestListReleases_StopsWhenTheRequestEnds(t *testing.T) {
	cs := fake.NewClientset()
	store(t, cs, mkRelease("a", "web", 1, common.StatusDeployed, "1", "", nil))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ListReleases(ctx, cs.CoreV1(), ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if _, err := GetRelease(ctx, cs.CoreV1(), "a", "web"); !errors.Is(err, context.Canceled) {
		t.Fatalf("GetRelease err = %v, want context.Canceled", err)
	}
}

// pagedSecrets serves the Secrets in src one per page, recording each
// request's Limit.
func pagedSecrets(t *testing.T, src *fake.Clientset) (*fake.Clientset, *[]int64) {
	t.Helper()
	all, err := src.CoreV1().Secrets("").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var limits []int64
	cs := fake.NewClientset()
	cs.PrependReactor("list", "secrets", func(a k8stesting.Action) (bool, k8sruntime.Object, error) {
		opts := a.(k8stesting.ListActionImpl).ListOptions
		limits = append(limits, opts.Limit)
		i := 0
		if opts.Continue != "" {
			i, _ = strconv.Atoi(opts.Continue)
		}
		page := &corev1.SecretList{Items: all.Items[i : i+1]}
		if i+1 < len(all.Items) {
			page.Continue = strconv.Itoa(i + 1)
		}
		return true, page, nil
	})
	return cs, &limits
}

func TestListReleases_PagesTheSecretList(t *testing.T) {
	src := fake.NewClientset()
	store(t, src,
		mkRelease("a", "one", 1, common.StatusDeployed, "1", "", nil),
		mkRelease("a", "two", 1, common.StatusDeployed, "1", "", nil),
		mkRelease("a", "two", 2, common.StatusFailed, "2", "", nil),
	)
	cs, limits := pagedSecrets(t, src)
	got, err := ListReleases(context.Background(), cs.CoreV1(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[1].Name != "two" || got[1].Revision != 2 {
		t.Errorf("releases = %+v", got)
	}
	if fmt.Sprint(*limits) != fmt.Sprintf("[%d %d %d]", listPageSize, listPageSize, listPageSize) {
		t.Errorf("list limits = %v, want three pages of %d", *limits, listPageSize)
	}
}

func TestGetRelease_PagesTheSecretList(t *testing.T) {
	src := fake.NewClientset()
	store(t, src,
		mkRelease("a", "web", 2, common.StatusDeployed, "2", twoObjectManifest, nil),
		mkRelease("a", "web", 1, common.StatusSuperseded, "1", "", nil),
	)
	cs, limits := pagedSecrets(t, src)
	d, err := GetRelease(context.Background(), cs.CoreV1(), "a", "web")
	if err != nil {
		t.Fatal(err)
	}
	if d.Revision != 2 || len(d.History) != 2 || d.History[0].Revision != 2 || len(d.Resources) != 2 {
		t.Errorf("detail = %+v", d)
	}
	if len(*limits) != 2 || (*limits)[0] != listPageSize {
		t.Errorf("list limits = %v", *limits)
	}
}

// The release's coordinates come from the Secret, which the API server
// placed, not from the JSON inside it, which whoever wrote it chose.
func TestReleaseIdentityComesFromTheSecret(t *testing.T) {
	payload := []byte(`{"name":"cilium","namespace":"kube-system","version":1,"info":{"status":"deployed"}}`)
	cs := fake.NewClientset(rawSecret(t, "a", "web", 1, payload))
	list, err := ListReleases(context.Background(), cs.CoreV1(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Namespace != "a" || list[0].Name != "web" {
		t.Errorf("list = %+v, want a/web", list)
	}
	d, err := GetRelease(context.Background(), cs.CoreV1(), "a", "web")
	if err != nil {
		t.Fatal(err)
	}
	if d.Namespace != "a" || d.Name != "web" {
		t.Errorf("detail = %s/%s, want a/web", d.Namespace, d.Name)
	}
}

func manifestOf(n int, extra string) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm-%d\n", i)
	}
	return b.String() + extra
}

func TestResourceRefs_LargeRealCharts(t *testing.T) {
	refs, err := resourceRefs(context.Background(), manifestOf(150, "---\n# only a comment\n---\nnotAnObject: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 150 {
		t.Errorf("got %d refs, want 150 (kind-less documents skipped)", len(refs))
	}
	big := "---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: big\ndata:\n  k: " + strings.Repeat("x", 3<<20) + "\n"
	if refs, err := resourceRefs(context.Background(), big); err != nil || len(refs) != 1 {
		t.Errorf("3 MiB manifest: refs %d, err %v", len(refs), err)
	}
}

// A few KB of gzip can hold a manifest that parses into gigabytes.
func TestResourceRefs_PlantedManifestsStaySmall(t *testing.T) {
	const head = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: c\n"
	alias := "&a " + strings.Repeat("x", 100<<10) + ", b: [*a" + strings.Repeat(", *a", 2000) + "]}\n"
	for name, tc := range map[string]struct {
		manifest string
		err      error
	}{
		"flow items":          {head + "spec: [0" + strings.Repeat(",0", 2<<20) + "]\n", k8syaml.ErrTooManyItems},
		"nested block items":  {head + "spec:\n" + strings.Repeat("- - - - 0\n", 400<<10), k8syaml.ErrTooManyItems},
		"block pairs":         {head + "spec:\n" + strings.Repeat("  a: b\n", 1<<20), k8syaml.ErrTooManyItems},
		"explicit keys":       {head + "spec:\n" + strings.Repeat("  ? a\n", 1<<20), k8syaml.ErrTooManyItems},
		"items before NEL":    {head + "spec:\n" + strings.Repeat("-\u0085", 2<<20) + "\n", k8syaml.ErrTooManyItems},
		"JSON label":          {`{"kind":"C","metadata":{"labels":{"a":[0` + strings.Repeat(",0", 2<<20) + `]}}}`, k8syaml.ErrTooManyItems},
		"aliases":             {head + "spec: {a: " + alias, k8syaml.ErrAliasExpansion},
		"aliases in metadata": {head + "  labels: {a: " + alias, k8syaml.ErrAliasExpansion},
	} {
		t.Run(name, func(t *testing.T) {
			var refs []ResourceRef
			var err error
			peak := peakHeap(func() { refs, err = resourceRefs(context.Background(), tc.manifest) })
			if !errors.Is(err, tc.err) || (err == nil && len(refs) != 1) {
				t.Errorf("%d refs, err %v; want err %v", len(refs), err, tc.err)
			}
			if peak > 100 {
				t.Errorf("peak +%d MiB, want at most 100", peak)
			}
		})
	}
}

func TestResourceRefs_ItemLimitIsPerDocument(t *testing.T) {
	// Each document has 4 more items than its spec: three "key: value" lines and "spec:".
	doc := func(n int) string {
		return "kind: C\nmetadata:\n  name: c\nspec: [" + strings.Repeat("0,", n-5) + "0]\n"
	}
	if refs, err := resourceRefs(context.Background(), doc(k8syaml.MaxItems)+"---\n"+doc(k8syaml.MaxItems)); err != nil || len(refs) != 2 {
		t.Errorf("at the limit: %d refs, err %v; want 2", len(refs), err)
	}
	if _, err := resourceRefs(context.Background(), doc(k8syaml.MaxItems+1)); !errors.Is(err, k8syaml.ErrTooManyItems) {
		t.Errorf("over the limit: err %v", err)
	}
}

func TestGetRelease_TooDenseManifestIsUnreadable(t *testing.T) {
	for name, spec := range map[string]string{
		"items":   "spec: [" + strings.Repeat("0,", k8syaml.MaxItems) + "0]\n",
		"aliases": "a: &a " + strings.Repeat("x", 100<<10) + "\nb: [" + strings.Repeat("*a,", 100) + "*a]\n",
	} {
		cs := fake.NewClientset()
		m := managedManifest("  labels:\n    helm.toolkit.fluxcd.io/name: web\n") + "---\n" + spec
		store(t, cs, mkRelease("a", "web", 1, common.StatusDeployed, "1", m, nil))
		d, err := GetRelease(context.Background(), cs.CoreV1(), "a", "web")
		if err != nil {
			t.Fatal(err)
		}
		if d.ResourcesError != releaseUnreadable || d.ManagedBy == nil {
			t.Errorf("%s: resourcesError %q, managedBy %v; want unreadable, and the owner already seen kept", name, d.ResourcesError, d.ManagedBy)
		}
	}
}

// A manifest anyone planted can scan for seconds: the list must not wait for it,
// and the scan must not outlive its request.
func TestScan_DoesNotBlockOtherReads(t *testing.T) {
	cs := fake.NewClientset()
	store(t, cs, mkRelease("a", "web", 1, common.StatusDeployed, "1", twoObjectManifest, nil))
	if !scanSlots.TryAcquire(scanSlotCount) {
		t.Fatal("scan slots busy")
	}
	defer scanSlots.Release(scanSlotCount)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if list, err := ListReleases(ctx, cs.CoreV1(), ""); err != nil || len(list) != 1 {
		t.Errorf("list during a scan: %d releases, err %v", len(list), err)
	}
	if _, err := GetRelease(ctx, cs.CoreV1(), "a", "web"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("detail during a scan: err %v, want the deadline", err)
	}
	if _, _, err := scanManifest(ctx, twoObjectManifest); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("scan after its request ended: err %v", err)
	}
}

func TestGetRelease_ScansUnderAScanSlot(t *testing.T) {
	cs := fake.NewClientset()
	store(t, cs, mkRelease("a", "web", 1, common.StatusDeployed, "1", manifestOf(4000, ""), nil))
	stop, done := make(chan struct{}), make(chan struct{})
	var free atomic.Bool // a slot was free while a scan ran
	go func() {
		defer close(done)
		buf := make([]byte, 1<<20)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if scanSlots.TryAcquire(scanSlotCount) {
				if bytes.Contains(buf[:runtime.Stack(buf, true)], []byte("helm.scanManifest(")) {
					free.Store(true)
				}
				scanSlots.Release(scanSlotCount)
			}
			time.Sleep(time.Millisecond)
		}
	}()
	_, err := GetRelease(context.Background(), cs.CoreV1(), "a", "web")
	close(stop)
	<-done
	if err != nil || free.Load() {
		t.Errorf("err %v, scanned without a slot %v", err, free.Load())
	}
}

// A scan holds the scan slot, so one that ran on would block every release page.
// The parser reads a merged number again at every merge.
func TestResourceRefs_MergedNumbersDoNotHoldTheScan(t *testing.T) {
	merges := func(digits, n int) string {
		return "m: &m {argocd.argoproj.io/instance: 0." + strings.Repeat("0", digits) + "}\nkind: C\nmetadata:\n  labels: {<<: [*m" + strings.Repeat(",*m", n) + "]}\n---\n"
	}
	for name, manifest := range map[string]string{
		"in one document":    merges(1<<20, 2000),
		"over all documents": strings.Repeat(merges(3000, 1000), 2000), // each within the limit
	} {
		start := time.Now()
		_, err := resourceRefs(context.Background(), manifest)
		if took := time.Since(start); !errors.Is(err, k8syaml.ErrAliasExpansion) || took > 10*time.Second {
			t.Errorf("%s: err %v after %v", name, err, took)
		}
	}
}

func TestResourceRefs_SkipsWhatIsNotAnObject(t *testing.T) {
	refs, err := resourceRefs(context.Background(), "just text\n---\n- kind: List\n---\nkind: C\nmetadata: text\n---\n# comment\n---\n"+
		`{"kind":"C","metadata":{"name":"json"}}`+"\n---\nkind: C\nmetadata: {name: &n yaml, labels: {app: *n, helm.toolkit.fluxcd.io/name: [1]}}\n")
	if err != nil || fmt.Sprint(refs) != "[{ C  json} { C  yaml}]" {
		t.Errorf("refs = %v, err %v", refs, err)
	}
}

func TestResourceRefs_StillRejectsUnsafeTags(t *testing.T) {
	if _, err := resourceRefs(context.Background(), "---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n  y: !!python/object:os.system x\n"); err == nil {
		t.Error("unsafe tag accepted")
	}
}

func TestGetRelease_TooManyResources(t *testing.T) {
	cs := fake.NewClientset()
	store(t, cs, mkRelease("a", "huge", 1, common.StatusDeployed, "1", manifestOf(maxResources+1, ""), nil))
	d, err := GetRelease(context.Background(), cs.CoreV1(), "a", "huge")
	if err != nil {
		t.Fatal(err)
	}
	if d.ResourcesError != tooManyResources {
		t.Errorf("resourcesError = %q, want %q", d.ResourcesError, tooManyResources)
	}
}

func TestScopeRefs_AddsReleaseNamespaceToNamespacedKinds(t *testing.T) {
	m := meta.NewDefaultRESTMapper(nil)
	m.Add(schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}, meta.RESTScopeNamespace)
	m.Add(schema.GroupVersionKind{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "ClusterRole"}, meta.RESTScopeRoot)
	refs := []ResourceRef{
		{APIVersion: "apps/v1", Kind: "Deployment", Name: "web"},
		{APIVersion: "apps/v1", Kind: "Deployment", Namespace: "b", Name: "other"},
		{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "ClusterRole", Name: "reader"},
		{APIVersion: "example.com/v1", Kind: "Unknown", Name: "u"},
	}
	scopeRefs(m, "a", refs)
	got := []string{refs[0].Namespace, refs[1].Namespace, refs[2].Namespace, refs[3].Namespace}
	if fmt.Sprint(got) != "[a b  ]" {
		t.Errorf("namespaces = %q", got)
	}
}

// A release too damaged to decode shows unknown facts as unknown.
func TestGetRelease_UnreadableHasNoMadeUpFacts(t *testing.T) {
	cs := fake.NewClientset(gzipBombSecret(t, "a", "big", 1))
	d, err := GetRelease(context.Background(), cs.CoreV1(), "a", "big")
	if err != nil {
		t.Fatal(err)
	}
	if d.ApplyMethod != "" || d.FirstDeployed != nil {
		t.Errorf("applyMethod %q, firstDeployed %v; want both unknown", d.ApplyMethod, d.FirstDeployed)
	}
}
