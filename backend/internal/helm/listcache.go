package helm

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/kubecenter/kubecenter/internal/recoverutil"
	"golang.org/x/sync/errgroup"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/cache"
	"k8s.io/client-go/kubernetes/scheme"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
)

const (
	// maxCachedSummaries bounds the cache; summarize bounds each entry.
	maxCachedSummaries = 2048
	summaryTTL         = 24 * time.Hour
	// maxSingleReads is how many releases may be read one by one before whole
	// pages are read instead, which take fewer requests but decode releases
	// already in the cache again.
	maxSingleReads = 8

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

func (c *summaryCache) get(k summaryKey) (ReleaseSummary, bool) {
	v, ok := c.lru.Get(k)
	if !ok {
		return ReleaseSummary{}, false
	}
	return v.(ReleaseSummary), true
}

func (c *summaryCache) add(k summaryKey, sum ReleaseSummary) {
	if k.uid == "" || k.resourceVersion == "" {
		return
	}
	c.lru.Add(k, sum, summaryTTL)
}

func (c *summaryCache) evictCluster(clusterID string) {
	cid := normCluster(clusterID)
	c.lru.RemoveAll(func(k any) bool { return k.(summaryKey).clusterID == cid })
}

// secretRef is what a list keeps of one release Secret's metadata. The rest,
// annotations and other labels included, is as large as its writer likes, so
// it must not outlive the page it came in.
type secretRef struct {
	namespace, name string
	key             summaryKey
	rev             int
	uninstalled     bool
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
	if list.Kind != "PartialObjectMetadataList" || list.APIVersion != "meta.k8s.io/v1" {
		return nil, fmt.Errorf("unexpected helm metadata response")
	}
	return &list, nil
}

// listReleases answers as ListReleases does, but lists the release Secrets'
// metadata first and reads the data only of those not already in the cache.
func (h *Handler) listReleases(ctx context.Context, core corev1client.CoreV1Interface, clusterID, namespace string) ([]ReleaseSummary, error) {
	return h.summaries.list(ctx, core, clusterID, namespace, h.listMeta)
}

// Each caller owns its cache. Background service-account summaries never
// enter the user-facing handler's cache.
func (cache *summaryCache) list(ctx context.Context, core corev1client.CoreV1Interface, clusterID, namespace string,
	listMeta func(context.Context, corev1client.CoreV1Interface, string, metav1.ListOptions) (*metav1.PartialObjectMetadataList, error)) ([]ReleaseSummary, error) {
	sel, err := releaseSelector(labels.Set{"owner": "helm"}, true)
	if err != nil {
		return nil, err
	}
	keyOf := func(m *metav1.ObjectMeta) summaryKey {
		return summaryKey{normCluster(clusterID), m.UID, m.ResourceVersion}
	}
	latest := map[string]secretRef{}
	opts := metav1.ListOptions{LabelSelector: sel, Limit: listPageSize}
	pages := 0
	for {
		pages++
		list, err := listMeta(ctx, core, namespace, opts)
		if err != nil {
			return nil, fmt.Errorf("list helm release metadata: %w", err)
		}
		for i := range list.Items {
			m := &list.Items[i].ObjectMeta
			if m.Namespace == "" || m.Name == "" || (namespace != "" && m.Namespace != namespace) {
				return nil, fmt.Errorf("invalid release Secret metadata for namespace")
			}
			release, rev, uninstalled := releaseOf(m)
			if cur, ok := latest[release]; ok && rev <= cur.rev {
				continue
			}
			latest[release] = secretRef{
				namespace: m.Namespace, name: m.Name, key: keyOf(m), rev: rev,
				uninstalled: uninstalled,
			}
		}
		if list.Continue == "" {
			break
		}
		opts.Continue = list.Continue
	}

	out := make([]ReleaseSummary, 0, len(latest))
	var missing []secretRef
	for _, ref := range latest {
		if ref.uninstalled {
			continue
		}
		if sum, ok := cache.get(ref.key); ok {
			out = append(out, sum)
		} else {
			missing = append(missing, ref)
		}
	}
	full := func() ([]ReleaseSummary, error) {
		return listFull(ctx, core, namespace, func(s *corev1.Secret, sum ReleaseSummary) {
			cache.add(keyOf(&s.ObjectMeta), sum)
		})
	}
	// A full read takes as many requests as the metadata did. When little is
	// cached it also decodes little twice, so fewer requests decide alone.
	singles := pages
	if len(missing) <= len(out) {
		singles = max(pages, maxSingleReads)
	}
	if len(missing) > singles {
		return full()
	}
	// Limit the number of Secret bodies resident at a time, even if the
	// metadata spans many pages. Reconcile in the original order and
	// join the whole batch before falling back to an authoritative list.
	for batch := range slices.Chunk(missing, 3) {
		var reads [3]struct {
			secret *corev1.Secret
			err    error
		}
		if len(batch) == 1 {
			reads[0].secret, reads[0].err = secretByList(ctx, core, batch[0].namespace, batch[0].name)
		} else {
			var group errgroup.Group
			for i, ref := range batch {
				recoverutil.Go(&group, nil, "helm release read", func() error {
					reads[i].secret, reads[i].err = secretByList(ctx, core, ref.namespace, ref.name)
					return nil
				})
			}
			if err := group.Wait(); err != nil {
				return nil, err
			}
		}
		for i, ref := range batch {
			s, err := reads[i].secret, reads[i].err
			if err != nil {
				return nil, err
			}
			// Changed since the metadata list. The release may live on under a
			// revision that list did not see, and leaving it out would prune its
			// tracking and links, so take selection and data from one read.
			if s == nil || keyOf(&s.ObjectMeta) != ref.key {
				return full()
			}
			rel, err := readRelease(ctx, s)
			if err != nil {
				return nil, err
			}
			sum := summarize(s, rel)
			cache.add(ref.key, sum)
			out = append(out, sum)
		}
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
