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
	// ErrLastAdminPasskeys refuses a revocation that would leave the only
	// admin with no way to sign in, unless it issues an enrollment link
	// (KTD17).
	ErrLastAdminPasskeys = errors.New("revoking these passkeys would leave no admin able to sign in; issue an enrollment link with the revocation")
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
	// AddOwnPasskey is AddPasskey for a signed-in user registering a passkey
	// on their own account from session sessionID at sessionEpoch. Once the
	// account is locked, an epoch other than sessionEpoch means the session
	// has been ended, and the add is refused with ErrSessionRevoked, storing
	// nothing. A first passkey's bump ends every other session's step-up
	// window and keeps this session's (KTD5, KTD6).
	AddOwnPasskey(ctx context.Context, cred PasskeyCredential, sessionID string, sessionEpoch int64) (PasskeyCredential, int64, error)
	// RenamePasskey renames the account's passkey.
	RenamePasskey(ctx context.Context, userID, id, name string) error
	// RecordPasskeyUse writes back a successful assertion's counter and flags
	// and stamps last-used.
	RecordPasskeyUse(ctx context.Context, credentialID []byte, use PasskeyUse) error
	// DeletePasskey removes the account's passkey unless it is the last one
	// (ErrLastPasskey), bumping the epoch in the same transaction, and
	// returns the new epoch.
	DeletePasskey(ctx context.Context, userID, id string) (int64, error)
	// DeleteOwnPasskey is DeletePasskey for a signed-in user removing one of
	// their own passkeys from session sessionID at sessionEpoch. It refuses
	// with ErrSessionRevoked, removing nothing, when the session has been
	// ended, and its bump keeps only this session's step-up window.
	DeleteOwnPasskey(ctx context.Context, userID, id, sessionID string, sessionEpoch int64) (int64, error)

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

// EnrollmentLinkPurpose records why a link was issued; it sets the link's
// lifetime and is audited on redemption.
type EnrollmentLinkPurpose string

const (
	// LinkPurposeEnroll is an admin-issued link: onboarding, or adding a
	// passkey after the account lost its own.
	LinkPurposeEnroll EnrollmentLinkPurpose = "enroll"
	// LinkPurposeRecovery is issued by the recovery command.
	LinkPurposeRecovery EnrollmentLinkPurpose = "recovery"
)

// Enrollment link lifetimes (KTD11).
const (
	EnrollLinkTTL   = 24 * time.Hour
	RecoveryLinkTTL = time.Hour
)

// TTL returns the purpose's link lifetime, or 0 for an unknown purpose.
func (p EnrollmentLinkPurpose) TTL() time.Duration {
	switch p {
	case LinkPurposeEnroll:
		return EnrollLinkTTL
	case LinkPurposeRecovery:
		return RecoveryLinkTTL
	}
	return 0
}

// ErrEnrollmentLinkInvalid is every reason a link cannot be used: unknown,
// expired, used or superseded. Callers return one body for all of them
// (KTD11), so the reason is never told apart.
var ErrEnrollmentLinkInvalid = errors.New("enrollment link is invalid or expired")

// ErrEnrollmentComplete is a failed pending-only issuance, never a public redemption error.
var ErrEnrollmentComplete = errors.New("account is no longer awaiting enrollment")

// EnrollmentLink is one issued link. Only the SHA-256 of its token is kept.
type EnrollmentLink struct {
	TokenHash []byte
	UserID    string
	Purpose   EnrollmentLinkPurpose
	IssuedBy  string
	CreatedAt time.Time
	ExpiresAt time.Time
}

// EnrollmentLinkStore persists enrollment links (KTD11, KTD20).
type EnrollmentLinkStore interface {
	// IssueEnrollmentLink stores a link for userID with the purpose's TTL,
	// superseding any unused link the account has (expired ones included).
	// Issuing a link does not revoke existing passkeys.
	IssueEnrollmentLink(ctx context.Context, userID string, tokenHash []byte, purpose EnrollmentLinkPurpose, issuedBy string) (EnrollmentLink, error)
	// IssuePendingEnrollmentLink checks for neither password nor passkey
	// under the same account lock as redemption before replacing a link.
	IssuePendingEnrollmentLink(ctx context.Context, userID string, tokenHash []byte, issuedBy string) (EnrollmentLink, error)
	// ActiveEnrollmentLink returns the link when it is unused, unsuperseded
	// and unexpired, without consuming it (registration begin).
	ActiveEnrollmentLink(ctx context.Context, tokenHash []byte) (EnrollmentLink, error)
	// RedeemEnrollmentLink marks the link used and registers cred in one
	// transaction (registration finish). The passkey's owner is the link's
	// account; cred.UserID is ignored. A first passkey removes the account's
	// password, and the epoch is bumped either way. It returns the stored
	// passkey, the redeemed link and the new epoch. A failed insert leaves
	// the link unused.
	RedeemEnrollmentLink(ctx context.Context, tokenHash []byte, cred PasskeyCredential) (PasskeyCredential, EnrollmentLink, int64, error)
	// RevokePasskeys is an admin removing one or all of an account's
	// passkeys (R19, KTD17), in one transaction under the last-admin lock:
	// it deletes them, bumps the epoch so every session the account has
	// ends, and issues rev.Link when set. Unlike DeletePasskey it may take
	// the last passkey, since it is the recovery path; it refuses with
	// ErrLastAdminPasskeys when that leaves the account, an admin, with no
	// passkey and no password while no other local admin can sign in (has a
	// password or a passkey), and no link is issued. A named passkey the
	// account does not hold is ErrPasskeyNotFound.
	RevokePasskeys(ctx context.Context, rev PasskeyRevocation) (PasskeyRevocationResult, error)
}

// PasskeyRevocation is what RevokePasskeys removes.
type PasskeyRevocation struct {
	UserID string
	// PasskeyID names one passkey; empty revokes them all.
	PasskeyID string
	// Link, when set, is an enrollment link issued in the same transaction,
	// so the account can register a new passkey.
	Link *EnrollmentLinkRequest
}

// EnrollmentLinkRequest is a link to issue alongside another change.
type EnrollmentLinkRequest struct {
	TokenHash []byte
	Purpose   EnrollmentLinkPurpose
	IssuedBy  string
}

// PasskeyRevocationResult is what a revocation removed and issued.
type PasskeyRevocationResult struct {
	Revoked []PasskeyCredential
	// Epoch is the account's session epoch after the bump.
	Epoch int64
	// Link is the issued link, when the revocation asked for one.
	Link *EnrollmentLink
}

// ValidateEnrollmentLinkHash refuses a hash that is not 32 bytes (SHA-256).
func ValidateEnrollmentLinkHash(hash []byte) error {
	if len(hash) != 32 {
		return fmt.Errorf("%w: token hash must be 32 bytes", ErrEnrollmentLinkInvalid)
	}
	return nil
}
