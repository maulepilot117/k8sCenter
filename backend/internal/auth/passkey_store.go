package auth

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// passkey_store.go — the persistence contract for passkeys and in-flight
// WebAuthn ceremonies (passkey plan U8, KTD3, KTD4, KTD6, KTD20). The
// PostgreSQL implementation is store.PasskeyStore. The store knows nothing
// about the WebAuthn library: it keeps credential fields and opaque ceremony
// session data, and the passkey service maps them.

// Passkey store errors. Use errors.Is.
var (
	ErrPasskeyNotFound    = errors.New("passkey not found")
	ErrDuplicatePasskey   = errors.New("passkey already registered")
	ErrLastPasskey        = errors.New("cannot remove the account's last passkey")
	ErrPasskeyNameInvalid = errors.New("passkey name must be 1-64 characters")
	ErrCeremonyNotFound   = errors.New("ceremony not found or expired")
	ErrCeremonyInvalid    = errors.New("invalid ceremony")
	ErrUserHandleInvalid  = errors.New("WebAuthn user handle must be 16-64 bytes")
)

// PasskeyNameMaxLen is the longest passkey name, in characters.
const PasskeyNameMaxLen = 64

// CeremonyTTL is how long a ceremony may take from begin to finish.
const CeremonyTTL = 5 * time.Minute

// PasskeyCredential is one registered passkey of a local user.
type PasskeyCredential struct {
	ID                string // UUID, addresses the passkey in the API
	UserID            string
	CredentialID      []byte // the authenticator's credential id
	PublicKey         []byte // COSE public key
	RPID              string
	AttestationFormat string
	AAGUID            []byte // 16 bytes; all zeros when unknown
	SignCount         uint32
	BackupEligible    bool
	BackupState       bool
	UserVerified      bool
	Transports        []string
	Name              string
	CreatedAt         time.Time
	LastUsedAt        *time.Time
}

// PasskeyUse is what a successful assertion writes back (KTD16).
type PasskeyUse struct {
	SignCount    uint32
	BackupState  bool
	UserVerified bool
}

// CeremonyKind binds a ceremony to the endpoint that may finish it.
type CeremonyKind string

const (
	CeremonyRegister CeremonyKind = "register"
	CeremonyLogin    CeremonyKind = "login"
	CeremonyStepUp   CeremonyKind = "step_up"
)

// PasskeyCeremony is one in-flight WebAuthn ceremony.
type PasskeyCeremony struct {
	ID   string // UUID, assigned by the store
	Kind CeremonyKind
	// UserID is empty for a discoverable sign-in and for a first-admin setup
	// registration, and required for a step-up.
	UserID string
	// SessionID is the sign-in session that began a step-up ceremony.
	SessionID string
	// LinkTokenHash ties a registration to the enrollment link it came from.
	LinkTokenHash []byte
	// SessionData is the WebAuthn library's session (challenge and options),
	// serialized as JSON.
	SessionData []byte
	ExpiresAt   time.Time
}

// PasskeyStore persists passkeys and ceremonies. Every method that changes an
// account's credentials locks its local_users row first (KTD20).
type PasskeyStore interface {
	// EnsureUserHandle returns the account's WebAuthn user handle, storing
	// candidate when it has none yet. Concurrent callers all get the one
	// handle that was stored.
	EnsureUserHandle(ctx context.Context, userID string, candidate []byte) ([]byte, error)
	// UserIDByHandle maps a user handle back to its account, or ErrUserNotFound.
	UserIDByHandle(ctx context.Context, handle []byte) (string, error)

	// ListPasskeys returns the account's passkeys, oldest first.
	ListPasskeys(ctx context.Context, userID string) ([]PasskeyCredential, error)
	// PasskeyByCredentialID looks a passkey up by the authenticator's id.
	PasskeyByCredentialID(ctx context.Context, credentialID []byte) (PasskeyCredential, error)
	// AddPasskey registers cred for cred.UserID and returns it as stored with
	// the account's session epoch after the change. When it is the account's
	// first passkey, the same transaction removes the password (KTD4) and
	// bumps the epoch (KTD6), ending every other session.
	AddPasskey(ctx context.Context, cred PasskeyCredential) (PasskeyCredential, int64, error)
	// RenamePasskey renames the account's passkey.
	RenamePasskey(ctx context.Context, userID, id, name string) error
	// RecordPasskeyUse writes back a successful assertion's counter and flags
	// and stamps last-used.
	RecordPasskeyUse(ctx context.Context, credentialID []byte, use PasskeyUse) error
	// DeletePasskey removes the account's passkey unless it is the last one
	// (ErrLastPasskey), bumping the epoch in the same transaction, and
	// returns the new epoch.
	DeletePasskey(ctx context.Context, userID, id string) (int64, error)

	// CreateCeremony stores c with a CeremonyTTL expiry and returns its id.
	CreateCeremony(ctx context.Context, c PasskeyCeremony) (string, error)
	// ConsumeCeremony deletes and returns the unexpired ceremony with this id
	// and kind, so it can be finished once. Anything else is
	// ErrCeremonyNotFound.
	ConsumeCeremony(ctx context.Context, id string, kind CeremonyKind) (PasskeyCeremony, error)
}

// ValidatePasskeyName refuses an empty, all-whitespace or over-long name.
// It is stricter than the database CHECK, which trims only spaces.
func ValidatePasskeyName(name string) error {
	if n := utf8.RuneCountInString(name); n == 0 || n > PasskeyNameMaxLen || strings.TrimSpace(name) == "" {
		return ErrPasskeyNameInvalid
	}
	return nil
}

// ValidateUserHandle refuses a handle outside 16-64 bytes.
func ValidateUserHandle(handle []byte) error {
	if len(handle) < 16 || len(handle) > 64 {
		return ErrUserHandleInvalid
	}
	return nil
}

// ValidateCeremony checks the binding rules the database CHECKs enforce, so
// a programming error fails with a clear message instead of a constraint
// violation.
func ValidateCeremony(c PasskeyCeremony) error {
	switch c.Kind {
	case CeremonyRegister:
	case CeremonyLogin:
		if c.UserID != "" {
			return fmt.Errorf("%w: a sign-in ceremony has no user", ErrCeremonyInvalid)
		}
	case CeremonyStepUp:
		if c.UserID == "" || c.SessionID == "" {
			return fmt.Errorf("%w: a step-up ceremony needs a user and a session", ErrCeremonyInvalid)
		}
	default:
		return fmt.Errorf("%w: unknown kind %q", ErrCeremonyInvalid, c.Kind)
	}
	if c.LinkTokenHash != nil && (c.Kind != CeremonyRegister || len(c.LinkTokenHash) != 32) {
		return fmt.Errorf("%w: a link hash is 32 bytes on a registration", ErrCeremonyInvalid)
	}
	if len(c.SessionData) == 0 {
		return fmt.Errorf("%w: no session data", ErrCeremonyInvalid)
	}
	return nil
}
