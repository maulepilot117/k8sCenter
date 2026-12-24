// Command ai-worker polls the private backend using its mounted identity.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/kubecenter/kubecenter/internal/ai/worker"
)

const (
	tlsDir = "/etc/kubecenter/ai-tls/"
	usage  = "Usage: ai-worker\nRequires AI_BACKEND_HOST, AI_WORKER_ID, AI_POOL and ca.crt, tls.crt, tls.key in " + tlsDir
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--help" {
		fmt.Println(usage)
		return
	}
	if len(os.Args) != 1 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	if err := run(); err != nil {
		// No peer responses, environment values or credentials in logs.
		fmt.Fprintln(os.Stderr, "Unable to start AI worker. Check identity and pool configuration.")
		os.Exit(1)
	}
}

func run() error {
	cert, err := tls.LoadX509KeyPair(tlsDir+"tls.crt", tlsDir+"tls.key")
	if err != nil {
		return err
	}
	ca, err := os.ReadFile(tlsDir + "ca.crt")
	if err != nil {
		return err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return fmt.Errorf("invalid AI worker trust bundle")
	}
	client, err := worker.NewClient(os.Getenv("AI_BACKEND_HOST"), os.Getenv("AI_WORKER_ID"), &tls.Config{
		Certificates: []tls.Certificate{cert}, RootCAs: roots,
	})
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err = worker.Run(ctx, client, os.Getenv("AI_POOL"))
	if ctx.Err() != nil {
		return nil
	}
	return err
}
