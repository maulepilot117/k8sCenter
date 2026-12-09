// Package passkey verifies WebAuthn ceremonies for local accounts (passkey
// plan U9, KTD1). It wraps go-webauthn and keeps every ceremony's session
// data in auth.PasskeyStore, so any replica can finish a ceremony another
// began (KTD3).
//
// The service is transport-neutral: Begin methods return the options the
// browser passes to navigator.credentials.create/get, and Finish methods take
// the browser's JSON response as bytes. Every verification failure is
// ErrVerification, so callers answer an unknown credential, a wrong origin
// and a replayed ceremony with one body.
package passkey

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/kubecenter/kubecenter/internal/auth"
)

// UserHandleLen is the size of a new random WebAuthn user handle, the
// maximum the specification allows.
const UserHandleLen = 64

// MinCredentialIDLen is the shortest credential ID a registration may
// store. Authenticators use at least 16 bytes of entropy, and the
// webauthn_credentials CHECK requires it; go-webauthn bounds only the
// maximum (1023 bytes). Under "none" attestation the browser reports the ID,
// so a shorter one is refused as a failed verification rather than reaching
// the database as a constraint error.
const MinCredentialIDLen = 16

var (
	// ErrVerification is every reason a ceremony cannot finish: an unknown or
	// replayed ceremony, a malformed response, a wrong origin or RP ID, a bad
	// signature, or an unknown credential. Callers must not tell them apart.
	ErrVerification = errors.New("passkey verification failed")
	// ErrCloneDetected is a signature counter that went backwards on a
	// credential that cannot be synced, so a copy of the key may exist
	// (KTD16). It wraps ErrVerification; the caller audits it.
	ErrCloneDetected = fmt.Errorf("%w: signature counter went backwards on a device-bound passkey", ErrVerification)
)

// VerificationReason says why err, an ErrVerification, failed, for the
// operator's log and never a response: callers still answer every reason
// with one body. go-webauthn keeps the useful part, such as "User
// verification required but flag not set by authenticator" or the origin it
// expected and the one it received, in the error's debug information, which
// its Error method leaves out.
func VerificationReason(err error) string {
	reason := err.Error()
	var pe *protocol.Error
	if errors.As(err, &pe) && pe.DevInfo != "" {
		reason += " (" + strings.TrimSpace(pe.DevInfo) + ")"
	}
	return reason
}

// Config is the relying party the service verifies against (KTD2).
type Config struct {
	RPID        string
	Origins     []string
	DisplayName string
}

// Service begins and finishes WebAuthn ceremonies. Its relying party comes
// from Hostnames on every ceremony, so a hostname an admin saves is in
// force without a restart; a ceremony with no hostname in force is
// ErrNotConfigured.
type Service struct {
	hosts *Hostnames
	store passkeyStore
	users auth.UserStore

	mu sync.Mutex
	rp relyingParty // the last relying party built, reused while unchanged
}

// relyingParty is a go-webauthn instance and the Config it was built from.
type relyingParty struct {
	cfg Config
	wa  *webauthn.WebAuthn
}

// passkeyStore is everything the service needs from the store. Sign-in
// reads the account's session epoch through it (LoginResult.SessionEpoch).
type passkeyStore interface {
	auth.PasskeyStore
	auth.EnrollmentLinkStore
	auth.SessionEpochSource
}

// New builds a service fixed to cfg, as a deployment preset. The
// configuration was validated at startup (config.PasskeysConfig); New fails
// only if go-webauthn refuses it.
func New(cfg Config, store passkeyStore, users auth.UserStore) (*Service, error) {
	wa, err := newWebAuthn(cfg)
	if err != nil {
		return nil, err
	}
	s := NewWithHostnames(NewHostnames(cfg, nil), store, users)
	s.rp = relyingParty{cfg: cfg, wa: wa}
	return s, nil
}

// NewWithHostnames builds a service whose relying party hosts resolves on
// each ceremony.
func NewWithHostnames(hosts *Hostnames, store passkeyStore, users auth.UserStore) *Service {
	return &Service{hosts: hosts, store: store, users: users}
}

