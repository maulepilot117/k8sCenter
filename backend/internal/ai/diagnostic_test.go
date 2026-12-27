package ai

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestAnswerDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want DiagnosticCode
	}{
		{contract.ErrDispatchDenied, "access_denied"},
		{contract.ErrConnectionNotFound, "provider_unreachable"},
		{errActiveTimeout, "active_timeout"},
		{errOutputLimit, "output_limit"},
		{errProjection, "unsafe_content"},
		{errAnswerTooLarge, "answer_too_large"},
		{errScopeExpired, "scope_expired"},
		{ErrProviderAttempt, "delivery_uncertain"},
		{contract.ErrDispatchUnavailable, ""},
		{errors.New("unsafe_content"), ""},
	} {
		if got := diagnosticCode(fmt.Errorf("private canary: %w", tc.err)); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
	h := history{State: "denied"}
	h.diagnose(errProjection, "screen", "settled")
	for _, tc := range []struct {
		state string
		code  DiagnosticCode
		id    string
	}{
		{"running", h.DiagnosticCode, h.RequestID},
		{"denied", "private canary", h.RequestID},
		{"denied", h.DiagnosticCode, "private canary"},
	} {
		v := InvestigationView{State: tc.state}
		snapshot := h
		snapshot.DiagnosticCode, snapshot.RequestID = tc.code, tc.id
		snapshot.showDiagnostic(&v)
		if v.DiagnosticCode != "" || v.RequestID != "" {
			t.Fatal("published stale or invalid diagnostics")
		}
	}
}

func TestAnswerProjectionLimits(t *testing.T) {
	d, s := projectionFixture("restricted", "output", []byte("Two ready."))
	d.Scope.MaxBytes = 8
	s.Scope = d.Scope
	s.investigationAnswer = true
	if _, err := Project(d, s); !errors.Is(err, errAnswerTooLarge) {
		t.Fatal("lost byte limit", err)
	}
	s.investigationAnswer = false
	if _, err := Project(d, s); err != errProjection {
		t.Fatal("changed noninteractive verdict", err)
	}
	d.Scope.ExpiresAt = time.Now().Add(-time.Second)
	s.Scope = d.Scope
	s.investigationAnswer = true
	if _, err := Project(d, s); !errors.Is(err, errScopeExpired) {
		t.Fatal("lost expiry", err)
	}
}
