package helm

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v2" // the parser Helm and kubectl read manifests with
	"golang.org/x/sync/semaphore"
	"helm.sh/helm/v4/pkg/release/common"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/selection"
	k8sutilyaml "k8s.io/apimachinery/pkg/util/yaml"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"

	k8syaml "github.com/kubecenter/kubecenter/internal/yaml"
)

const (
	manifestParseError = "the release manifest could not be parsed"
	releaseUnreadable  = "the release is too large or damaged to list its resources"
	tooManyResources   = "the release declares too many resources to list"
)

// Release Secrets are attacker-plantable by anyone who can write Secrets in a
// namespace, so every step of reading them is bounded:
//   - maxDecodedRelease caps one inflated release (Helm gzips them);
//   - decodeSlotCount caps how many decode, or have their manifest scanned, at once
//     across all requests;
//   - listPageSize caps how many Secrets one list response holds;
//   - maxResources caps the documents read from one manifest;
//   - maxManifestItems caps the YAML items in one manifest document, as the
//     parser builds a node of a hundred or more bytes for each;
//   - maxField, maxURL, maxListField and maxDescription cap the strings kept
//     after decoding, as a few KB of gzip can hold megabytes of one letter;
//   - maxListItems caps the list items built while decoding, as each takes
//     many times the memory of its two bytes of JSON.
const (
	maxDecodedRelease = 16 << 20
	decodeSlotCount   = 2
	listPageSize      = 25
	maxResources      = 5000
	maxManifestItems  = 200_000 // a 1 MiB ConfigMap of JSON has about 100,000
	maxField          = 256
	maxURL            = 2 << 10
	maxListField      = 4 << 10
	maxListItems      = maxListField / 16 // all that fit maxListField, at 16 bytes a string
	maxDescription    = 4 << 10
)

var decodeSlots = semaphore.NewWeighted(decodeSlotCount)

var (
	gzipMagic           = []byte{0x1f, 0x8b, 0x08}
	errReleaseTooLarge  = errors.New("release exceeds the decode limit")
	errTooManyResources = errors.New("too many resources")
	errManifestTooDense = errors.New("a manifest document has too many items")
)

// storedRelease holds only the fields this package reads from Helm's release
// JSON. Values, chart templates and files, hooks and notes are left out, so
// encoding/json skips them without building them.
type storedRelease struct {
	Version     int    `json:"version"`
	ApplyMethod string `json:"apply_method"`
	Manifest    string `json:"manifest"`
	Info        *struct {
		FirstDeployed helmTime `json:"first_deployed"`
		LastDeployed  helmTime `json:"last_deployed"`
		Description   string   `json:"description"`
		Status        string   `json:"status"`
	} `json:"info"`
	Chart *struct {
		Metadata *struct {
			Name        string             `json:"name"`
			Version     string             `json:"version"`
			AppVersion  string             `json:"appVersion"`
			Icon        string             `json:"icon"`
			Home        string             `json:"home"`
			Sources     cappedList[string] `json:"sources"`
			Maintainers cappedList[struct {
				Name string `json:"name"`
			}] `json:"maintainers"`
		} `json:"metadata"`
	} `json:"chart"`
}

// cappedList reads the first maxListItems items of a JSON array and never
// builds the rest.
type cappedList[T any] []T

func (l *cappedList[T]) UnmarshalJSON(b []byte) error {
	*l = nil
	dec := json.NewDecoder(bytes.NewReader(b))
	t, err := dec.Token()
	if err != nil || t == nil { // nil: JSON null
		return err
	}
	if t != json.Delim('[') {
		return errors.New("not a JSON array")
	}
	for len(*l) < maxListItems && dec.More() {
		var v T
		if err := dec.Decode(&v); err != nil {
			return err
		}
		*l = append(*l, v)
	}
	return nil
}

// helmTime reads a timestamp as Helm does: "" and null are the zero time.
type helmTime struct{ time.Time }

func (t *helmTime) UnmarshalJSON(b []byte) error {
	if s := string(b); s == `""` || s == "null" {
		return nil
	}
	return json.Unmarshal(b, &t.Time)
}

// releaseSelector selects Secrets matching set, optionally without
// superseded revisions.
func releaseSelector(set labels.Set, notSuperseded bool) (string, error) {
	sel := set.AsSelector()
	if notSuperseded {
		r, err := labels.NewRequirement("status", selection.NotEquals, []string{string(common.StatusSuperseded)})
		if err != nil {
			return "", err
		}
		sel = sel.Add(*r)
	}
	return sel.String(), nil
}