// Hostnames is where the service's relying party comes from.
func (s *Service) Hostnames() *Hostnames { return s.hosts }

// relyingParty returns the go-webauthn instance for the hostname in force,
// building a new one only when the hostname, origins or display name
// changed. A ceremony begun under one hostname and finished under another
// fails verification.
func (s *Service) relyingParty(ctx context.Context) (*webauthn.WebAuthn, string, error) {
	cfg, err := s.hosts.Current(ctx)
	if err != nil {
		return nil, "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rp.wa != nil && s.rp.cfg.RPID == cfg.RPID && s.rp.cfg.DisplayName == cfg.DisplayName && slices.Equal(s.rp.cfg.Origins, cfg.Origins) {
		return s.rp.wa, cfg.RPID, nil
	}
	wa, err := newWebAuthn(cfg)
	if err != nil {
		return nil, "", err
	}
	s.rp = relyingParty{cfg: cfg, wa: wa}
	return wa, cfg.RPID, nil
}

// newWebAuthn builds go-webauthn for cfg: discoverable credentials with
// user verification, no attestation, and ceremonies that expire with their
// stored session (auth.CeremonyTTL).
func newWebAuthn(cfg Config) (*webauthn.WebAuthn, error) {
	wa, err := webauthn.New(&webauthn.Config{
		RPID:                  cfg.RPID,
		RPDisplayName:         cfg.DisplayName,
		RPOrigins:             cfg.Origins,
		AttestationPreference: protocol.PreferNoAttestation,
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			RequireResidentKey: protocol.ResidentKeyRequired(),
			ResidentKey:        protocol.ResidentKeyRequirementRequired,
			UserVerification:   protocol.VerificationRequired,
		},
		Timeouts: webauthn.TimeoutsConfig{
			Login:        webauthn.TimeoutConfig{Enforce: true, Timeout: auth.CeremonyTTL, TimeoutUVD: auth.CeremonyTTL},
			Registration: webauthn.TimeoutConfig{Enforce: true, Timeout: auth.CeremonyTTL, TimeoutUVD: auth.CeremonyTTL},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("configuring WebAuthn: %w", err)
	}
	return wa, nil
}

// Accepted is what a browser needs to drop passkeys the server no longer
// accepts (the WebAuthn Signal API, R9): the RP ID, the account's user
// handle, and the credential ids of its passkeys. These are not secrets; a
// step-up ceremony already sends the same ids to the account's browser.
type Accepted struct {
	RPID          string
	UserHandle    []byte
	CredentialIDs [][]byte
}

// AcceptedCredentials returns userID's Accepted. An account without
// passkeys has no handle and no ids.
func (s *Service) AcceptedCredentials(ctx context.Context, userID string) (Accepted, error) {
	_, rpID, err := s.relyingParty(ctx)
	if err != nil {
		return Accepted{}, err
	}
	out := Accepted{RPID: rpID}
	stored, err := s.store.ListPasskeys(ctx, userID)
	if err != nil || len(stored) == 0 {
		return out, err
	}
	// An account with passkeys already has its handle; loadUser's candidate
	// is never stored.
	u, err := s.loadUser(ctx, userID)
	if err != nil {
		return out, err
	}
	out.UserHandle = u.handle
	for _, c := range stored {
		out.CredentialIDs = append(out.CredentialIDs, c.CredentialID)
	}
	return out, nil
}

// Passkeys returns userID's registered passkeys. Step-up uses it to pick
// the account's strongest method (KTD8).
func (s *Service) Passkeys(ctx context.Context, userID string) ([]auth.PasskeyCredential, error) {
	return s.store.ListPasskeys(ctx, userID)
}

// RenamePasskey renames one of userID's passkeys. A passkey the account
// does not hold is auth.ErrPasskeyNotFound.
func (s *Service) RenamePasskey(ctx context.Context, userID, id, name string) error {
	return s.store.RenamePasskey(ctx, userID, id, name)
}

// RemovePasskey removes one of userID's passkeys for the signed-in session
// sessionID, at sessionEpoch, and returns it with the account's session
// epoch afterwards, which the removal moved. A passkey the account does not
// hold is auth.ErrPasskeyNotFound; its last passkey is auth.ErrLastPasskey.
// When the account has moved past sessionEpoch the session has ended:
// nothing is removed and the error is auth.ErrSessionRevoked. The removal
// ends every other session's step-up grant and keeps sessionID's.
func (s *Service) RemovePasskey(ctx context.Context, userID, id, sessionID string, sessionEpoch int64) (auth.PasskeyCredential, int64, error) {
	creds, err := s.store.ListPasskeys(ctx, userID)
	if err != nil {
		return auth.PasskeyCredential{}, 0, err
	}
	at := slices.IndexFunc(creds, func(c auth.PasskeyCredential) bool { return c.ID == id })
	if at < 0 {
		return auth.PasskeyCredential{}, 0, auth.ErrPasskeyNotFound
	}
	epoch, err := s.store.DeleteOwnPasskey(ctx, userID, id, sessionID, sessionEpoch)
	if err != nil {
		return auth.PasskeyCredential{}, 0, err
	}
	return creds[at], epoch, nil
}

// Revocation is an admin's revocation of an account's passkeys.
type Revocation struct {
	auth.PasskeyRevocationResult
	// LinkToken is the issued enrollment link's token, when one was asked
	// for. It is shown once and never stored or logged.
	LinkToken string
}

// RevokePasskeys revokes one of userID's passkeys, or every one when
// passkeyID is empty (R19, KTD17), ending the account's sessions. With
// linkIssuer set it also issues an enrollment link in the same transaction,
// the way back in for an account left with no passkey (F5); the last admin
// able to sign in is refused without one (auth.ErrLastAdminPasskeys).
func (s *Service) RevokePasskeys(ctx context.Context, userID, passkeyID, linkIssuer string) (Revocation, error) {
	rev := auth.PasskeyRevocation{UserID: userID, PasskeyID: passkeyID}
	var token string
	if linkIssuer != "" {
		t, hash, err := NewEnrollmentToken()
		if err != nil {
			return Revocation{}, err
		}
		token = t
		rev.Link = &auth.EnrollmentLinkRequest{TokenHash: hash, Purpose: auth.LinkPurposeEnroll, IssuedBy: linkIssuer}
	}
	res, err := s.store.RevokePasskeys(ctx, rev)
	if err != nil {
		return Revocation{}, err
	}
	out := Revocation{PasskeyRevocationResult: res}
	if res.Link != nil {
		out.LinkToken = token
	}
	return out, nil
}

// waUser adapts a local account to go-webauthn's User.
type waUser struct {
	handle []byte
	name   string
	creds  []webauthn.Credential
}

func (u *waUser) WebAuthnID() []byte                         { return u.handle }
func (u *waUser) WebAuthnName() string                       { return u.name }
func (u *waUser) WebAuthnDisplayName() string                { return u.name }
func (u *waUser) WebAuthnCredentials() []webauthn.Credential { return u.creds }

// loadUser builds the go-webauthn view of a local account, giving it a
// random user handle the first time.
func (s *Service) loadUser(ctx context.Context, userID string) (*waUser, error) {
	rec, err := s.users.GetByID(ctx, userID)
	if err != nil {
		return nil, err
	}
	candidate := make([]byte, UserHandleLen)
	if _, err := rand.Read(candidate); err != nil {
		return nil, fmt.Errorf("generating user handle: %w", err)
	}
	handle, err := s.store.EnsureUserHandle(ctx, userID, candidate)
	if err != nil {
		return nil, err
	}
	stored, err := s.store.ListPasskeys(ctx, userID)
	if err != nil {
		return nil, err
	}
	u := &waUser{handle: handle, name: rec.Username, creds: make([]webauthn.Credential, 0, len(stored))}
	for _, c := range stored {
		u.creds = append(u.creds, toWebAuthn(c))
	}
	return u, nil
}

// toWebAuthn converts a stored passkey for go-webauthn.
func toWebAuthn(c auth.PasskeyCredential) webauthn.Credential {
	transports := make([]protocol.AuthenticatorTransport, 0, len(c.Transports))
	for _, t := range c.Transports {
		transports = append(transports, protocol.AuthenticatorTransport(t))
	}
	return webauthn.Credential{
		ID:                c.CredentialID,
		PublicKey:         c.PublicKey,
		AttestationFormat: c.AttestationFormat,
		Transport:         transports,
		Flags: webauthn.CredentialFlags{
			UserPresent:    true,
			UserVerified:   c.UserVerified,
			BackupEligible: c.BackupEligible,
			BackupState:    c.BackupState,
		},
		Authenticator: webauthn.Authenticator{AAGUID: c.AAGUID, SignCount: c.SignCount},
	}
}

func (s *Service) saveCeremony(ctx context.Context, kind auth.CeremonyKind, userID, sessionID string, linkHash []byte, session *webauthn.SessionData) (string, error) {
	data, err := json.Marshal(session)
	if err != nil {
		return "", fmt.Errorf("encoding ceremony: %w", err)
	}
	return s.store.CreateCeremony(ctx, auth.PasskeyCeremony{
		Kind: kind, UserID: userID, SessionID: sessionID, LinkTokenHash: linkHash, SessionData: data,
	})
}

// consume takes the ceremony out of the store. Anything that stops it from
// being finished is ErrVerification.
func (s *Service) consume(ctx context.Context, id string, kind auth.CeremonyKind) (auth.PasskeyCeremony, webauthn.SessionData, error) {
	c, err := s.store.ConsumeCeremony(ctx, id, kind)
	if errors.Is(err, auth.ErrCeremonyNotFound) {
		return c, webauthn.SessionData{}, ErrVerification
	}
	if err != nil {
		return c, webauthn.SessionData{}, err
	}
	var session webauthn.SessionData
	if err := json.Unmarshal(c.SessionData, &session); err != nil {
		return c, session, fmt.Errorf("decoding ceremony: %w", err)
	}
	return c, session, nil
}

// BeginRegistration starts adding a passkey to userID. linkHash is set when
// the registration redeems an enrollment link, whose owner userID must be.
// The account's existing passkeys are excluded, so one authenticator cannot
// register twice.
func (s *Service) BeginRegistration(ctx context.Context, userID string, linkHash []byte) (*protocol.CredentialCreation, string, error) {
	wa, _, err := s.relyingParty(ctx)
	if err != nil {
		return nil, "", err
	}
	u, err := s.loadUser(ctx, userID)
	if err != nil {
		return nil, "", err
	}
	creation, session, err := wa.BeginRegistration(u,
		webauthn.WithExclusions(webauthn.Credentials(u.creds).CredentialDescriptors()),
	)
	if err != nil {
		return nil, "", fmt.Errorf("beginning registration: %w", err)
	}
	id, err := s.saveCeremony(ctx, auth.CeremonyRegister, userID, "", linkHash, session)
	if err != nil {
		return nil, "", err
	}
	return creation, id, nil
}

// FinishRegistration verifies the browser's attestation response and stores
// the passkey as name. A registration begun from an enrollment link redeems
// that link in the same transaction. It returns the stored passkey and the
// account's session epoch afterwards.
func (s *Service) FinishRegistration(ctx context.Context, ceremonyID string, response []byte, name string) (auth.PasskeyCredential, int64, error) {
	return s.finishRegistration(ctx, ceremonyID, response, name, func(auth.PasskeyCeremony) bool { return true })
}

// FinishOwnRegistration is FinishRegistration for a signed-in user adding a
// passkey to their own account: the ceremony must have been begun for
// userID, without an enrollment link. Any other ceremony is
// ErrVerification, so a ceremony id taken from another account cannot add
// a passkey to it. sessionID and sessionEpoch are the requesting session's:
// when the account has moved past sessionEpoch the session has ended, the
// passkey is not stored and the error is auth.ErrSessionRevoked. A first
// passkey ends every other session's step-up grant and keeps sessionID's.
func (s *Service) FinishOwnRegistration(ctx context.Context, ceremonyID, userID, sessionID string, sessionEpoch int64, response []byte, name string) (auth.PasskeyCredential, int64, error) {
	return s.finishRegistrationWith(ctx, ceremonyID, response, name, func(c auth.PasskeyCeremony) bool {
		return c.UserID == userID && c.LinkTokenHash == nil
	}, func(ctx context.Context, cred auth.PasskeyCredential) (auth.PasskeyCredential, int64, error) {
		return s.store.AddOwnPasskey(ctx, cred, sessionID, sessionEpoch)
	})
}

// finishRegistration finishes a registration ceremony that owner accepts.
func (s *Service) finishRegistration(ctx context.Context, ceremonyID string, response []byte, name string, owner func(auth.PasskeyCeremony) bool) (auth.PasskeyCredential, int64, error) {
	return s.finishRegistrationWith(ctx, ceremonyID, response, name, owner, s.store.AddPasskey)
}

// finishRegistrationWith is finishRegistration storing a passkey not begun
// from an enrollment link through add.
func (s *Service) finishRegistrationWith(ctx context.Context, ceremonyID string, response []byte, name string, owner func(auth.PasskeyCeremony) bool,
	add func(context.Context, auth.PasskeyCredential) (auth.PasskeyCredential, int64, error)) (auth.PasskeyCredential, int64, error) {
	if err := auth.ValidatePasskeyName(name); err != nil {
		return auth.PasskeyCredential{}, 0, err
	}
	c, session, err := s.consume(ctx, ceremonyID, auth.CeremonyRegister)
	if err != nil {
		return auth.PasskeyCredential{}, 0, err
	}
	if c.UserID == "" || !owner(c) {
		return auth.PasskeyCredential{}, 0, ErrVerification
	}
	parsed, err := parseRegistration(response)
	if err != nil {
		return auth.PasskeyCredential{}, 0, err
	}
	u, err := s.loadUser(ctx, c.UserID)
	if err != nil {
		return auth.PasskeyCredential{}, 0, err
	}
	stored, err := s.verifyRegistration(ctx, u, session, parsed, name)
	if err != nil {
		return auth.PasskeyCredential{}, 0, err
	}
	stored.UserID = c.UserID
	if c.LinkTokenHash != nil {
		saved, _, epoch, err := s.store.RedeemEnrollmentLink(ctx, c.LinkTokenHash, stored)
		return saved, epoch, err
	}
	return add(ctx, stored)
}

// parseRegistration parses the browser's attestation response. Anything it
// cannot parse is ErrVerification.
func parseRegistration(response []byte) (*protocol.ParsedCredentialCreationData, error) {
	parsed, err := protocol.ParseCredentialCreationResponseBytes(response)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrVerification, err)
	}
	return parsed, nil
}

