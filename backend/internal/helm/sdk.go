package helm

import (
	"context"
	"log/slog"

	"helm.sh/helm/v4/pkg/action"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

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
