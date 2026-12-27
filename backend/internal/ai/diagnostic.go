package ai

import (
	"errors"
	"log/slog"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// DiagnosticCode is a closed, content-free classification. Never return the
// original error, adapter message, matched bytes or a provider's request ID.
type DiagnosticCode string

var (
	errActiveTimeout  = errors.New("active investigation timeout")
	errOutputLimit    = errors.New("provider output limit")
	errAnswerTooLarge = errors.New("answer byte limit")
	errScopeExpired   = errors.New("investigation expired")
)

var investigationDiagnostics = [...]struct {
	err  error
	code DiagnosticCode
}{
	{contract.ErrDispatchDenied, "access_denied"},
	{contract.ErrConnectionNotFound, "provider_unreachable"},
	{errActiveTimeout, "active_timeout"},
	{errOutputLimit, "output_limit"},
	{errProjection, "unsafe_content"},
	{errAnswerTooLarge, "answer_too_large"},
	{errScopeExpired, "scope_expired"},
	{ErrProviderAttempt, "delivery_uncertain"},
}

func diagnosticCode(err error) DiagnosticCode {
	for _, d := range investigationDiagnostics {
		if errors.Is(err, d.err) {
			return d.code
		}
	}
	return ""
}

func (h *history) diagnose(err error, stage, usage string) {
	code := diagnosticCode(err)
	if code == "" {
		return
	}
	h.DiagnosticCode, h.RequestID = code, uuid.NewString()
	// Settlement describes the local ledger. Cost and token counts may be unknown.
	slog.Info("AI investigation diagnostic", "requestId", h.RequestID, "stage", stage, "code", code, "usage", usage)
}

func (h *history) diagnoseExpiry(stage, usage string) {
	if h.Reason == "active_timeout" {
		h.diagnose(errActiveTimeout, stage, usage)
	} else {
		h.diagnose(errScopeExpired, stage, usage)
	}
}

func (h *history) showDiagnostic(v *InvestigationView) {
	if v.State != "denied" && v.State != "expired" && v.State != "uncertain" {
		return
	}
	if !validUUID(h.RequestID) {
		return
	}
	for _, d := range investigationDiagnostics {
		if h.DiagnosticCode == d.code {
			v.DiagnosticCode, v.RequestID = d.code, h.RequestID
			return
		}
	}
}