// verifyRegistration checks an attestation response against its ceremony's
// session for u and returns the passkey to store as name. Its UserID is
// left for the caller. Any check that fails is ErrVerification.
func (s *Service) verifyRegistration(ctx context.Context, u *waUser, session webauthn.SessionData, parsed *protocol.ParsedCredentialCreationData, name string) (auth.PasskeyCredential, error) {
	wa, rpID, err := s.relyingParty(ctx)
	if err != nil {
		return auth.PasskeyCredential{}, err
	}
	cred, err := wa.CreateCredential(u, session, parsed)
	if err != nil {
		return auth.PasskeyCredential{}, fmt.Errorf("%w: %w", ErrVerification, err)
	}
	if len(cred.ID) < MinCredentialIDLen || len(cred.PublicKey) == 0 {
		return auth.PasskeyCredential{}, fmt.Errorf("%w: credential ID shorter than %d bytes or no public key", ErrVerification, MinCredentialIDLen)
	}
	return auth.PasskeyCredential{
		CredentialID:      cred.ID,
		PublicKey:         cred.PublicKey,
		RPID:              rpID,
		AttestationFormat: cred.AttestationFormat,
		AAGUID:            normalizeAAGUID(cred.Authenticator.AAGUID),
		SignCount:         cred.Authenticator.SignCount,
		BackupEligible:    cred.Flags.BackupEligible,
		BackupState:       cred.Flags.BackupState,
		UserVerified:      cred.Flags.UserVerified,
		Transports:        transportStrings(cred.Transport),
		Name:              name,
	}, nil
}

