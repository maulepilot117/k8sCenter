package helm

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"k8s.io/client-go/kubernetes"

	"github.com/kubecenter/kubecenter/internal/notifications"
	"github.com/kubecenter/kubecenter/internal/recoverutil"
)

const (
	checkEvery     = 6 * time.Hour
	checkFirstWait = 2 * time.Minute
	// passTimeout bounds a whole pass; fetchTimeout one Match or one version
	// fetch (Match makes up to 11 rate-limited calls); oneTimeout a TriggerOne.
	passTimeout  = 2 * time.Hour
	fetchTimeout = 90 * time.Second
	oneTimeout   = 3 * time.Minute
	emitTimeout  = 10 * time.Second
	// pendingOnes is how many TriggerOne keys wait for the worker; more are
	// dropped and left to the next pass.
	pendingOnes = 32
)

// Notifier is the part of the notification service the checker uses.
type Notifier interface {
	Emit(context.Context, notifications.Notification)
}

// Checker checks every recorded release for a newer chart version on one
// worker goroutine: every checkEvery, on Trigger, and per release on
// TriggerOne. Only chart names and versions leave the cluster.
type Checker struct {
	store       *Store
	ah          *ArtifactHub
	repos       repoReader // nil: no admin repositories
	notif       Notifier
	sa          kubernetes.Interface // service account; reader namespaces only
	readerNS    []string
	readerCache *summaryCache
	logger      *slog.Logger

	all chan struct{}
	one chan ReleaseKey
}

// NewChecker returns a Checker. sa reads the releases of readerNamespaces
// (rbac.secretsReaderNamespaces, the local cluster), so command-line
// installs there are seen without a page visit; it is used for nothing else.
func NewChecker(store *Store, ah *ArtifactHub, notif Notifier, sa kubernetes.Interface, readerNamespaces []string, logger *slog.Logger) *Checker {
	return &Checker{
		store: store, ah: ah, notif: notif, sa: sa, logger: logger,
		readerNS:    slices.Clone(readerNamespaces),
		readerCache: newSummaryCache(),
		all:         make(chan struct{}, 1),
		one:         make(chan ReleaseKey, pendingOnes),
	}
}

// repoReader is the part of *RepoStore the checker uses.
type repoReader interface {
	repoGetter
	List(ctx context.Context) ([]Repository, error)
}

// SetRepoStore wires the admin repositories, so repository links resolve
// and releases are matched against them before Artifact Hub.
func (c *Checker) SetRepoStore(r *RepoStore) {
	if r != nil { // a typed nil in an interface is not nil
		c.repos = r
	}
}

// Start runs the worker until ctx ends: a pass checkFirstWait after start,
// then every checkEvery, plus whatever is triggered.
func (c *Checker) Start(ctx context.Context) {
	go func() {
		timer := time.NewTimer(checkFirstWait)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				recoverutil.Tick(ctx, c.logger, "helm version check", c.checkAll)
				timer.Reset(checkEvery)
			case <-c.all:
				recoverutil.Tick(ctx, c.logger, "helm version check", c.checkAll)
			case k := <-c.one:
				recoverutil.Tick(ctx, c.logger, "helm version check one", func(ctx context.Context) { c.checkKey(ctx, k) })
			}
		}
	}()
}

// Trigger asks for a pass over every release. It never blocks, and calls
// made while one is pending coalesce into it.
func (c *Checker) Trigger() {
	select {
	case c.all <- struct{}{}:
	default:
	}
}

// TriggerOne asks for a check of k, whose ClusterID is the request's ("local"
// for the local cluster). It never blocks; with the queue full it is dropped
// and the next pass covers k.
func (c *Checker) TriggerOne(k ReleaseKey) {
	k.ClusterID = normCluster(k.ClusterID)
	select {
	case c.one <- k:
	default:
		c.logger.Warn("helm check queue full; release left to the next pass", "cluster", k.ClusterID, "namespace", k.Namespace, "release", k.Release)
	}
}

// checkAll refreshes the reader namespaces, then checks every release.
func (c *Checker) checkAll(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, passTimeout)
	defer cancel()
	for _, ns := range c.readerNS {
		c.refresh(ctx, ns)
	}
	c.check(ctx, nil)
}

