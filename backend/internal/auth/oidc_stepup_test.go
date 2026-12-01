package auth

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/url"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/auth/oidctest"
)

const testOIDCProvider = "corp"

// newTestOIDCProvider returns a provider discovered from an in-process IdP,
// and the state store its flows go to.
func newTestOIDCProvider(t *testing.T) (*OIDCProvider, *oidctest.IdP, *OIDCStateStore) {
	t.Helper()
	idp := oidctest.New(t, "k8scenter", "http://k8scenter.test/api/v1/auth/oidc/corp/callback")
	store := NewOIDCStateStore()
	p, err := NewOIDCProvider(context.Background(), OIDCProviderConfig{
		ID:           testOIDCProvider,
		IssuerURL:    idp.URL,
		ClientID:     "k8scenter",
		ClientSecret: "secret",
		RedirectURL:  "http://k8scenter.test/api/v1/auth/oidc/corp/callback",
	}, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("NewOIDCProvider: %v", err)
	}
	return p, idp, store
}

// aliceID is the user id of the IdP's default subject.
var aliceID = oidcUserID(testOIDCProvider, oidctest.DefaultSubject)

// startStepUp starts a step-up flow for alice, has the IdP sign in with
// claims, and returns the consumed flow, its code and the binder.
func startStepUp(t *testing.T, p *OIDCProvider, idp *oidctest.IdP, store *OIDCStateStore, claims map[string]any) (*OIDCFlowState, string, string) {
	t.Helper()
	authURL, binder, err := p.StepUpRedirect("sid-1", aliceID, "")
	if err != nil {
		t.Fatalf("StepUpRedirect: %v", err)
	}
	idp.SetClaims(claims)
	code, state := idp.Authorize(t, authURL)
	flow, err := store.Consume(state)
	if err != nil {
		t.Fatalf("Consume: %v", err)
	}
	return flow, code, binder
}

func TestStepUpRedirect(t *testing.T) {
	p, _, store := newTestOIDCProvider(t)

	authURL, binder, err := p.StepUpRedirect("sid-1", aliceID, "/settings")
	if err != nil {
		t.Fatalf("StepUpRedirect: %v", err)
	}
	u, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	q := u.Query()
	for param, want := range map[string]string{"prompt": "login", "max_age": "0", "code_challenge_method": "S256"} {
		if got := q.Get(param); got != want {
			t.Errorf("%s = %q, want %q", param, got, want)
		}
	}
	if q.Get("nonce") == "" || q.Get("code_challenge") == "" {
		t.Error("authorization URL is missing nonce or PKCE challenge")
	}
	if len(binder) != 64 {
		t.Errorf("binder length = %d, want 64 hex characters", len(binder))
	}

	flow, err := store.Consume(q.Get("state"))
	if err != nil {
		t.Fatalf("Consume: %v", err)
	}
	if flow.Kind != OIDCFlowStepUp || flow.SessionID != "sid-1" || flow.Subject != aliceID ||
		flow.ReturnPath != "/settings" || flow.ProviderID != testOIDCProvider {
		t.Errorf("stored flow = %+v", flow)
	}
	if flow.BinderHash != hashStepUpBinder(binder) || flow.BinderHash == binder {
		t.Error("flow must store the binder's hash, not the binder")
	}
}

func TestStepUpRedirect_Refusals(t *testing.T) {
	p, _, _ := newTestOIDCProvider(t)
	for name, tc := range map[string]struct{ sid, subject string }{
		"no session":         {"", aliceID},
		"other provider":     {"sid-1", "oidc:other:alice"},
		"local user":         {"sid-1", "local:1"},
		"provider, no sub":   {"sid-1", "oidc:corp:"},
		"prefix of provider": {"sid-1", "oidc:corpx:alice"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, err := p.StepUpRedirect(tc.sid, tc.subject, ""); err == nil {
				t.Error("StepUpRedirect succeeded, want error")
			}
		})
	}
}