// LoginResult is a verified passkey sign-in or step-up.
type LoginResult struct {
	UserID     string
	Credential auth.PasskeyCredential
	// CloneWarning is set when a synced passkey's counter went backwards.
	// The assertion is accepted (synced passkeys may not keep a counter in
	// step) and the caller audits the warning (KTD16).
	CloneWarning bool
	// SessionEpoch is the account's session epoch, read before its
	// passkeys were loaded for verification; a sign-in's new session starts
	// at it, so a passkey change that commits during the sign-in ends that
	// session too (KTD6). FinishLogin sets it; step-up leaves it 0.
	SessionEpoch int64
}

// BeginLogin starts a discoverable passkey sign-in: the browser offers any
// passkey for this site, and the response names its account.
func (s *Service) BeginLogin(ctx context.Context) (*protocol.CredentialAssertion, string, error) {
	wa, _, err := s.relyingParty(ctx)
	if err != nil {
		return nil, "", err
	}
	assertion, session, err := wa.BeginDiscoverableLogin(webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		return nil, "", fmt.Errorf("beginning sign-in: %w", err)
	}
	id, err := s.saveCeremony(ctx, auth.CeremonyLogin, "", "", nil, session)
	if err != nil {
		return nil, "", err
	}
	return assertion, id, nil
}

