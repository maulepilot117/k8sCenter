package provider

import (
	"bytes"
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"net/http"

	"github.com/kubecenter/kubecenter/internal/ai"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/jwt"
)

// ValidVertexPEM checks the same local RSA key as the token exchange
// without contacting the issuer.
func ValidVertexPEM(key []byte) bool {
	der := vertexKey(key)
	defer clear(der)
	return len(der) != 0
}

func vertexKey(key []byte) []byte {
	// Accept just the RSA PEM. Never load a credentials document or its token URI.
	key = bytes.TrimSpace(key)
	if !bytes.HasPrefix(key, []byte("-----BEGIN ")) {
		return nil
	}
	block, rest := pem.Decode(key)
	if block == nil {
		return nil
	}
	if len(rest) != 0 || len(block.Headers) != 0 || !bytes.HasPrefix(key, []byte("-----BEGIN "+block.Type+"-----")) {
		clear(block.Bytes)
		return nil
	}
	switch block.Type {
	case "RSA PRIVATE KEY":
		if _, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
			return block.Bytes
		}
	case "PRIVATE KEY":
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if _, ok := parsed.(*rsa.PrivateKey); err == nil && ok {
			return block.Bytes
		}
	}
	clear(block.Bytes)
	return nil
}

func vertexToken(ctx context.Context, id ai.CloudIdentity, key []byte, client *http.Client) (string, error) {
	if client == nil || client.Transport == nil || id.Principal == "" {
		return "", ErrAuthentication
	}
	der := vertexKey(key)
	if len(der) == 0 {
		return "", ErrAuthentication
	}
	defer clear(der)
	config := jwt.Config{
		Email:      id.Principal,
		PrivateKey: der,
		TokenURL:   "https://oauth2.googleapis.com/token",
		Scopes:     []string{"https://www.googleapis.com/auth/cloud-platform"},
	}
	return cloudAccessToken(config.TokenSource(context.WithValue(ctx, oauth2.HTTPClient, client)).Token())
}
