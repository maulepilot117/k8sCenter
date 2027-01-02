package k8s

import (
	"context"
	"errors"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/kubecenter/kubecenter/internal/store"
)

// RegistrationPin verifies the initial request identity while the first
// credential is still valid. Only use a client with verified TLS.
func RegistrationPin(ctx context.Context, client kubernetes.Interface) (store.CredentialPin, error) {
	return credentialPin(ctx, client)
}

func credentialPin(ctx context.Context, client kubernetes.Interface) (store.CredentialPin, error) {
	principal, err := RequestIdentity(ctx, client)
	if err != nil {
		return store.CredentialPin{}, errors.New("request identity unavailable")
	}
	ns, err := client.CoreV1().Namespaces().Get(ctx, "kube-system", metav1.GetOptions{})
	if err != nil || ns.UID == "" {
		return store.CredentialPin{}, errors.New("target marker unavailable")
	}
	return store.CredentialPin{Marker: string(ns.UID), Username: principal.Username, UID: principal.UID}, nil
}

func identifyCredential(ctx context.Context, cfg *rest.Config) (store.CredentialPin, error) {
	cfg.Timeout = probeTimeout
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return store.CredentialPin{}, errors.New("credential client unavailable")
	}
	return credentialPin(ctx, cs)
}

// VerifyReplacement checks identity continuity independently of today's
// permissions. A rotation may legitimately narrow the impersonation list.
// The first rotation of a legacy target needs its original working token.
// Subsequent ones can use the persisted pin even after token expiry.
func (cr *ClusterRouter) VerifyReplacement(ctx context.Context, current *store.ClusterRecord, token string) (store.CredentialPin, error) {
	return cr.verifyReplacement(ctx, current, token, identifyCredential)
}

func (cr *ClusterRouter) verifyReplacement(ctx context.Context, current *store.ClusterRecord, token string, identify func(context.Context, *rest.Config) (store.CredentialPin, error)) (store.CredentialPin, error) {
	if current == nil || current.IsLocal || current.AllowInsecureTLS || len(current.CAData) == 0 || current.AuthType != "token" || token == "" {
		return store.CredentialPin{}, errors.New("verified token target required")
	}
	ca, err := store.Decrypt(current.CAData, cr.encryptionKey)
	if err != nil || len(ca) == 0 {
		return store.CredentialPin{}, errors.New("target CA unavailable")
	}
	expected := current.CredentialPin
	if expected == (store.CredentialPin{}) {
		oldToken, err := store.Decrypt(current.AuthData, cr.encryptionKey)
		if err != nil {
			return store.CredentialPin{}, errors.New("original token unavailable")
		}
		previous, err := cr.RegistrationConfig(ctx, current.APIServerURL, string(oldToken), ca, false)
		if err != nil {
			return store.CredentialPin{}, err
		}
		expected, err = identify(ctx, previous)
		if err != nil {
			return store.CredentialPin{}, err
		}
	}
	cfg, err := cr.RegistrationConfig(ctx, current.APIServerURL, token, ca, false)
	if err != nil {
		return store.CredentialPin{}, err
	}
	got, err := identify(ctx, cfg)
	if err != nil {
		return store.CredentialPin{}, err
	}
	if got != expected {
		return store.CredentialPin{}, errors.New("request identity or target marker changed")
	}
	return got, nil
}