// FinishLogin verifies a discoverable sign-in and returns the account it
// belongs to.
func (s *Service) FinishLogin(ctx context.Context, ceremonyID string, response []byte) (LoginResult, error) {
	wa, _, err := s.relyingParty(ctx)
	if err != nil {
		return LoginResult{}, err
	}
	_, session, err := s.consume(ctx, ceremonyID, auth.CeremonyLogin)
	if err != nil {
		return LoginResult{}, err
	}
	parsed, err := protocol.ParseCredentialRequestResponseBytes(response)
	if err != nil {
		return LoginResult{}, fmt.Errorf("%w: %w", ErrVerification, err)
	}
	var owner string
	var epoch int64
	var epochErr error
	handler := func(rawID, userHandle []byte) (webauthn.User, error) {
		userID, err := s.store.UserIDByHandle(ctx, userHandle)
		if err != nil {
			return nil, err
		}
		owner = userID
		// The epoch is read before the passkeys it verifies against: a
		// removal that commits after this read ends the new session, and
		// one that commits before it leaves no passkey to verify.
		if epoch, epochErr = s.store.SessionEpoch(ctx, userID); epochErr != nil {
			return nil, epochErr
		}
		return s.loadUser(ctx, userID)
	}
	_, cred, err := wa.ValidatePasskeyLogin(handler, session, parsed)
	if epochErr != nil {
		return LoginResult{}, fmt.Errorf("reading session epoch: %w", epochErr)
	}
	if err != nil {
		return LoginResult{}, fmt.Errorf("%w: %w", ErrVerification, err)
	}
	res, err := s.recordUse(ctx, owner, cred)
	res.SessionEpoch = epoch
	return res, err
}