func (c *Checker) checkKey(ctx context.Context, k ReleaseKey) {
	ctx, cancel := context.WithTimeout(ctx, oneTimeout)
	defer cancel()
	c.check(ctx, &k)
}

// refresh records the releases of reader namespace ns as the service
// account sees them. As for a user's list, only a complete, successful list
// prunes (recordList).
func (c *Checker) refresh(ctx context.Context, ns string) {
	if c.sa == nil {
		return
	}
	listedAt := time.Now()
	lctx, cancel := context.WithTimeout(ctx, readTimeout)
	rels, err := c.readerReleases(lctx, ns)
	cancel()
	if err != nil {
		c.logger.Warn("helm reader namespace refresh failed", "namespace", ns, "error", err)
		return
	}
	recordList(ctx, c.store, c.logger, "", ns, rels, listedAt)
}

// readerReleases never broadens an empty namespace into a cluster-wide
// Secret list. Every sweep, including a warm one, verifies list access.
func (c *Checker) readerReleases(ctx context.Context, ns string) ([]ReleaseSummary, error) {
	if ns == "" || !slices.Contains(c.readerNS, ns) {
		return nil, fmt.Errorf("namespace is not enabled for release reads")
	}
	core := c.sa.CoreV1()
	if _, ok := c.sa.(*kubernetes.Clientset); !ok {
		// Injected clients may only implement the typed API (no RESTClient).
		return ListReleases(ctx, core, ns)
	}
	return c.readerCache.list(ctx, core, "local", ns, listSecretMeta)
}

type sourceKey struct {
	kind       SourceKind
	ref, chart string
}

type fetched struct {
	versions []string
	err      error
}

// check checks every recorded release, or only *only (normalized cluster id).
func (c *Checker) check(ctx context.Context, only *ReleaseKey) {
	snaps, err := c.store.Snapshots(ctx)
	if err != nil {
		c.logger.Warn("helm version check: reading snapshots failed", "error", err)
		return
	}
	byCluster := map[string][]Snapshot{}
	for _, s := range snaps {
		if only == nil || (ReleaseKey{s.ClusterID, s.Namespace, s.Release}) == *only {
			byCluster[s.ClusterID] = append(byCluster[s.ClusterID], s)
		}
	}
	cache := map[sourceKey]fetched{} // each source once per pass
	var repos []Repository
	if c.repos != nil {
		if repos, err = c.repos.List(ctx); err != nil {
			c.logger.Warn("helm version check: listing repositories failed; matching on Artifact Hub only", "error", err)
		}
	}
	for cid, list := range byCluster {
		keys := make([]ReleaseKey, len(list))
		for i, s := range list {
			keys[i] = ReleaseKey{cid, s.Namespace, s.Release}
		}
		tr, err := c.store.Tracking(ctx, cid, keys)
		if err != nil {
			c.logger.Warn("helm version check: reading tracking failed", "cluster", cid, "error", err)
			continue
		}
		for i, s := range list {
			if ctx.Err() != nil {
				return
			}
			c.checkRelease(ctx, s, tr[keys[i]], repos, cache)
		}
	}
}

