package helm

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"helm.sh/helm/v4/pkg/release"
	"helm.sh/helm/v4/pkg/release/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage/driver"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"

	k8syaml "github.com/kubecenter/kubecenter/internal/yaml"
)

const manifestParseError = "the release manifest could not be parsed"

// ctxSecrets makes Helm's storage driver, which lists with
// context.Background(), use the request's context and deadline.
type ctxSecrets struct {
	corev1client.SecretInterface
	ctx context.Context
}

func (s ctxSecrets) List(_ context.Context, o metav1.ListOptions) (*corev1.SecretList, error) {
	return s.SecretInterface.List(s.ctx, o)
}

// revisions returns every stored revision in namespace ("" = all), keeping
// only those match accepts. Storage formats other than release v1 are
// skipped, so a future Helm format is ignored rather than crashing.
func revisions(ctx context.Context, secrets corev1client.SecretsGetter, namespace string, match func(*releasev1.Release) bool) ([]*releasev1.Release, error) {
	d := driver.NewSecrets(ctxSecrets{SecretInterface: secrets.Secrets(namespace), ctx: ctx})
	var out []*releasev1.Release
	_, err := d.List(func(r release.Releaser) bool {
		if rel, ok := r.(*releasev1.Release); ok && rel.Info != nil && match(rel) {
			out = append(out, rel)
		}
		return false // collected above; the driver's own result is not needed
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListReleases returns each release at its latest revision, in namespace
// ("" = all namespaces), sorted by namespace then name. Releases whose latest
// revision is uninstalled (kept with --keep-history) are left out, as
// `helm list` does.
func ListReleases(ctx context.Context, secrets corev1client.SecretsGetter, namespace string) ([]ReleaseSummary, error) {
	revs, err := revisions(ctx, secrets, namespace, func(*releasev1.Release) bool { return true })
	if err != nil {
		return nil, err
	}
	latest := map[string]*releasev1.Release{}
	for _, r := range revs {
		key := r.Namespace + "/" + r.Name
		if cur, ok := latest[key]; !ok || r.Version > cur.Version {
			latest[key] = r
		}
	}
	out := make([]ReleaseSummary, 0, len(latest))
	for _, r := range latest {
		if r.Info.Status == common.StatusUninstalled {
			continue
		}
		out = append(out, summarize(r))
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
// (newest first) and the objects its manifest declares.
func GetRelease(ctx context.Context, secrets corev1client.SecretsGetter, namespace, name string) (*ReleaseDetail, error) {
	revs, err := revisions(ctx, secrets, namespace, func(r *releasev1.Release) bool { return r.Name == name })
	if err != nil {
		return nil, err
	}
	if len(revs) == 0 {
		return nil, ErrReleaseNotFound
	}
	sort.Slice(revs, func(i, j int) bool { return revs[i].Version > revs[j].Version })
	latest := revs[0]
	d := &ReleaseDetail{
		ReleaseSummary: summarize(latest),
		FirstDeployed:  latest.Info.FirstDeployed,
		Description:    latest.Info.Description,
		History:        make([]Revision, 0, len(revs)),
	}
	for _, r := range revs {
		s := summarize(r)
		d.History = append(d.History, Revision{
			Revision: s.Revision, Status: s.Status, ChartVersion: s.ChartVersion,
			AppVersion: s.AppVersion, Description: r.Info.Description, Updated: s.Updated,
		})
	}
	refs, err := resourceRefs(latest.Manifest)
	if err != nil {
		d.Resources = []ResourceRef{}
		d.ResourcesError = manifestParseError
	} else {
		d.Resources = refs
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