// BeginStepUp starts a passkey re-verification for userID's sign-in session
// sessionID, offering only that account's passkeys.
func (s *Service) BeginStepUp(ctx context.Context, userID, sessionID string) (*protocol.CredentialAssertion, string, error) {
	wa, _, err := s.relyingParty(ctx)
	if err != nil {
		return nil, "", err
	}
	u, err := s.loadUser(ctx, userID)
	if err != nil {
		return nil, "", err
	}
	if len(u.creds) == 0 {
		return nil, "", auth.ErrPasskeyNotFound
	}
	assertion, session, err := wa.BeginLogin(u, webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		return nil, "", fmt.Errorf("beginning step-up: %w", err)
	}
	id, err := s.saveCeremony(ctx, auth.CeremonyStepUp, userID, sessionID, nil, session)
	if err != nil {
		return nil, "", err
	}
	return assertion, id, nil
}

// FinishStepUp verifies a step-up assertion. The ceremony must have been
// begun by the same account and sign-in session that finishes it.
func (s *Service) FinishStepUp(ctx context.Context, ceremonyID, userID, sessionID string, response []byte) (LoginResult, error) {
	wa, _, err := s.relyingParty(ctx)
	if err != nil {
		return LoginResult{}, err
	}
	c, session, err := s.consume(ctx, ceremonyID, auth.CeremonyStepUp)
	if err != nil {
		return LoginResult{}, err
	}
	if c.UserID != userID || c.SessionID != sessionID {
		return LoginResult{}, ErrVerification
	}
	parsed, err := protocol.ParseCredentialRequestResponseBytes(response)
	if err != nil {
		return LoginResult{}, fmt.Errorf("%w: %w", ErrVerification, err)
	}
	u, err := s.loadUser(ctx, userID)
	if err != nil {
		return LoginResult{}, err
	}
	cred, err := wa.ValidateLogin(u, session, parsed)
	if err != nil {
		return LoginResult{}, fmt.Errorf("%w: %w", ErrVerification, err)
	}
	return s.recordUse(ctx, userID, cred)
}

