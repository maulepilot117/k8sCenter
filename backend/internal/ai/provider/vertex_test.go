package provider

import (
	"encoding/pem"
	"net/http"
	"testing"

	"github.com/kubecenter/kubecenter/internal/ai"
)

func TestVertexRejectsPrefixedPEMBeforeExchange(t *testing.T) {
	client := &http.Client{Transport: oauthTestTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("malformed key reached the issuer")
		return nil, nil
	})}
	id := ai.CloudIdentity{Principal: "agent@example-project.iam.gserviceaccount.com"}
	for _, label := range []string{"PRIVATE KEY", "RSA PRIVATE KEY"} {
		bad := pem.EncodeToMemory(&pem.Block{Type: label, Bytes: []byte("invalid DER")})
		if ValidVertexPEM(bad) {
			t.Fatal("malformed DER passed local validation")
		}
		if got, err := vertexToken(t.Context(), id, bad, client); got != "" || err != ErrAuthentication {
			t.Fatal("malformed DER passed token validation")
		}
	}
	key := append([]byte("unexpected\n"), vertexTestKey(t)...)
	if ValidVertexPEM(key) {
		t.Fatal("prefixed PEM passed local validation")
	}
	if got, err := vertexToken(t.Context(), id, key, client); got != "" || err != ErrAuthentication {
		t.Fatal("prefixed PEM passed token validation")
	}
}
