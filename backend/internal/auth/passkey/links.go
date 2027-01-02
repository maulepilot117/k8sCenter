package passkey

// links.go — enrollment links (passkey plan U19, R10–R12, KTD11). A link
// carries a 256-bit random token in its URL fragment; the store keeps only
// the token's SHA-256. Begin checks the link without using it, so a
// cancelled ceremony does not burn it; finish uses it and stores the
// passkey in one transaction. Every reason a link cannot be used is the
// same error, auth.ErrEnrollmentLinkInvalid.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"

	"github.com/go-webauthn/webauthn/protocol"

	"github.com/kubecenter/kubecenter/internal/auth"
)

// enrollmentTokenBytes is a link token's length: 256 random bits.
const enrollmentTokenBytes = 32

var tokenEncoding = base64.RawURLEncoding

// NewEnrollmentToken returns a new link token, as it goes in the link, and
// its SHA-256, which is all the store keeps.
func NewEnrollmentToken() (string, []byte, error) {
	raw := make([]byte, enrollmentTokenBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", nil, fmt.Errorf("generating enrollment token: %w", err)
	}
	sum := sha256.Sum256(raw)
	return tokenEncoding.EncodeToString(raw), sum[:], nil
}

// HashEnrollmentToken returns the SHA-256 of a token taken from a link.
// Text that is not a token is auth.ErrEnrollmentLinkInvalid, like any other
// link that cannot be used.
func HashEnrollmentToken(token string) ([]byte, error) {
	raw, err := tokenEncoding.DecodeString(token)
	if err != nil || len(raw) != enrollmentTokenBytes {
		return nil, auth.ErrEnrollmentLinkInvalid
	}
	sum := sha256.Sum256(raw)
	return sum[:], nil
}

// IssueEnrollmentLink issues a link for userID, superseding the account's
// earlier one, and returns its token. The token is shown once and never
// stored or logged.
func (s *Service) IssueEnrollmentLink(ctx context.Context, userID string, purpose auth.EnrollmentLinkPurpose, issuedBy string) (string, auth.EnrollmentLink, error) {
	return s.issueLink(ctx, userID, purpose, issuedBy, false)
}

// IssuePendingEnrollmentLink replaces a first-sign-in link only while the
// account is still waiting for its first credential.
func (s *Service) IssuePendingEnrollmentLink(ctx context.Context, userID, issuedBy string) (string, auth.EnrollmentLink, error) {
	return s.issueLink(ctx, userID, auth.LinkPurposeEnroll, issuedBy, true)
}

func (s *Service) issueLink(ctx context.Context, userID string, purpose auth.EnrollmentLinkPurpose, issuedBy string, pendingOnly bool) (string, auth.EnrollmentLink, error) {
	token, hash, err := NewEnrollmentToken()
	if err != nil {
		return "", auth.EnrollmentLink{}, err
	}
	var link auth.EnrollmentLink
	if pendingOnly {
		link, err = s.store.IssuePendingEnrollmentLink(ctx, userID, hash, issuedBy)
	} else {
		link, err = s.store.IssueEnrollmentLink(ctx, userID, hash, purpose, issuedBy)
	}
	if err != nil {
		return "", auth.EnrollmentLink{}, err
	}
	return token, link, nil
}

// activeLink returns the link a token belongs to, and its hash, while the
// link can be used.
func (s *Service) activeLink(ctx context.Context, token string) (auth.EnrollmentLink, []byte, error) {
	hash, err := HashEnrollmentToken(token)
	if err != nil {
		return auth.EnrollmentLink{}, nil, err
	}
	link, err := s.store.ActiveEnrollmentLink(ctx, hash)
	return link, hash, err
}

// EnrollmentLinkOwner returns the account an enrollment link was issued
// for, while the link can be used. A token that cannot be used for any
// reason is auth.ErrEnrollmentLinkInvalid.
func (s *Service) EnrollmentLinkOwner(ctx context.Context, token string) (string, error) {
	link, _, err := s.activeLink(ctx, token)
	return link.UserID, err
}

// BeginEnrollment starts registering a passkey on the account an enrollment
// link was issued for. The link is checked, not used. A token that cannot
// be used for any reason is auth.ErrEnrollmentLinkInvalid.
func (s *Service) BeginEnrollment(ctx context.Context, token string) (*protocol.CredentialCreation, string, error) {
	link, hash, err := s.activeLink(ctx, token)
	if err != nil {
		return nil, "", err
	}
	return s.BeginRegistration(ctx, link.UserID, hash)
}

// FinishEnrollment verifies the browser's new passkey and stores it on the
// link's account, using the link in the same transaction. The ceremony must
// have been begun with the same token. It returns the stored passkey, whose
// UserID is the account to sign in, and the account's session epoch
// afterwards. A bad token or a ceremony begun for another link is
// ErrVerification; a link no longer usable when it is redeemed is
// auth.ErrEnrollmentLinkInvalid.
func (s *Service) FinishEnrollment(ctx context.Context, token, ceremonyID string, response []byte, name string) (auth.PasskeyCredential, int64, error) {
	hash, err := HashEnrollmentToken(token)
	if err != nil {
		return auth.PasskeyCredential{}, 0, err
	}
	return s.finishRegistration(ctx, ceremonyID, response, name, func(c auth.PasskeyCeremony) bool {
		return bytes.Equal(c.LinkTokenHash, hash)
	})
}
