package contract

import (
	"errors"
	"reflect"
	"time"
)

// ConsentLifetime is a security boundary, independent of the agent's execution budget.
const ConsentLifetime = 15 * time.Minute

var (
	ErrConsentRequired     = errors.New("AI transfer needs a new preview and consent")
	ErrDispatchDenied      = errors.New("AI transfer denied")
	ErrDispatchUnavailable = errors.New("AI transfer unavailable")
)

// TransferPreview is built by the backend from an owned job. It is never
// decoded from a worker or browser request.
type TransferPreview struct {
	PreviewedAt             time.Time
	JobID, GrantID, Purpose string
	Request                 Request
	Maximum                 Usage
}

// Consent binds the initial payload and the entire approved envelope.
// A strict consent authorizes exactly one attempt with that digest.
type Consent struct {
	Automatic                   bool // issued by an explicit workload policy, never a browser field
	ID, JobID, GrantID, Purpose string
	Scope                       Scope
	Digest                      [32]byte
	Strict                      bool
	ExpiresAt                   time.Time
}

// GrantBacked checks the authority shape only. A model reference, even
// a partial one, must never fall through to the legacy grant path.
func (c Consent) GrantBacked() bool {
	return c.GrantID != "" && c.Scope.AccessID == "" && c.Scope.AccessRev == 0 && c.Scope.ReadPrincipal == ""
}

type DispatchAttempt struct {
	Consent   Consent
	AttemptID string
	Digest    [32]byte
	Maximum   Usage
}

// SameScope compares the immutable envelope. Group memberships are always
// resolved again from the authenticated identity at the point of use.
func SameScope(a, b Scope) bool {
	a.Groups, b.Groups = nil, nil
	a.Since, b.Since = a.Since.UTC(), b.Since.UTC()
	a.Until, b.Until = a.Until.UTC(), b.Until.UTC()
	a.ExpiresAt, b.ExpiresAt = a.ExpiresAt.UTC(), b.ExpiresAt.UTC()
	return reflect.DeepEqual(a, b)
}
