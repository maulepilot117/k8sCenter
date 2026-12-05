package passkey

// setup.go — the first admin registers a passkey during setup (passkey plan
// U19, R13, KTD19). Their account does not exist when the ceremony begins,
// so the ceremony carries no account: it holds a new user handle (in
// go-webauthn's session data) and the username. Finish verifies the passkey
// first, then creates the account and stores the passkey; if the passkey
// cannot be stored the account is deleted again, so a failed setup can be
// retried rather than leaving an admin with no way to sign in.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/kubecenter/kubecenter/internal/auth"
)

// setupSession is a setup ceremony's stored data: go-webauthn's session and
// the username the first admin registers under.
type setupSession struct {
	webauthn.SessionData
	Username string `json:"k8scenterSetupUsername"`
}

// BeginSetupRegistration starts registering the first admin's passkey under
// username, before their account exists. The caller has checked the setup
// gate; whether an account already exists is settled at finish.
func (s *Service) BeginSetupRegistration(ctx context.Context, username string) (*protocol.CredentialCreation, string, error) {
	if username == "" {
		return nil, "", errors.New("setup registration has no username")
	}
	wa, _, err := s.relyingParty(ctx)
	if err != nil {
		return nil, "", err
	}
	handle := make([]byte, UserHandleLen)
	if _, err := rand.Read(handle); err != nil {
		return nil, "", fmt.Errorf("generating user handle: %w", err)
	}
	// Discoverable (resident key) like every registration: see New.
	creation, session, err := wa.BeginRegistration(&waUser{handle: handle, name: username})
	if err != nil {
		return nil, "", fmt.Errorf("beginning setup registration: %w", err)
	}
	data, err := json.Marshal(setupSession{SessionData: *session, Username: username})
	if err != nil {
		return nil, "", fmt.Errorf("encoding ceremony: %w", err)
	}
	id, err := s.store.CreateCeremony(ctx, auth.PasskeyCeremony{Kind: auth.CeremonyRegister, SessionData: data})
	if err != nil {
		return nil, "", err
	}
	return creation, id, nil
}

// FinishSetupRegistration verifies the first admin's passkey, creates their
// account with createAdmin, and stores the passkey as name on it.
// createAdmin returns the new account's id, or auth.ErrSetupCompleted when
// an account already exists; it runs only once the passkey has verified. A
// ceremony that is not a setup registration, or a response that does not
// verify, is ErrVerification. It returns the stored passkey, whose UserID
// is the new admin.
func (s *Service) FinishSetupRegistration(ctx context.Context, ceremonyID string, response []byte, name string, createAdmin func(ctx context.Context, username string) (string, error)) (auth.PasskeyCredential, error) {
	if err := auth.ValidatePasskeyName(name); err != nil {
		return auth.PasskeyCredential{}, err
	}
	c, _, err := s.consume(ctx, ceremonyID, auth.CeremonyRegister)
	if err != nil {
		return auth.PasskeyCredential{}, err
	}
	// A registration ceremony with no account is a setup one; every other
	// registration (self-service or an enrollment link) names its account.
	var setup setupSession
	if c.UserID != "" || json.Unmarshal(c.SessionData, &setup) != nil {
		return auth.PasskeyCredential{}, ErrVerification
	}
	parsed, err := parseRegistration(response)
	if err != nil {
		return auth.PasskeyCredential{}, err
	}
	stored, err := s.verifyRegistration(ctx, &waUser{handle: setup.UserID, name: setup.Username}, setup.SessionData, parsed, name)
	if err != nil {
		return auth.PasskeyCredential{}, err
	}

	userID, err := createAdmin(ctx, setup.Username)
	if err != nil {
		return auth.PasskeyCredential{}, err
	}
	stored.UserID = userID
	saved, err := s.storeSetupPasskey(ctx, setup.UserID, stored)
	if err != nil {
		// Undo the account, so setup can run again.
		if derr := s.users.Delete(context.WithoutCancel(ctx), userID); derr != nil {
			return auth.PasskeyCredential{}, fmt.Errorf("%w (and removing the new admin failed: %w)", err, derr)
		}
		return auth.PasskeyCredential{}, err
	}
	return saved, nil
}

// storeSetupPasskey gives the new account the handle its passkey was
// registered with, then stores the passkey.
func (s *Service) storeSetupPasskey(ctx context.Context, handle []byte, cred auth.PasskeyCredential) (auth.PasskeyCredential, error) {
	stored, err := s.store.EnsureUserHandle(ctx, cred.UserID, handle)
	if err != nil {
		return auth.PasskeyCredential{}, err
	}
	if !bytes.Equal(stored, handle) {
		return auth.PasskeyCredential{}, errors.New("the new admin already has another user handle")
	}
	saved, _, err := s.store.AddPasskey(ctx, cred)
	return saved, err
}
