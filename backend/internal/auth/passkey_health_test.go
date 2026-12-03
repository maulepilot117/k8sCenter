package auth

import (
	"slices"
	"strings"
	"testing"
)

// Covers R3: passkeys bound to another hostname, and passwordless accounts
// while passkeys are off, are both reported; nothing else is.
func TestCheckPasskeyHealth(t *testing.T) {
	inv := PasskeyInventory{
		CredentialsByRPID: map[string]int{
			"k8s.example.com": 4,
			"old.example.com": 2,
			"a.example.com":   1,
			"empty.example":   0,
		},
		PasswordlessAccounts: 3,
	}

	for _, tc := range []struct {
		name      string
		rpID      string
		available bool
		foreign   []string
		creds     int
		stranded  int
	}{
		{"configured hostname, others stored", "k8s.example.com", true, []string{"a.example.com", "old.example.com"}, 3, 0},
		{"hostname changed", "new.example.com", true, []string{"a.example.com", "k8s.example.com", "old.example.com"}, 7, 0},
		{"passkeys turned off", "", false, nil, 0, 3},
	} {
		h := CheckPasskeyHealth(inv, tc.rpID, tc.available)
		if !slices.Equal(h.ForeignRPIDs, tc.foreign) || h.ForeignCredentials != tc.creds || h.StrandedAccounts != tc.stranded {
			t.Errorf("%s: got %+v; want foreign %v (%d passkeys), stranded %d", tc.name, h, tc.foreign, tc.creds, tc.stranded)
		}
		if h.OK() {
			t.Errorf("%s: OK() = true with a stranding condition", tc.name)
		}
	}

	healthy := []struct {
		name      string
		inv       PasskeyInventory
		rpID      string
		available bool
	}{
		{"every passkey on the configured hostname", PasskeyInventory{CredentialsByRPID: map[string]int{"k8s.example.com": 5}, PasswordlessAccounts: 2}, "k8s.example.com", true},
		{"passkeys off, every account has a password", PasskeyInventory{CredentialsByRPID: map[string]int{"old.example.com": 1}}, "", false},
		{"nothing stored", PasskeyInventory{}, "k8s.example.com", true},
	}
	for _, tc := range healthy {
		h := CheckPasskeyHealth(tc.inv, tc.rpID, tc.available)
		if !h.OK() || len(h.Warnings(tc.rpID)) != 0 {
			t.Errorf("%s: got %+v, warnings %q; want healthy", tc.name, h, h.Warnings(tc.rpID))
		}
	}
}

func TestPasskeyHealthWarnings(t *testing.T) {
	h := CheckPasskeyHealth(PasskeyInventory{CredentialsByRPID: map[string]int{"old.example.com": 2}}, "new.example.com", true)
	w := h.Warnings("new.example.com")
	if len(w) != 1 || !strings.Contains(w[0], "2 passkey(s)") || !strings.Contains(w[0], "old.example.com") || !strings.Contains(w[0], `"new.example.com"`) {
		t.Errorf("hostname warning = %q; want the count, the stored and the configured hostname", w)
	}

	h = CheckPasskeyHealth(PasskeyInventory{PasswordlessAccounts: 4}, "", false)
	w = h.Warnings("")
	if len(w) != 1 || !strings.Contains(w[0], "4 local account(s)") || !strings.Contains(w[0], "auth.passkeys.rpid is empty") {
		t.Errorf("stranded warning = %q; want the count and the empty setting", w)
	}
}

// Covers KTD4's derivation: any passkey means passkey sign-in, whatever the
// password; neither means awaiting enrollment.
func TestDeriveSignInMethod(t *testing.T) {
	for _, tc := range []struct {
		hasPassword bool
		passkeys    int
		want        SignInMethod
	}{
		{true, 0, SignInPassword},
		{false, 0, SignInAwaitingEnrollment},
		{false, 1, SignInPasskey},
		{false, 3, SignInPasskey},
		{true, 2, SignInPasskey},
	} {
		if got := DeriveSignInMethod(tc.hasPassword, tc.passkeys); got != tc.want {
			t.Errorf("DeriveSignInMethod(%v, %d) = %q; want %q", tc.hasPassword, tc.passkeys, got, tc.want)
		}
	}
}
