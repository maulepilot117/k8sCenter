// Package oidctest is a minimal in-process OpenID Connect provider for
// tests: discovery, an authorization endpoint that redirects straight back
// with a code, a PKCE-checking token endpoint that issues RS256 ID tokens,
// and a JWKS endpoint. It is test-only; nothing in production imports it.
//
// It must not import the auth package, so auth's own in-package tests can
// use it.
package oidctest

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"
)

// DefaultSubject is the "sub" of ID tokens unless claims override it.
const DefaultSubject = "alice"

const keyID = "oidctest-key"

// IdP is an in-process OpenID Connect provider.
type IdP struct {
	// URL is the issuer URL (the test server's base URL).
	URL string
	// ClientID is the audience of issued ID tokens.
	ClientID string
	// RedirectURI is the client's registered redirect URI. As at a real
	// IdP, an authorization request naming any other redirect_uri is
	// refused, so the authorization endpoint never redirects to a URL taken
	// from the request.
	RedirectURI string

	key *rsa.PrivateKey

	mu            sync.Mutex
	claims        map[string]any
	codes         map[string]authorization
	lastAuthorize url.Values
}

type authorization struct {
	nonce     string
	challenge string
	claims    map[string]any
}

// New starts an IdP for a client registered with clientID and
// redirectURI; it is closed when the test ends.
func New(t testing.TB, clientID, redirectURI string) *IdP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generating IdP key: %v", err)
	}
	idp := &IdP{ClientID: clientID, RedirectURI: redirectURI, key: key, codes: make(map[string]authorization)}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", idp.discovery)
	mux.HandleFunc("GET /authorize", idp.authorize)
	mux.HandleFunc("POST /token", idp.token)
	mux.HandleFunc("GET /jwks", idp.jwks)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	idp.URL = srv.URL
	return idp
}

// SetClaims sets claims for ID tokens from later authorizations, on top of
// the defaults (iss, aud, sub, iat, exp, nonce, and auth_time set to the
// time of issue). A nil value removes that claim.
func (i *IdP) SetClaims(claims map[string]any) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.claims = claims
}

// LastAuthorizeQuery returns the query of the most recent authorization
// request.
func (i *IdP) LastAuthorizeQuery() url.Values {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.lastAuthorize
}

// Authorize sends the browser's request for authURL and returns the code
// and state the IdP redirects back with, as if the user signed in.
func (i *IdP) Authorize(t testing.TB, authURL string) (code, state string) {
	t.Helper()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Get(authURL)
	if err != nil {
		t.Fatalf("authorize: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("authorize: status %d, want 302", resp.StatusCode)
	}
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("authorize: bad redirect: %v", err)
	}
	return loc.Query().Get("code"), loc.Query().Get("state")
}

func (i *IdP) discovery(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]any{
		"issuer":                                i.URL,
		"authorization_endpoint":                i.URL + "/authorize",
		"token_endpoint":                        i.URL + "/token",
		"jwks_uri":                              i.URL + "/jwks",
		"response_types_supported":              []string{"code"},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": []string{"RS256"},
	})
}

func (i *IdP) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("client_id") != i.ClientID || q.Get("redirect_uri") != i.RedirectURI {
		http.Error(w, "bad authorization request", http.StatusBadRequest)
		return
	}
	redirect, err := url.Parse(i.RedirectURI)
	if err != nil {
		http.Error(w, "bad registered redirect URI", http.StatusInternalServerError)
		return
	}
	code := randomHex()

	i.mu.Lock()
	i.codes[code] = authorization{nonce: q.Get("nonce"), challenge: q.Get("code_challenge"), claims: maps.Clone(i.claims)}
	i.lastAuthorize = q
	i.mu.Unlock()

	back := redirect.Query()
	back.Set("code", code)
	back.Set("state", q.Get("state"))
	redirect.RawQuery = back.Encode()
	http.Redirect(w, r, redirect.String(), http.StatusFound)
}

func (i *IdP) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	i.mu.Lock()
	auth, ok := i.codes[r.PostForm.Get("code")]
	delete(i.codes, r.PostForm.Get("code")) // codes are single-use
	i.mu.Unlock()
	if !ok {
		writeTokenError(w, "invalid_grant")
		return
	}
	if auth.challenge != "" {
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		if base64.RawURLEncoding.EncodeToString(sum[:]) != auth.challenge {
			writeTokenError(w, "invalid_grant")
			return
		}
	}

	now := time.Now()
	claims := map[string]any{
		"iss":       i.URL,
		"aud":       i.ClientID,
		"sub":       DefaultSubject,
		"iat":       now.Unix(),
		"exp":       now.Add(time.Hour).Unix(),
		"auth_time": now.Unix(),
		"nonce":     auth.nonce,
	}
	for k, v := range auth.claims {
		if v == nil {
			delete(claims, k)
			continue
		}
		claims[k] = v
	}
	idToken, err := i.sign(claims)
	if err != nil {
		http.Error(w, "signing failed", http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{
		"access_token": randomHex(),
		"token_type":   "Bearer",
		"expires_in":   3600,
		"id_token":     idToken,
	})
}

func (i *IdP) jwks(w http.ResponseWriter, _ *http.Request) {
	pub := i.key.PublicKey
	writeJSON(w, map[string]any{"keys": []map[string]any{{
		"kty": "RSA",
		"kid": keyID,
		"alg": "RS256",
		"use": "sig",
		"n":   base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
		"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
	}}})
}

// sign returns claims as a compact RS256 JWS.
func (i *IdP) sign(claims map[string]any) (string, error) {
	header, err := json.Marshal(map[string]string{"alg": "RS256", "kid": keyID, "typ": "JWT"})
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	input := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload)
	digest := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(rand.Reader, i.key, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

func randomHex() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func writeTokenError(w http.ResponseWriter, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code})
}
