package provider

import (
	"bytes"
	"context"
	"encoding/pem"
	"net/http"

	"github.com/kubecenter/kubecenter/internal/ai"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/jwt"
)

func vertexToken(ctx context.Context, id ai.CloudIdentity, key []byte, client *http.Client) (string, error) {
	if client == nil || client.Transport == nil || id.Principal == "" {
		return "", ErrAuthentication
	}
	// Accept just the RSA PEM. Never load a credentials document or its token URI.
	key = bytes.TrimSpace(key)
	block, rest := pem.Decode(key)
	if block == nil || !bytes.HasPrefix(key, []byte("-----BEGIN ")) || len(rest) != 0 ||
		(block.Type != "PRIVATE KEY" && block.Type != "RSA PRIVATE KEY") {
		return "", ErrAuthentication
	}
	defer clear(block.Bytes)
	config := jwt.Config{
		Email:      id.Principal,
		PrivateKey: block.Bytes,
		TokenURL:   "https://oauth2.googleapis.com/token",
		Scopes:     []string{"https://www.googleapis.com/auth/cloud-platform"},
	}
	return cloudAccessToken(config.TokenSource(context.WithValue(ctx, oauth2.HTTPClient, client)).Token())
}