// pageSecrets lists Helm's release Secrets matching set in namespace
// ("" = all namespaces) a page at a time, calling fn with each Secret, so no
// more than one page of Secret data is held at once.
func pageSecrets(ctx context.Context, secrets corev1client.SecretsGetter, namespace string, set labels.Set, notSuperseded bool, fn func(*corev1.Secret) error) error {
	sel, err := releaseSelector(set, notSuperseded)
	if err != nil {
		return err
	}
	opts := metav1.ListOptions{LabelSelector: sel, Limit: listPageSize}
	for {
		list, err := secrets.Secrets(namespace).List(ctx, opts)
		if err != nil {
			return fmt.Errorf("list helm release secrets: %w", err)
		}
		for i := range list.Items {
			if err := fn(&list.Items[i]); err != nil {
				return err
			}
		}
		if list.Continue == "" {
			return nil
		}
		opts.Continue = list.Continue
	}
}

// labelRevision is the revision Helm records in a release Secret's labels.
func labelRevision(l map[string]string) int {
	v, _ := strconv.Atoi(l["version"])
	return v
}

// decodeRelease decodes Helm's storage encoding (base64, then gzip, then
// JSON). Unlike Helm's decoder it bounds the inflated size, holds a decode
// slot while it runs, and gives up when ctx ends.
func decodeRelease(ctx context.Context, s *corev1.Secret) (*storedRelease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := decodeSlots.Acquire(ctx, 1); err != nil {
		return nil, err
	}
	defer decodeSlots.Release(1)

	b, err := base64.StdEncoding.DecodeString(string(s.Data["release"]))
	if err != nil {
		return nil, err
	}
	if bytes.HasPrefix(b, gzipMagic) {
		zr, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			return nil, err
		}
		defer zr.Close()
		b, err = io.ReadAll(io.LimitReader(zr, maxDecodedRelease+1))
		if err != nil {
			return nil, err
		}
	}
	if len(b) > maxDecodedRelease {
		return nil, errReleaseTooLarge
	}
	var rel storedRelease
	if err := json.Unmarshal(b, &rel); err != nil {
		return nil, err
	}
	if rel.Info == nil {
		return nil, errors.New("release has no info")
	}
	return &rel, nil
}

// readRelease decodes s, returning nil for a release too large or damaged to
// decode. Only the request ending is an error: that must fail the read
// rather than fall back to a label-only summary.
func readRelease(ctx context.Context, s *corev1.Secret) (*storedRelease, error) {
	rel, err := decodeRelease(ctx, s)
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil, err
	}
	return rel, nil
}

// boundedURL drops a URL too long to be real: cut short it would be wrong.
func boundedURL(s string) string {
	if len(s) > maxURL {
		return ""
	}
	return s
}

// appendBounded appends v to list if it fits what is left of *budget, which
// counts each string's own header so many empty ones still use it up.
func appendBounded(list []string, v string, budget *int) []string {
	const header = 16
	if header+len(v) > *budget {
		return list
	}
	*budget -= header + len(v)
	return append(list, v)
}

// summarize builds a release summary of bounded size. Name and namespace
// always come from the Secret: the API server placed it, while the JSON
// inside says whatever its writer chose. A nil rel leaves every fact the
// labels do not carry unknown.
func summarize(s *corev1.Secret, rel *storedRelease) ReleaseSummary {
	out := ReleaseSummary{
		Name:      s.Labels["name"],
		Namespace: s.Namespace,
		Revision:  labelRevision(s.Labels),
		Status:    s.Labels["status"],
		Updated:   s.CreationTimestamp.Time,
	}
	if rel == nil {
		return out
	}
	out.Revision, out.Status, out.Updated = rel.Version, truncate(rel.Info.Status, maxField), rel.Info.LastDeployed.Time
	out.ApplyMethod = truncate(rel.ApplyMethod, maxField)
	if out.ApplyMethod == "" {
		out.ApplyMethod = "csa" // unset in storage means a client-side-apply release (Helm 3)
	}
	if rel.Chart != nil && rel.Chart.Metadata != nil {
		m := rel.Chart.Metadata
		out.Chart, out.ChartVersion, out.AppVersion = truncate(m.Name, maxField), truncate(m.Version, maxField), truncate(m.AppVersion, maxField)
		out.Icon, out.Match.Home = boundedURL(m.Icon), boundedURL(m.Home)
		budget := maxListField
		for _, src := range m.Sources {
			out.Match.Sources = appendBounded(out.Match.Sources, src, &budget)
		}
		budget = maxListField
		for _, mt := range m.Maintainers {
			out.Match.Maintainers = appendBounded(out.Match.Maintainers, mt.Name, &budget)
		}
	}
	return out
}