// checkRelease links s if it has no link and the user has not unlinked it,
// matching repos before Artifact Hub, then reads its source's versions and
// announces a newer one once.
func (c *Checker) checkRelease(ctx context.Context, s Snapshot, seen Tracking, repos []Repository, cache map[sourceKey]fetched) {
	k := ReleaseKey{s.ClusterID, s.Namespace, s.Release}
	prev := CheckState{}
	if seen.State != nil {
		prev = *seen.State
	}
	link := seen.Link
	var newLink *Link // a match to save with this check
	if link == nil {
		if prev.Status == StatusUnlinked {
			return
		}
		winner, cands, repoErr := matchRepositories(ctx, func(ctx context.Context, l *Link) ([]string, error) {
			return c.versions(ctx, l, cache)
		}, repos, s)
		var err error
		if winner == nil && len(cands) == 0 {
			mctx, cancel := context.WithTimeout(ctx, fetchTimeout)
			winner, cands, err = Match(mctx, c.ah, s)
			cancel()
			if err == nil && winner == nil && len(cands) == 0 {
				err = repoErr // every repository failed: unreachable, not none
			}
		}
		var st CheckState
		switch {
		case ctx.Err() != nil:
			return
		case err != nil: // any Artifact Hub failure, its rate limit included, or every repository down
			st = CheckState{Status: StatusUnreachable, Latest: prev.Latest, Candidates: prev.Candidates}
		case winner != nil:
			newLink, link = winner, winner
		case len(cands) > 0:
			st = CheckState{Status: StatusAmbiguous, Candidates: cands}
		default:
			st = CheckState{Status: StatusNone}
		}
		if link == nil {
			st.LastNotified = prev.LastNotified
			c.commit(ctx, k, seen, nil, st, nil)
			return
		}
	}

	st := CheckState{Status: StatusLinked, Latest: prev.Latest, LastNotified: prev.LastNotified}
	versions, err := c.versions(ctx, link, cache)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		st.Status, st.Detail = StatusError, err.Error()
		if errors.Is(err, ErrUnreachable) || errors.Is(err, context.DeadlineExceeded) {
			st.Status = StatusUnreachable
		}
		c.commit(ctx, k, seen, newLink, st, nil)
		return
	}
	if len(versions) == 0 { // wrong repository or renamed chart: never "up to date"
		st.Status, st.Latest = StatusError, ""
		st.Detail = fmt.Sprintf("chart %s not found in the source", link.Chart)
		c.commit(ctx, k, seen, newLink, st, nil)
		return
	}
	latest, newer, ok := Latest(s.ChartVersion, versions)
	if !ok {
		// Not comparable: show the newest release, announce nothing.
		latest, _, _ = Latest("0.0.0", versions)
		if latest == "0.0.0" {
			latest = ""
		}
		st.Detail = "the deployed chart version is not a semantic version"
	}
	st.Latest = latest
	var alert *notifications.Notification
	if ok && newer && !announced(latest, prev.LastNotified) {
		st.LastNotified = latest
		title := fmt.Sprintf("%s: chart %s %s available", s.Release, s.Chart, latest)
		if s.ClusterID != "" { // remote: say where, as the feed lists every cluster's alerts
			title += " on cluster " + cmp.Or(s.ClusterName, s.ClusterID)
		}
		alert = &notifications.Notification{
			Source:       notifications.SourceHelm,
			Severity:     notifications.SeverityInfo,
			Title:        title,
			Message:      fmt.Sprintf("Deployed %s. Source: %s.", s.ChartVersion, link.Ref),
			ResourceKind: "HelmRelease",
			ResourceNS:   s.Namespace,
			ResourceName: s.Release,
			ResourceUID:  s.Chart + "@" + latest,
			ClusterID:    s.ClusterID,
		}
	}
	c.commit(ctx, k, seen, newLink, st, alert)
}

// commit saves the outcome, then emits alert if the save went through.
// Saving first means a version is announced at most once: a failed or
// refused save (a user or another checker changed the release) sends
// nothing, and a crash between the two loses the alert rather than
// repeating it.
func (c *Checker) commit(ctx context.Context, k ReleaseKey, seen Tracking, link *Link, st CheckState, alert *notifications.Notification) {
	saved, err := c.store.CommitCheck(ctx, k, seen, link, st)
	if err != nil {
		c.logger.Warn("helm version check: saving failed", "cluster", k.ClusterID, "namespace", k.Namespace, "release", k.Release, "error", err)
		return
	}
	if !saved || alert == nil {
		return
	}
	ectx, cancel := context.WithTimeout(context.WithoutCancel(ctx), emitTimeout)
	defer cancel()
	c.notif.Emit(ectx, *alert)
}

// versions returns the versions link's source publishes, fetching each
// source once per pass.
func (c *Checker) versions(ctx context.Context, link *Link, cache map[sourceKey]fetched) ([]string, error) {
	key := sourceKey{link.Kind, link.Ref, link.Chart}
	if f, ok := cache[key]; ok {
		return f.versions, f.err
	}
	fctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	var f fetched
	var ah artifactHub
	if c.ah != nil { // keep a nil client a nil interface
		ah = c.ah
	}
	var src *resolvedSource
	if src, f.err = resolveSource(fctx, c.repos, ah, link.Kind, link.Ref); f.err == nil {
		f.versions, f.err = src.versions(fctx, link.Chart)
	}
	if ctx.Err() == nil { // a cancelled pass caches nothing it would reuse
		cache[key] = f
	}
	return f.versions, f.err
}
