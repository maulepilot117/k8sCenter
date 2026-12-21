package helm

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/chart"
	"helm.sh/helm/v4/pkg/kube"
	"helm.sh/helm/v4/pkg/release"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// Apply as the field manager the Helm CLI uses (cmd/helm sets the same), so a
// release the CLI installed upgrades without SSA conflicts; left unset, Helm
// names the manager after our binary and every field the chart changes conflicts.
func init() { kube.ManagedFieldsManager = "helm" }

// RESTConfigs yields a rest.Config that acts as the signed-in user on a
// cluster; *k8s.ClusterRouter implements it.
type RESTConfigs interface {
	RESTConfigForCluster(ctx context.Context, clusterID, username string, groups []string) (*rest.Config, error)
}

// restGetter serves the Helm SDK from one fixed, already-impersonating
// rest.Config, so Helm never reads a kubeconfig or the process identity.
type restGetter struct {
	cfg       *rest.Config
	namespace string
}

var _ genericclioptions.RESTClientGetter = (*restGetter)(nil)

func newRESTGetter(cfg *rest.Config, namespace string) *restGetter {
	return &restGetter{cfg: cfg, namespace: namespace}
}

func (g *restGetter) ToRESTConfig() (*rest.Config, error) { return rest.CopyConfig(g.cfg), nil }

func (g *restGetter) ToDiscoveryClient() (discovery.CachedDiscoveryInterface, error) {
	dc, err := discovery.NewDiscoveryClientForConfig(rest.CopyConfig(g.cfg))
	if err != nil {
		return nil, err
	}
	return memory.NewMemCacheClient(dc), nil
}

func (g *restGetter) ToRESTMapper() (meta.RESTMapper, error) {
	dc, err := g.ToDiscoveryClient()
	if err != nil {
		return nil, err
	}
	return restmapper.NewDeferredDiscoveryRESTMapper(dc), nil
}

// ToRawKubeConfigLoader reports the target namespace and nothing else.
func (g *restGetter) ToRawKubeConfigLoader() clientcmd.ClientConfig {
	return clientcmd.NewDefaultClientConfig(*clientcmdapi.NewConfig(),
		&clientcmd.ConfigOverrides{Context: clientcmdapi.Context{Namespace: g.namespace}})
}

// newActionConfig returns a Helm action configuration over cfg, storing
// release state in Secrets of namespace.
func newActionConfig(cfg *rest.Config, namespace string, logger *slog.Logger) (*action.Configuration, error) {
	ac := action.NewConfiguration()
	if err := ac.Init(newRESTGetter(cfg, namespace), namespace, "secret"); err != nil {
		return nil, err
	}
	if logger != nil {
		ac.SetLogger(logger.Handler())
	}
	return ac, nil
}

const (
	// sdkWaitTimeout is how long an install, upgrade or rollback waits for its
	// resources to become ready.
	sdkWaitTimeout = 5 * time.Minute
	maxHistory     = 10
)

// releaseOps is the Helm SDK over one request's impersonating REST config.
// Revision 0 means the latest.
type releaseOps interface {
	current(ctx context.Context, name string, revision int) (*releasev1.Release, error)
	dryRunUpgrade(ctx context.Context, name string, ch chart.Charter, vals map[string]any) (*releasev1.Release, error)
	upgrade(ctx context.Context, name string, ch chart.Charter, vals map[string]any) error
	rollback(ctx context.Context, name string, revision int) error
	dryRunInstall(ctx context.Context, name string, ch chart.Charter, vals map[string]any) (*releasev1.Release, error)
	install(ctx context.Context, name string, ch chart.Charter, vals map[string]any) error
	uninstall(ctx context.Context, name string) error
}

// sdkOps is releaseOps over one action.Configuration, never shared across requests.
type sdkOps struct {
	cfg       *action.Configuration
	namespace string
}

func newSDKOps(cfg *rest.Config, namespace string, logger *slog.Logger) (releaseOps, error) {
	ac, err := newActionConfig(cfg, namespace, logger)
	if err != nil {
		return nil, err
	}
	return &sdkOps{cfg: ac, namespace: namespace}, nil
}

func asV1(r release.Releaser, err error) (*releasev1.Release, error) {
	if err != nil {
		return nil, err
	}
	rel, ok := r.(*releasev1.Release)
	if !ok {
		return nil, fmt.Errorf("unsupported release type %T", r)
	}
	return rel, nil
}

func (o *sdkOps) current(_ context.Context, name string, revision int) (*releasev1.Release, error) {
	g := action.NewGet(o.cfg)
	g.Version = revision
	return asV1(g.Run(name))
}

func (o *sdkOps) newUpgrade() *action.Upgrade {
	u := action.NewUpgrade(o.cfg)
	u.Namespace = o.namespace
	u.ResetValues = true // the new chart's defaults under the reviewed values, never ReuseValues
	u.ServerSideApply = "auto"
	return u
}

func (o *sdkOps) dryRunUpgrade(ctx context.Context, name string, ch chart.Charter, vals map[string]any) (*releasev1.Release, error) {
	u := o.newUpgrade()
	u.DryRunStrategy = action.DryRunServer
	return asV1(u.RunWithContext(ctx, name, ch, vals))
}

func (o *sdkOps) upgrade(ctx context.Context, name string, ch chart.Charter, vals map[string]any) error {
	u := o.newUpgrade()
	u.WaitStrategy, u.Timeout, u.MaxHistory = kube.StatusWatcherStrategy, sdkWaitTimeout, maxHistory
	_, err := u.RunWithContext(ctx, name, ch, vals)
	return err
}

func (o *sdkOps) rollback(_ context.Context, name string, revision int) error {
	rb := action.NewRollback(o.cfg)
	rb.Version, rb.ServerSideApply = revision, "auto"
	rb.WaitStrategy, rb.Timeout, rb.MaxHistory = kube.StatusWatcherStrategy, sdkWaitTimeout, maxHistory
	return rb.Run(name)
}

// newInstall never creates the namespace, replaces a release or adopts
// objects another owner holds: the user installs only into what exists.
func (o *sdkOps) newInstall(name string) *action.Install {
	i := action.NewInstall(o.cfg)
	i.Namespace, i.ReleaseName = o.namespace, name
	i.ServerSideApply, i.CreateNamespace, i.Replace, i.TakeOwnership = true, false, false, false
	return i
}

func (o *sdkOps) dryRunInstall(ctx context.Context, name string, ch chart.Charter, vals map[string]any) (*releasev1.Release, error) {
	i := o.newInstall(name)
	i.DryRunStrategy = action.DryRunServer
	return asV1(i.RunWithContext(ctx, ch, vals))
}

// uninstall removes the release and its whole history, waiting for its
// resources to go. Uninstall.Run takes no context: a shutdown cannot cancel
// it, and it ends at its own Timeout.
func (o *sdkOps) uninstall(_ context.Context, name string) error {
	u := action.NewUninstall(o.cfg)
	u.KeepHistory = false
	u.WaitStrategy, u.Timeout = kube.StatusWatcherStrategy, sdkWaitTimeout
	_, err := u.Run(name)
	return err
}

func (o *sdkOps) install(ctx context.Context, name string, ch chart.Charter, vals map[string]any) error {
	i := o.newInstall(name)
	i.WaitStrategy, i.Timeout = kube.StatusWatcherStrategy, sdkWaitTimeout
	_, err := i.RunWithContext(ctx, ch, vals)
	return err
}
