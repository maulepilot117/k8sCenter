package helm

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/cache"
	"k8s.io/client-go/kubernetes/scheme"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"

	"helm.sh/helm/v4/pkg/release/common"
)

const (
	// metaPageSize caps the Secrets in one metadata-only page.
	metaPageSize = 100
	// A summary's strings come from the release, which its writer chose, so
	// the cache bounds both its entries and the size of each.
	maxCachedSummaries = 2048
	maxCachedSummary   = 16 << 10
	summaryTTL         = 24 * time.Hour

	metaListAccept = "application/json;as=PartialObjectMetadataList;g=meta.k8s.io;v=v1"
)

// summaryKey names one exact version of a release Secret on one cluster.
type summaryKey struct {
	clusterID       string // normalized
	uid             types.UID
	resourceVersion string
}

// summaryCache keeps the summaries of decoded release Secrets. It is shared
// between users: an entry is only reached through a Secret the requesting
// user just listed, and Kubernetes grants a metadata list and a full list of
// Secrets by the same "list" permission.
type summaryCache struct{ lru *cache.LRUExpireCache }

func newSummaryCache() *summaryCache {
	return &summaryCache{lru: cache.NewLRUExpireCache(maxCachedSummaries)}
}

func (c *summaryCache) get(clusterID string, m *metav1.ObjectMeta) (ReleaseSummary, bool) {
	v, ok := c.lru.Get(summaryKey{normCluster(clusterID), m.UID, m.ResourceVersion})
	if !ok {
		return ReleaseSummary{}, false
	}
	return v.(ReleaseSummary), true
}

func (c *summaryCache) add(clusterID string, m *metav1.ObjectMeta, sum ReleaseSummary) {
	if m.UID == "" || m.ResourceVersion == "" || summarySize(sum) > maxCachedSummary {
		return
	}
	c.lru.Add(summaryKey{normCluster(clusterID), m.UID, m.ResourceVersion}, sum, summaryTTL)
}

func (c *summaryCache) evictCluster(clusterID string) {
	cid := normCluster(clusterID)
	c.lru.RemoveAll(func(k any) bool { return k.(summaryKey).clusterID == cid })
}

// summarySize is the bytes held by the strings a release's writer chose.
func summarySize(s ReleaseSummary) int {
	n := len(s.Status) + len(s.Chart) + len(s.ChartVersion) + len(s.AppVersion) + len(s.Icon) + len(s.ApplyMethod) + len(s.Match.Home)
	const header = 16 // a string's own size, so many empty ones still count
	for _, list := range [][]string{s.Match.Sources, s.Match.Maintainers} {
		for _, v := range list {
			n += header + len(v)
		}
	}
	return n
}

// listSecretMeta lists Secrets without their data.
func listSecretMeta(ctx context.Context, core corev1client.CoreV1Interface, namespace string, opts metav1.ListOptions) (*metav1.PartialObjectMetadataList, error) {
	res := core.RESTClient().Get().
		NamespaceIfScoped(namespace, namespace != "").
		Resource("secrets").
		VersionedParams(&opts, scheme.ParameterCodec).
		SetHeader("Accept", metaListAccept).
		Do(ctx)
	if err := res.Error(); err != nil {
		return nil, err
	}
	b, err := res.Raw()
	if err != nil {
		return nil, err
	}
	var list metav1.PartialObjectMetadataList
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, err
	}
	return &list, nil
}

// listReleases answers as ListReleases does, but lists the release Secrets'
// metadata first and reads the data only of those not already in the cache.
func (h *Handler) listReleases(ctx context.Context, core corev1client.CoreV1Interface, clusterID, namespace string) ([]ReleaseSummary, error) {
	sel, err := releaseSelector(labels.Set{"owner": "helm"}, true)
	if err != nil {
		return nil, err
	}
	latest := map[string]metav1.ObjectMeta{}
	opts := metav1.ListOptions{LabelSelector: sel, Limit: metaPageSize}
	for {
		list, err := h.listMeta(ctx, core, namespace, opts)
		if err != nil {
			return nil, fmt.Errorf("list helm release metadata: %w", err)
		}
		for i := range list.Items {
			m := list.Items[i].ObjectMeta
			key := m.Namespace + "/" + m.Labels["name"]
			if cur, ok := latest[key]; !ok || labelRevision(m.Labels) > labelRevision(cur.Labels) {
				latest[key] = m
			}
		}
		if list.Continue == "" {
			break
		}
		opts.Continue = list.Continue
	}

	out := make([]ReleaseSummary, 0, len(latest))
	var missing []metav1.ObjectMeta
	for _, m := range latest {
		if m.Labels["status"] == string(common.StatusUninstalled) {
			continue
		}
		if sum, ok := h.summaries.get(clusterID, &m); ok {
			out = append(out, sum)
		} else {
			missing = append(missing, m)
		}
	}
	remember := func(s *corev1.Secret, sum ReleaseSummary) { h.summaries.add(clusterID, &s.ObjectMeta, sum) }
	// A cold cache: whole pages beat one request per release.
	if len(missing) > listPageSize {
		return listFull(ctx, core, namespace, remember)
	}
	for i := range missing {
		s, err := secretByList(ctx, core, missing[i].Namespace, missing[i].Name)
		if err != nil {
			return nil, err
		}
		if s == nil {
			continue // uninstalled since the metadata list
		}
		rel, err := readRelease(ctx, s)
		if err != nil {
			return nil, err
		}
		sum := summarize(s, rel)
		remember(s, sum)
		out = append(out, sum)
	}
	sortReleases(out)
	return out, nil
}

// secretByList reads one Secret with a list rather than a get, so the release
// list needs no permission beyond "list". It returns nil when there is none.
func secretByList(ctx context.Context, secrets corev1client.SecretsGetter, namespace, name string) (*corev1.Secret, error) {
	list, err := secrets.Secrets(namespace).List(ctx, metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("metadata.name", name).String(),
	})
	if err != nil {
		return nil, fmt.Errorf("read helm release secret: %w", err)
	}
	for i := range list.Items {
		if list.Items[i].Name == name {
			return &list.Items[i], nil
		}
	}
	return nil, nil
}