// ListReleases returns each release at its latest revision, in namespace
// ("" = all namespaces), sorted by namespace then name. Superseded revisions
// are never fetched, and only a summary of each release is kept. Releases
// whose latest revision is uninstalled (kept with --keep-history) are left
// out, as `helm list` does.
func ListReleases(ctx context.Context, secrets corev1client.SecretsGetter, namespace string) ([]ReleaseSummary, error) {
	return listFull(ctx, secrets, namespace, func(*corev1.Secret, ReleaseSummary) {})
}

// listFull is ListReleases, calling decoded with each Secret it decodes.
func listFull(ctx context.Context, secrets corev1client.SecretsGetter, namespace string, decoded func(*corev1.Secret, ReleaseSummary)) ([]ReleaseSummary, error) {
	type entry struct {
		rev         int
		uninstalled bool
		sum         ReleaseSummary
	}
	latest := map[string]entry{}
	err := pageSecrets(ctx, secrets, namespace, labels.Set{"owner": "helm"}, true, func(s *corev1.Secret) error {
		key := s.Namespace + "/" + s.Labels["name"]
		rev := labelRevision(s.Labels)
		if cur, ok := latest[key]; ok && rev <= cur.rev {
			return nil
		}
		rel, err := readRelease(ctx, s)
		if err != nil {
			return err
		}
		sum := summarize(s, rel)
		decoded(s, sum)
		latest[key] = entry{rev: rev, uninstalled: s.Labels["status"] == string(common.StatusUninstalled), sum: sum}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := make([]ReleaseSummary, 0, len(latest))
	for _, e := range latest {
		if !e.uninstalled {
			out = append(out, e.sum)
		}
	}
	sortReleases(out)
	return out, nil
}

func sortReleases(rels []ReleaseSummary) {
	sort.Slice(rels, func(i, j int) bool {
		if rels[i].Namespace != rels[j].Namespace {
			return rels[i].Namespace < rels[j].Namespace
		}
		return rels[i].Name < rels[j].Name
	})
}

// GetRelease returns one release at its latest revision with its history
// (newest first) and the objects its manifest declares. Only that release's
// Secrets are fetched, a page at a time, and only the latest decoded
// revision is kept while the rest are read.
func GetRelease(ctx context.Context, secrets corev1client.SecretsGetter, namespace, name string) (*ReleaseDetail, error) {
	d := &ReleaseDetail{History: []Revision{}, Resources: []ResourceRef{}}
	bestRev := -1
	var best *storedRelease
	err := pageSecrets(ctx, secrets, namespace, labels.Set{"owner": "helm", "name": name}, false, func(s *corev1.Secret) error {
		rel, err := readRelease(ctx, s)
		if err != nil {
			return err
		}
		if rel == nil {
			d.UnreadableRevisions++
		}
		sum := summarize(s, rel)
		desc := ""
		if rel != nil {
			desc = truncate(rel.Info.Description, maxDescription)
		}
		d.History = append(d.History, Revision{
			Revision: sum.Revision, Status: sum.Status, ChartVersion: sum.ChartVersion,
			AppVersion: sum.AppVersion, Description: desc, Updated: sum.Updated,
		})
		if rev := labelRevision(s.Labels); rev > bestRev {
			bestRev, best, d.ReleaseSummary = rev, rel, sum
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(d.History) == 0 {
		return nil, ErrReleaseNotFound
	}
	sort.SliceStable(d.History, func(i, j int) bool { return d.History[i].Revision > d.History[j].Revision })

	if best == nil {
		d.ResourcesError = releaseUnreadable
		return d, nil
	}
	if fd := best.Info.FirstDeployed.Time; !fd.IsZero() {
		d.FirstDeployed = &fd
	}
	d.Description = truncate(best.Info.Description, maxDescription)
	if err := decodeSlots.Acquire(ctx, 1); err != nil {
		return nil, err
	}
	refs, managed, err := scanManifest(best.Manifest)
	decodeSlots.Release(1)
	switch {
	case errors.Is(err, errTooManyResources):
		d.ResourcesError = tooManyResources
	case errors.Is(err, errManifestTooDense):
		d.ResourcesError = releaseUnreadable
	case err != nil:
		d.ResourcesError = manifestParseError
	default:
		d.Resources = refs
	}
	d.ManagedBy = managed // kept on a failed scan too: what was seen still says who owns it
	return d, nil
}

// manifestObject is the part of a manifest document scanManifest reads. The
// parser skips everything else without building it or expanding its aliases.
type manifestObject struct {
	APIVersion string `yaml:"apiVersion"`
	Kind       string `yaml:"kind"`
	Metadata   struct {
		Name      string `yaml:"name"`
		Namespace string `yaml:"namespace"`
		Labels    struct {
			FluxName      looseString `yaml:"helm.toolkit.fluxcd.io/name"`
			FluxNamespace looseString `yaml:"helm.toolkit.fluxcd.io/namespace"`
			ArgoInstance  looseString `yaml:"argocd.argoproj.io/instance"`
		} `yaml:"labels"`
		Annotations struct {
			ArgoTrackingID looseString `yaml:"argocd.argoproj.io/tracking-id"`
		} `yaml:"annotations"`
	} `yaml:"metadata"`
}

// looseString is empty for a value that is not a string: one bad label must
// not hide the object.
type looseString string

func (l *looseString) UnmarshalYAML(unmarshal func(any) error) error {
	var s string
	if unmarshal(&s) == nil {
		*l = looseString(s)
	}
	return nil
}

// tooDense reports whether doc could hold more than maxManifestItems YAML
// items, by counting the characters that can start or separate one.
func tooDense(doc []byte) bool {
	n := 0
	for i, c := range doc {
		switch c {
		case ',', '[', '{', ':':
			n++
		case '-', '?': // indicators only before white space
			if i+1 == len(doc) || doc[i+1] <= ' ' {
				n++
			}
		}
	}
	return n > maxManifestItems
}

// resourceRefs lists the objects a release manifest declares. The manifest
// comes from a Secret anyone with write access to the namespace could have
// planted, so it gets YAML apply's unsafe-tag check. Its size is already
// bounded by maxDecodedRelease, and real charts exceed apply's 2 MiB and
// 100-document limits, so maxResources and maxManifestItems replace those.
// Documents without a kind (comments, empty documents) are skipped.
func resourceRefs(manifest string) ([]ResourceRef, error) {
	refs, _, err := scanManifest(manifest)
	return refs, err
}

// scanManifest is resourceRefs plus the first Flux or Argo CD owner any
// object's labels or annotations name (nil when none does).
func scanManifest(manifest string) ([]ResourceRef, *ManagedBy, error) {
	var managed *ManagedBy
	if strings.TrimSpace(manifest) == "" {
		return []ResourceRef{}, nil, nil
	}
	data := []byte(manifest)
	if err := k8syaml.CheckUnsafeTags(data); err != nil {
		return nil, nil, err
	}
	rd := k8sutilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(data)))
	out := []ResourceRef{}
	for docs := 0; ; docs++ {
		doc, err := rd.Read()
		if err == io.EOF {
			break
		} else if err != nil {
			return nil, managed, err
		}
		if docs >= maxResources {
			return nil, managed, errTooManyResources
		}
		if tooDense(doc) {
			return nil, managed, errManifestTooDense
		}
		var o manifestObject
		var wrongType *yaml.TypeError
		if err := yaml.Unmarshal(doc, &o); errors.As(err, &wrongType) {
			continue
		} else if err != nil {
			return nil, managed, err
		}
		if o.Kind == "" {
			continue
		}
		if managed == nil {
			managed = managedByObject(&o)
		}
		out = append(out, ResourceRef{
			APIVersion: o.APIVersion, Kind: o.Kind,
			Namespace: o.Metadata.Namespace, Name: o.Metadata.Name,
		})
	}
	return out, managed, nil
}

// scopeRefs gives each namespaced object that names no namespace the
// release's, as Helm does when it installs it. Scope comes from the target
// cluster's mapper; a kind it cannot map is left as declared.
func scopeRefs(m meta.RESTMapper, namespace string, refs []ResourceRef) {
	for i := range refs {
		r := &refs[i]
		if r.Namespace != "" {
			continue
		}
		gv, err := schema.ParseGroupVersion(r.APIVersion)
		if err != nil {
			continue
		}
		mapping, err := m.RESTMapping(schema.GroupKind{Group: gv.Group, Kind: r.Kind}, gv.Version)
		if err == nil && mapping.Scope.Name() == meta.RESTScopeNameNamespace {
			r.Namespace = namespace
		}
	}
}

// managedByObject reports the GitOps tool whose marker o carries: Flux's
// helm-controller labels, then Argo CD's tracking-id annotation, then its
// legacy instance label.
func managedByObject(o *manifestObject) *ManagedBy {
	l := &o.Metadata.Labels
	if l.FluxName != "" {
		return &ManagedBy{Tool: "flux", Namespace: string(l.FluxNamespace), Name: string(l.FluxName)}
	}
	if id := string(o.Metadata.Annotations.ArgoTrackingID); id != "" {
		app, _, _ := strings.Cut(id, ":")
		// An Argo CD app name is a DNS label, so "_" can only be the separator
		// of the namespace-qualified form.
		ns, name, ok := strings.Cut(app, "_")
		if !ok {
			ns, name = "", app
		}
		if name != "" {
			return &ManagedBy{Tool: "argocd", Namespace: ns, Name: name}
		}
	}
	if l.ArgoInstance != "" {
		return &ManagedBy{Tool: "argocd", Name: string(l.ArgoInstance)}
	}
	return nil
}