func TestHandleStepUpCallback(t *testing.T) {
	p, idp, store := newTestOIDCProvider(t)

	t.Run("fresh sign-in by the same subject", func(t *testing.T) {
		flow, code, binder := startStepUp(t, p, idp, store, nil)
		user, err := p.HandleStepUpCallback(context.Background(), code, flow, binder)
		if err != nil {
			t.Fatalf("HandleStepUpCallback: %v", err)
		}
		if user.ID != aliceID {
			t.Errorf("user.ID = %q, want %q", user.ID, aliceID)
		}
	})

	failures := map[string]struct {
		claims map[string]any
		binder func(real string) string
		want   error
	}{
		"different subject":          {claims: map[string]any{"sub": "mallory"}, want: ErrStepUpSubjectMismatch},
		"sign-in before the request": {claims: map[string]any{"auth_time": time.Now().Add(-time.Hour).Unix()}, want: ErrStepUpAuthTimeStale},
		"no auth_time":               {claims: map[string]any{"auth_time": nil}, want: ErrStepUpAuthTimeMissing},
		"no binder":                  {binder: func(string) string { return "" }, want: ErrStepUpBinderMismatch},
		"another browser's binder":   {binder: func(string) string { return "0123456789abcdef" }, want: ErrStepUpBinderMismatch},
	}
	for name, tc := range failures {
		t.Run(name, func(t *testing.T) {
			flow, code, binder := startStepUp(t, p, idp, store, tc.claims)
			if tc.binder != nil {
				binder = tc.binder(binder)
			}
			_, err := p.HandleStepUpCallback(context.Background(), code, flow, binder)
			if !errors.Is(err, tc.want) {
				t.Errorf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

// A flow of one kind never completes on the other kind's branch.
func TestOIDCCallback_FlowKindsDoNotCross(t *testing.T) {
	p, idp, store := newTestOIDCProvider(t)

	t.Run("step-up state on the sign-in branch", func(t *testing.T) {
		flow, code, _ := startStepUp(t, p, idp, store, nil)
		if _, err := p.HandleCallback(context.Background(), code, flow); !errors.Is(err, ErrOIDCFlowKind) {
			t.Errorf("err = %v, want ErrOIDCFlowKind", err)
		}
	})

	t.Run("sign-in state on the step-up branch", func(t *testing.T) {
		authURL, err := p.LoginRedirect()
		if err != nil {
			t.Fatalf("LoginRedirect: %v", err)
		}
		code, state := idp.Authorize(t, authURL)
		flow, err := store.Consume(state)
		if err != nil {
			t.Fatalf("Consume: %v", err)
		}
		// Even with the binder field forged onto the sign-in flow, the kind
		// check refuses it.
		flow.BinderHash = hashStepUpBinder("b")
		if _, err := p.HandleStepUpCallback(context.Background(), code, flow, "b"); !errors.Is(err, ErrOIDCFlowKind) {
			t.Errorf("err = %v, want ErrOIDCFlowKind", err)
		}
	})
}

// The sign-in path still works after the step-up refactor, and does not
// ask the IdP to force a new sign-in.
func TestOIDCLogin_StillSignsIn(t *testing.T) {
	p, idp, store := newTestOIDCProvider(t)
	authURL, err := p.LoginRedirect()
	if err != nil {
		t.Fatalf("LoginRedirect: %v", err)
	}
	idp.SetClaims(map[string]any{"email": "alice@example.com", "email_verified": true})
	code, state := idp.Authorize(t, authURL)
	if q := idp.LastAuthorizeQuery(); q.Get("prompt") != "" || q.Get("max_age") != "" {
		t.Errorf("sign-in asked for prompt=%q max_age=%q, want neither", q.Get("prompt"), q.Get("max_age"))
	}
	flow, err := store.Consume(state)
	if err != nil {
		t.Fatalf("Consume: %v", err)
	}
	user, err := p.HandleCallback(context.Background(), code, flow)
	if err != nil {
		t.Fatalf("HandleCallback: %v", err)
	}
	if user.ID != aliceID || user.KubernetesUsername != "alice@example.com" {
		t.Errorf("user = %+v", user)
	}
}
