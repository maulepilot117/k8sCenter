package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/kubecenter/kubecenter/internal/accessagent"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func main() {
	var cfg accessagent.Config
	var scopes string
	flag.StringVar(&cfg.InstallationID, "installation-id", "", "hub installation UUID")
	flag.StringVar(&cfg.TargetID, "target-id", "", "target registry identifier")
	flag.StringVar(&cfg.Generation, "generation", "", "local or canonical UTC generation")
	flag.StringVar(&cfg.Marker, "marker", "", "kube-system namespace UID")
	flag.StringVar(&cfg.Origin, "origin", "", "registered Kubernetes API HTTPS origin")
	flag.StringVar(&cfg.HubURL, "hub-url", "", "access service HTTPS origin")
	flag.StringVar(&cfg.ClientCert, "client-cert", "/etc/kc-access/tls.crt", "agent certificate file")
	flag.StringVar(&cfg.ClientKey, "client-key", "/etc/kc-access/tls.key", "agent private key file")
	flag.StringVar(&cfg.HubCA, "hub-ca", "/etc/kc-access/ca.crt", "hub CA file")
	flag.StringVar(&scopes, "namespaces", "", "comma-separated approved namespaces")
	flag.BoolVar(&cfg.ClusterScope, "cluster-scope", false, "reserved, must be false")
	flag.Parse()
	cfg.Namespaces = strings.Split(scopes, ",")
	kubeConfig, err := rest.InClusterConfig()
	if err != nil {
		log.Fatal("in-cluster credentials required")
	}
	kubeConfig.QPS, kubeConfig.Burst = 100, 100
	kubeConfig.UserAgent = "kc-access-agent"
	kubeConfig.WarningHandler = rest.NoWarnings{}
	kube, err := kubernetes.NewForConfig(kubeConfig)
	if err != nil {
		log.Fatal("cannot initialize Kubernetes client")
	}
	agent, err := accessagent.New(cfg, kube)
	if err != nil {
		log.Fatal("invalid access agent configuration")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	agent.Run(ctx)
}
