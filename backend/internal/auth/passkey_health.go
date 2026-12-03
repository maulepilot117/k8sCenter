package auth

// passkey_health.go — conditions that strand passkey users (passkey plan
// U9, R3). Every passkey is bound to the RP ID it was registered under, and
// an account without a password can sign in only with a passkey. Changing or
// clearing auth.passkeys.rpid therefore locks those users out. The backend
// logs these conditions at startup; the admin user page (U16) shows the
// same ones from the same function, beside each account's sign-in method.

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// SignInMethod is how a local account signs in. It is derived from the
// account's password and passkeys, never stored (KTD4).
type SignInMethod string

const (
	SignInPassword SignInMethod = "password"
	SignInPasskey  SignInMethod = "passkey"
	// SignInAwaitingEnrollment is an account with neither: it waits for an
	// enrollment link (or, while passkeys are off, a password reset).
	SignInAwaitingEnrollment SignInMethod = "awaiting_enrollment"
)

// DeriveSignInMethod is KTD4's rule: passkeys present means passkey, no
// password and no passkeys means awaiting enrollment, otherwise password.
func DeriveSignInMethod(hasPassword bool, passkeys int) SignInMethod {
	switch {
	case passkeys > 0:
		return SignInPasskey
	case !hasPassword:
		return SignInAwaitingEnrollment
	default:
		return SignInPassword
	}
}

// PasskeyUsage is one account's passkeys at a glance, for the admin user
// list.
type PasskeyUsage struct {
	Count int
	// LastUsedAt is the latest sign-in or step-up with any of them; nil
	// when none has been used.
	LastUsedAt *time.Time
}

// PasskeyInventory is what the store holds that passkey health depends on.
type PasskeyInventory struct {
	// CredentialsByRPID counts registered passkeys by the RP ID each was
	// registered under.
	CredentialsByRPID map[string]int
	// PasswordlessAccounts counts local accounts with no password: they
	// sign in with a passkey or not at all.
	PasswordlessAccounts int
}

// PasskeyHealth is what is wrong, if anything, between the stored passkeys
// and the configuration.
type PasskeyHealth struct {
	// ForeignRPIDs are stored RP IDs other than the configured one, sorted;
	// passkeys bound to them no longer work. Empty while passkeys are
	// unavailable, which StrandedAccounts reports instead.
	ForeignRPIDs []string
	// ForeignCredentials counts the passkeys bound to ForeignRPIDs.
	ForeignCredentials int
	// StrandedAccounts counts passwordless accounts while passkeys are
	// unavailable: none of them can sign in.
	StrandedAccounts int
}

// OK reports that nothing strands a passkey user.
func (h PasskeyHealth) OK() bool {
	return len(h.ForeignRPIDs) == 0 && h.StrandedAccounts == 0
}

// Warnings phrases each condition for the operator, naming the setting and
// the way out.
func (h PasskeyHealth) Warnings(configuredRPID string) []string {
	var out []string
	if len(h.ForeignRPIDs) > 0 {
		out = append(out, fmt.Sprintf(
			"%d passkey(s) are registered for %s, but auth.passkeys.rpid is %q, so they no longer work. "+
				"Set rpid back, or reset the affected users (admin password reset or recover-admin).",
			h.ForeignCredentials, strings.Join(h.ForeignRPIDs, ", "), configuredRPID))
	}
	if h.StrandedAccounts > 0 {
		out = append(out, fmt.Sprintf(
			"%d local account(s) have no password and can sign in only with a passkey, but passkeys are not configured "+
				"(auth.passkeys.rpid is empty). Set rpid to the hostname they registered on, or reset their passwords.",
			h.StrandedAccounts))
	}
	return out
}

// CheckPasskeyHealth compares inv with the configured RP ID. available is
// whether passkeys are configured (config.PasskeysConfig.Available).
func CheckPasskeyHealth(inv PasskeyInventory, configuredRPID string, available bool) PasskeyHealth {
	var h PasskeyHealth
	if !available {
		h.StrandedAccounts = inv.PasswordlessAccounts
		return h
	}
	for _, rpID := range slices.Sorted(maps.Keys(inv.CredentialsByRPID)) {
		if n := inv.CredentialsByRPID[rpID]; rpID != configuredRPID && n > 0 {
			h.ForeignRPIDs = append(h.ForeignRPIDs, rpID)
			h.ForeignCredentials += n
		}
	}
	return h
}
