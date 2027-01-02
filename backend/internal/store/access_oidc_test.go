package store

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/auth/oidctest"
)

func TestAccessOIDCState(t *testing.T) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	m, pool := migrationScratchDB(t)
	for _, v := range []uint{72, 73, 72, 73} {
		must(m.Migrate(v))
	}
	const key = "test-key"
	const user = "oidc:corp:" + oidctest.DefaultSubject
	idp := oidctest.New(t, "hub", "http://hub.test/callback")
	provider := func(flows *auth.OIDCStateStore) *auth.OIDCProvider {
		t.Helper()
		p, err := auth.NewOIDCProvider(ctx, auth.OIDCProviderConfig{ID: "corp", IssuerURL: idp.URL, ClientID: idp.ClientID,
			ClientSecret: "secret", RedirectURL: idp.RedirectURI}, flows, slog.New(slog.NewTextHandler(io.Discard, nil)))
		must(err)
		return p
	}
	// Start both flows, shut down the issuing process's connection pool, and
	// exchange real test-provider codes through a freshly constructed provider.
	first, err := pgxpool.NewWithConfig(ctx, pool.Config())
	must(err)
	defer first.Close()
	old := NewAccessOIDCStateStore(first, key)
	issuer := provider(old)
	loginURL, err := issuer.LoginRedirect()
	must(err)
	stepURL, binder, err := issuer.StepUpRedirect("sid", user, "/settings/access")
	must(err)
	first.Close()
	if url, err := issuer.LoginRedirect(); err == nil || url != "" {
		t.Fatal("sign-in redirect despite failed write")
	}
	if url, value, err := issuer.StepUpRedirect("sid", user, ""); err == nil || url != "" || value != "" {
		t.Fatal("step-up redirect despite failed write")
	}
	flows := NewAccessOIDCStateStore(pool, key)
	receiver := provider(flows)
	loginCode, loginState := idp.Authorize(t, loginURL)
	if _, ok := old.PeekKind(loginState); ok {
		t.Fatal("lookup fell back to memory")
	}
	if _, err = old.Consume(loginState); err == nil {
		t.Fatal("outage allowed callback")
	}
	if kind, ok := flows.PeekKind(loginState); !ok || kind != auth.OIDCFlowLogin {
		t.Fatal("login state not restored")
	}
	login, err := flows.Consume(loginState)
	must(err)
	signed, err := receiver.HandleCallback(ctx, loginCode, login)
	must(err)
	if signed.ID != user {
		t.Fatal("wrong sign-in subject")
	}
	code, state := idp.Authorize(t, stepURL)
	if kind, ok := flows.PeekKind(state); !ok || kind != auth.OIDCFlowStepUp {
		t.Fatal("step-up state not restored")
	}
	step, err := flows.Consume(state)
	must(err)
	if step.SessionID != "sid" || step.ReturnPath != "/settings/access" {
		t.Fatal("lost step-up session or return path")
	}
	if _, err = receiver.HandleCallback(ctx, code, step); !errors.Is(err, auth.ErrOIDCFlowKind) {
		t.Fatal("step-up treated as login")
	}
	confirmed, err := receiver.HandleStepUpCallback(ctx, code, step, binder)
	must(err)
	if confirmed.ID != user {
		t.Fatal("wrong step-up subject")
	}
	if _, err = flows.Consume(state); err == nil {
		t.Fatal("state replay succeeded")
	}

	flow := auth.OIDCFlowState{State: "sensitive-state", ProviderID: "corp", Nonce: "sensitive-nonce", PKCEVerifier: "sensitive-verifier", CreatedAt: time.Now().UTC()}
	must(flows.Store(flow))
	if flows.Store(flow) == nil {
		t.Fatal("duplicate state replaced pending flow")
	}
	var digest, sealed []byte
	must(pool.QueryRow(ctx, "SELECT fingerprint,encrypted_flow FROM access_oidc_flows").Scan(&digest, &sealed))
	expected := sha256.Sum256([]byte(flow.State))
	if !bytes.Equal(expected[:], digest) {
		t.Fatal("wrong lookup fingerprint")
	}
	for _, value := range []string{flow.State, flow.Nonce, flow.PKCEVerifier} {
		if bytes.Contains(sealed, []byte(value)) {
			t.Fatal("sensitive flow material stored in plaintext")
		}
	}
	other, err := pgxpool.NewWithConfig(ctx, pool.Config())
	must(err)
	defer other.Close()
	replica := NewAccessOIDCStateStore(other, key)
	if _, ok := NewAccessOIDCStateStore(other, "wrong-key").PeekKind(flow.State); ok {
		t.Fatal("decryption failure accepted")
	}
	start := make(chan struct{})
	done := make(chan *auth.OIDCFlowState, 2)
	for _, store := range []*auth.OIDCStateStore{replica, flows} {
		go func() { <-start; result, _ := store.Consume(flow.State); done <- result }()
	}
	close(start)
	a, b := <-done, <-done
	if (a == nil) == (b == nil) {
		t.Fatal("expected exactly one callback winner")
	}
	if a == nil {
		a = b
	}
	if *a != flow {
		t.Fatal("incomplete restored state")
	}

	must(flows.Store(flow))
	_, err = pool.Exec(ctx, "UPDATE access_oidc_flows SET expires_at=now()")
	must(err)
	if _, ok := replica.PeekKind(flow.State); ok {
		t.Fatal("expired flow routed")
	}
	if _, err = replica.Consume(flow.State); err == nil {
		t.Fatal("expired flow consumed")
	}
	must(flows.Store(flow))
	_, err = pool.Exec(ctx, "UPDATE access_oidc_flows SET expires_at=now()")
	must(err)
	flows.StartCleanup(ctx, 5*time.Millisecond)
	deadline := time.Now().Add(2 * time.Second)
	for {
		var n int
		must(pool.QueryRow(ctx, "SELECT count(*) FROM access_oidc_flows").Scan(&n))
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("expired entries not pruned")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