// recordUse applies the sign-count policy and writes the assertion back
// (KTD16). A counter regression is rejected on a passkey that cannot be
// synced and accepted with a warning on one that can.
func (s *Service) recordUse(ctx context.Context, userID string, cred *webauthn.Credential) (LoginResult, error) {
	stored, err := s.store.PasskeyByCredentialID(ctx, cred.ID)
	if err != nil {
		return LoginResult{}, fmt.Errorf("%w: %w", ErrVerification, err)
	}
	if stored.UserID != userID {
		return LoginResult{}, ErrVerification
	}
	res := LoginResult{UserID: userID, Credential: stored, CloneWarning: cred.Authenticator.CloneWarning}
	if res.CloneWarning && !stored.BackupEligible {
		return res, ErrCloneDetected
	}
	use := auth.PasskeyUse{
		SignCount:    cred.Authenticator.SignCount,
		BackupState:  cred.Flags.BackupState,
		UserVerified: cred.Flags.UserVerified,
	}
	if err := s.store.RecordPasskeyUse(ctx, cred.ID, use); err != nil {
		return LoginResult{}, err
	}
	res.Credential.SignCount, res.Credential.BackupState, res.Credential.UserVerified = use.SignCount, use.BackupState, use.UserVerified
	return res, nil
}

// normalizeAAGUID returns a 16-byte AAGUID; a missing one is all zeros
// ("Unknown provider").
func normalizeAAGUID(aaguid []byte) []byte {
	if len(aaguid) == 16 {
		return aaguid
	}
	return make([]byte, 16)
}

// knownTransports are the WebAuthn transports the browser may be told to
// try. The list a registration reports comes from the browser unchecked, so
// only these are kept.
var knownTransports = []protocol.AuthenticatorTransport{
	protocol.USB, protocol.NFC, protocol.BLE, protocol.SmartCard, protocol.Hybrid, protocol.Internal,
}

// transportStrings keeps each known transport once, in the order reported,
// and drops the rest: they are only hints, and an unbounded list would break
// the column's 16-entry CHECK.
func transportStrings(ts []protocol.AuthenticatorTransport) []string {
	out := make([]string, 0, len(knownTransports))
	for _, t := range ts {
		if slices.Contains(knownTransports, t) && !slices.Contains(out, string(t)) {
			out = append(out, string(t))
		}
	}
	return out
}
