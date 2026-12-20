package helm

import (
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

	"helm.sh/helm/v4/pkg/release/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"

	k8syaml "github.com/kubecenter/kubecenter/internal/yaml"
)

const (
	manifestParseError = "the release manifest could not be parsed"
	releaseUnreadable  = "the release is too large or damaged to list its resources"
)

// maxDecodedRelease caps one decoded release. Helm gzips releases, and a
// release Secret is attacker-plantable by anyone who can write Secrets in a
// namespace, so an unbounded inflate could exhaust the backend's memory.
const maxDecodedRelease = 32 << 20

// listSecrets lists Helm's release Secrets matching set in namespace
// ("" = all namespaces), as Helm's own Secrets driver does, but with the
// request context and a label selector, so no more is fetched than needed.
func listSecrets(ctx context.Context, secrets corev1client.SecretsGetter, namespace string, set labels.Set, notSuperseded bool) ([]corev1.Secret, error) {
	sel := set.AsSelector()
	if notSuperseded {
		r, err := labels.NewRequirement("status", selection.NotEquals, []string{string(common.StatusSuperseded)})
		if err != nil {
			return nil, err
		}
		sel = sel.Add(*r)
	}
	list, err := secrets.Secrets(namespace).List(ctx, metav1.ListOptions{LabelSelector: sel.String()})
	if err != nil {
		return nil, fmt.Errorf("list helm release secrets: %w", err)
	}
	return list.Items, nil
}

// labelRevision is the revision Helm records in the Secret's labels.
func labelRevision(s *corev1.Secret) int {
	v, _ := strconv.Atoi(s.Labels["version"])
	return v
}

// fromLabels summarizes a release from the labels Helm sets on its Secret,
// for a release too large or damaged to decode. Chart fields stay empty.
func fromLabels(s *corev1.Secret) ReleaseSummary {
	return ReleaseSummary{
		Name:        s.Labels["name"],
		Namespace:   s.Namespace,
		Revision:    labelRevision(s),
		Status:      s.Labels["status"],
		ApplyMethod: "csa",
		Updated:     s.CreationTimestamp.Time,
	}
}

// decodeRelease decodes Helm's storage encoding (base64, then gzip, then
// JSON) into Helm's own release type. Unlike Helm's decoder, it bounds the
// inflated size at maxDecodedRelease.
func decodeRelease(s *corev1.Secret) (*releasev1.Release, error) {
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
	var rel releasev1.Release
	if err := json.Unmarshal(b, &rel); err != nil {
		return nil, err
	}
	if rel.Info == nil {
		return nil, errors.New("release has no info")
	}
	return &rel, nil
}

var (
	gzipMagic          = []byte{0x1f, 0x8b, 0x08}
	errReleaseTooLarge = errors.New("release exceeds the decode limit")
)

// ListReleases returns each release at its latest revision, in namespace
// ("" = all namespaces), sorted by namespace then name. Superseded revisions
// are never fetched, and only each release's latest revision is decoded.
// Releases whose latest revision is uninstalled (kept with --keep-history)
// are left out, as `helm list` does.
func ListReleases(ctx context.Context, secrets corev1client.SecretsGetter, namespace string) ([]ReleaseSummary, error) {
	items, err := listSecrets(ctx, secrets, namespace, labels.Set{"owner": "helm"}, true)
	if err != nil {
		return nil, err
	}
	latest := map[string]*corev1.Secret{}
	for i := range items {
		s := &items[i]
		key := s.Namespace + "/" + s.Labels["name"]
		if cur, ok := latest[key]; !ok || labelRevision(s) > labelRevision(cur) {
			latest[key] = s
		}
	}
	out := make([]ReleaseSummary, 0, len(latest))
	for _, s := range latest {
		if s.Labels["status"] == string(common.StatusUninstalled) {
			continue
		}
		if rel, err := decodeRelease(s); err == nil {
			out = append(out, summarize(rel))
		} else {
			out = append(out, fromLabels(s))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// GetRelease returns one release at its latest revision with its history
// (newest first) and the objects its manifest declares. Only that release's
// Secrets are fetched, and only one decoded release is held at a time.
func GetRelease(ctx context.Context, secrets corev1client.SecretsGetter, namespace, name string) (*ReleaseDetail, error) {
	items, err := listSecrets(ctx, secrets, namespace, labels.Set{"owner": "helm", "name": name}, false)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, ErrReleaseNotFound
	}
	sort.Slice(items, func(i, j int) bool { return labelRevision(&items[i]) > labelRevision(&items[j]) })

	d := &ReleaseDetail{History: make([]Revision, 0, len(items)), Resources: []ResourceRef{}}
	for i := range items {
		rel, err := decodeRelease(&items[i])
		var s ReleaseSummary
		desc := ""
		if err == nil {
			s, desc = summarize(rel), rel.Info.Description
		} else {
			s = fromLabels(&items[i])
		}
		d.History = append(d.History, Revision{
			Revision: s.Revision, Status: s.Status, ChartVersion: s.ChartVersion,
			AppVersion: s.AppVersion, Description: desc, Updated: s.Updated,
		})
		if i > 0 {
			continue
		}
		d.ReleaseSummary = s
		if err != nil {
			d.ResourcesError = releaseUnreadable
			continue
		}
		d.FirstDeployed, d.Description = rel.Info.FirstDeployed, desc
		if refs, err := resourceRefs(rel.Manifest); err != nil {
			d.ResourcesError = manifestParseError
		} else {
			d.Resources = refs
		}
	}
	return d, nil
}

func summarize(r *releasev1.Release) ReleaseSummary {
	s := ReleaseSummary{
		Name:        r.Name,
		Namespace:   r.Namespace,
		Revision:    r.Version,
		Status:      string(r.Info.Status),
		ApplyMethod: r.ApplyMethod,
		Updated:     r.Info.LastDeployed,
	}
	if s.ApplyMethod == "" {
		s.ApplyMethod = "csa" // unset in storage means a client-side-apply release (Helm 3)
	}
	if r.Chart != nil && r.Chart.Metadata != nil {
		m := r.Chart.Metadata
		s.Chart, s.ChartVersion, s.AppVersion, s.Icon = m.Name, m.Version, m.AppVersion, m.Icon
	}
	return s
}

// resourceRefs lists the objects a release manifest declares. It runs the
// same checks as YAML apply (size, unsafe tags, expansion ratio), because the
// manifest comes from a Secret anyone with write access to the namespace
// could have planted.
func resourceRefs(manifest string) ([]ResourceRef, error) {
	if strings.TrimSpace(manifest) == "" {
		return []ResourceRef{}, nil
	}
	data := []byte(manifest)
	if err := k8syaml.CheckSecurity(data); err != nil {
		return nil, err
	}
	objs, err := k8syaml.ParseMultiDoc(data)
	if err != nil {
		return nil, err
	}
	out := make([]ResourceRef, 0, len(objs))
	parsed := 0
	for _, o := range objs {
		b, _ := json.Marshal(o.Object)
		parsed += len(b)
		if o.GetKind() == "" {
			return nil, fmt.Errorf("document %d has no kind", len(out)+1)
		}
		out = append(out, ResourceRef{
			APIVersion: o.GetAPIVersion(), Kind: o.GetKind(),
			Namespace: o.GetNamespace(), Name: o.GetName(),
		})
	}
	if err := k8syaml.CheckExpansionRatio(len(data), parsed); err != nil {
		return nil, err
	}
	return out, nil
}
