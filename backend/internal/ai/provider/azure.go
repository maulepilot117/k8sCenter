package provider

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/kubecenter/kubecenter/internal/ai"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"
)

func azureToken(ctx context.Context, id ai.CloudIdentity, key []byte, client *http.Client) (string, error) {
	if client == nil || client.Transport == nil || len(key) == 0 || id.Tenant == "" || id.Principal == "" {
		return "", ErrAuthentication
	}
	config := clientcredentials.Config{
		ClientID:     id.Principal,
		ClientSecret: string(key),
		TokenURL:     "https://login.microsoftonline.com/" + id.Tenant + "/oauth2/v2.0/token",
		Scopes:       []string{"https://ai.azure.com/.default"},
		AuthStyle:    oauth2.AuthStyleInParams, // Disable auto-detection and its second request.
	}
	return cloudAccessToken(config.Token(context.WithValue(ctx, oauth2.HTTPClient, client)))
}

// Both issuers return expiring bearer tokens. oauth2 treats a missing expiry as
// perpetual, and its retrieval errors may include the issuer's raw response.
func cloudAccessToken(token *oauth2.Token, err error) (string, error) {
	if failure, ok := errors.AsType[*oauth2.RetrieveError](err); ok && failure.Response != nil && failure.Response.StatusCode == http.StatusTooManyRequests {
		return "", ErrRateLimited
	}
	if err != nil || !token.Valid() || token.Expiry.IsZero() || !strings.EqualFold(token.Type(), "Bearer") ||
		strings.ContainsAny(token.AccessToken, " \t\r\n") {
		return "", ErrAuthentication
	}
	return token.AccessToken, nil
}
