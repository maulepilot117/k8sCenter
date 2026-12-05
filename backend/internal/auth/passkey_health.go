package auth

// passkey_health.go — conditions that strand passkey users (passkey plan
// U9, R3). Every passkey is bound to the RP ID it was registered under, and
// an account without a password can sign in only with a passkey. Changing the
// passkey hostname (Settings > Authentication, or the auth.passkeys.rpid
// preset) therefore locks those users out. The backend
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
	// enrollment link (or, before a passkey hostname is saved, a password reset).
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
	// PasskeyOnlyAccounts counts local accounts with no password: they
	// sign in with a passkey or not at all.
	PasskeyOnlyAccounts int
}

// PasskeyHealth is what is wrong, if anything, between the stored passkeys
// and the passkey hostname in force.
type PasskeyHealth struct {
	// ForeignRPIDs are stored RP IDs other than the hostname in force,
	// sorted; passkeys bound to them no longer work. Empty before a hostname
	// is saved, which StrandedAccounts reports instead.
	ForeignRPIDs []string
	// ForeignCredentials counts the passkeys bound to ForeignRPIDs.
	ForeignCredentials int
	// StrandedAccounts counts passwordless accounts while no hostname is in
	// force: none of them can sign in.
	StrandedAccounts int
}

// OK reports that nothing strands a passkey user.
func (h PasskeyHealth) OK() bool {
	return len(h.ForeignRPIDs) == 0 && h.StrandedAccounts == 0
}

// Warnings phrases each condition for the operator, naming the setting and
// the way out. rpID is the hostname in force.
func (h PasskeyHealth) Warnings(rpID string) []string {
	var out []string
	if len(h.ForeignRPIDs) > 0 {
		out = append(out, fmt.Sprintf(
			"%d passkey(s) are registered for %s, but the passkey hostname is %q, so they no longer work. "+
				"Change the hostname back under Settings > Authentication (or auth.passkeys.rpid, when the deployment sets it), "+
				"or reset the affected users (admin password reset or recover-admin).",
			h.ForeignCredentials, strings.Join(h.ForeignRPIDs, ", "), rpID))
	}
	if h.StrandedAccounts > 0 {
		out = append(out, fmt.Sprintf(
			"%d local account(s) have no password and can sign in only with a passkey, but no passkey hostname is saved. "+
				"Save the hostname they registered on under Settings > Authentication, or reset their passwords.",
			h.StrandedAccounts))
	}
	return out
}

// CheckPasskeyHealth compares inv with rpID, the passkey hostname in force.
// available is whether one is in force at all (passkey.Hostnames.Current).
func CheckPasskeyHealth(inv PasskeyInventory, rpID string, available bool) PasskeyHealth {
	var h PasskeyHealth
	if !available {
		h.StrandedAccounts = inv.PasskeyOnlyAccounts
		return h
	}
	for _, stored := range slices.Sorted(maps.Keys(inv.CredentialsByRPID)) {
		if n := inv.CredentialsByRPID[stored]; stored != rpID && n > 0 {
			h.ForeignRPIDs = append(h.ForeignRPIDs, stored)
			h.ForeignCredentials += n
		}
	}
	return h
}
