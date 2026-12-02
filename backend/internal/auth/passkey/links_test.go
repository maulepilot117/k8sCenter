package passkey

import (
	"context"
	"crypto/sha256"
	"errors"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/auth/passkey/passkeytest"
)

// A token is 256 random bits, base64url without padding, and its hash is
// the SHA-256 of those bits. Text that is not a token is the one invalid-link
// error.
func TestEnrollmentToken(t *testing.T) {
	token, hash, err := NewEnrollmentToken()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := tokenEncoding.DecodeString(token)
	if err != nil || len(raw) != 32 || len(token) != 43 {
		t.Fatalf("token %q decodes to %d bytes, %v; want 32 bytes of base64url", token, len(raw), err)
	}
	if sum := sha256.Sum256(raw); string(sum[:]) != string(hash) {
		t.Error("hash is not the SHA-256 of the token's bytes")
	}
	if got, err := HashEnrollmentToken(token); err != nil || string(got) != string(hash) {
		t.Errorf("HashEnrollmentToken = %x, %v; want %x", got, err, hash)
	}
	other, _, _ := NewEnrollmentToken()
	if other == token {
		t.Error("two tokens are the same")
	}
	for _, bad := range []string{"", "not a token!", token[:42], token + "AA", tokenEncoding.EncodeToString(make([]byte, 16))} {
		if _, err := HashEnrollmentToken(bad); !errors.Is(err, auth.ErrEnrollmentLinkInvalid) {
			t.Errorf("HashEnrollmentToken(%q) = %v; want ErrEnrollmentLinkInvalid", bad, err)
		}
	}
}

// issueLink issues an enroll link for userID and returns its token.
func (f *fixture) issueLink(t *testing.T, userID string) string {
	t.Helper()
	token, link, err := f.svc.IssueEnrollmentLink(context.Background(), userID, auth.LinkPurposeEnroll, "admin")
	if err != nil {
		t.Fatalf("IssueEnrollmentLink: %v", err)
	}
	if link.UserID != userID || link.IssuedBy != "admin" || link.Purpose != auth.LinkPurposeEnroll {
		t.Errorf("link = %+v; want an enroll link for %s issued by admin", link, userID)
	}
	return token
}

// Covers AE3 and R11/R12: a superseded link fails; the current one
// registers a passkey on its account (the owner comes from the link),
// turns the account's password off, moves its epoch, and is then used up.
func TestEnrollment_SupersededAndRedeemed(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	phc := "$argon2id$v=19$m=65536,t=1,p=4$c2FsdA$aGFzaA"
	if err := f.users.Create(ctx, auth.UserRecord{ID: "u3", Username: "carol", PasswordPHC: &phc}); err != nil {
		t.Fatal(err)
	}
	a := f.issueLink(t, "u3")
	b := f.issueLink(t, "u3")

	if _, _, err := f.svc.BeginEnrollment(ctx, a); !errors.Is(err, auth.ErrEnrollmentLinkInvalid) {
		t.Errorf("begin with superseded link A = %v; want ErrEnrollmentLinkInvalid", err)
	}
	signer := passkeytest.NewAuthenticator(t, testRPID, testOrigin)
	creation, ceremony, err := f.svc.BeginEnrollment(ctx, b)
	if err != nil {
		t.Fatalf("begin with link B: %v", err)
	}
	before, _ := f.store.SessionEpoch(ctx, "u3")
	cred, epoch, err := f.svc.FinishEnrollment(ctx, b, ceremony, signer.Create(t, creation), "Laptop")
	if err != nil || cred.UserID != "u3" || cred.Name != "Laptop" || epoch <= before {
		t.Fatalf("finish = %+v, epoch %d, %v; want Laptop on u3 past epoch %d", cred, epoch, err, before)
	}
	if rec, _ := f.users.GetByID(ctx, "u3"); rec.PasswordPHC != nil {
		t.Error("the account kept its password after its first passkey")
	}
	if _, _, err := f.svc.BeginEnrollment(ctx, b); !errors.Is(err, auth.ErrEnrollmentLinkInvalid) {
		t.Errorf("begin with the used link = %v; want ErrEnrollmentLinkInvalid", err)
	}
}

// Begin checks the link without using it: two begins and one finish
// succeed, and the second finish fails because the link is used.
func TestEnrollment_BeginDoesNotUseTheLink(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	token := f.issueLink(t, f.userID)
	signer := passkeytest.NewAuthenticator(t, testRPID, testOrigin)

	first, firstID, err := f.svc.BeginEnrollment(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	second, secondID, err := f.svc.BeginEnrollment(ctx, token)
	if err != nil {
		t.Fatalf("second begin: %v", err)
	}
	if _, _, err := f.svc.FinishEnrollment(ctx, token, secondID, signer.Create(t, second), "Laptop"); err != nil {
		t.Fatalf("finish after two begins: %v", err)
	}
	other := passkeytest.NewAuthenticator(t, testRPID, testOrigin)
	if _, _, err := f.svc.FinishEnrollment(ctx, token, firstID, other.Create(t, first), "Phone"); !errors.Is(err, auth.ErrEnrollmentLinkInvalid) {
		t.Errorf("finishing the first ceremony after the link was used = %v; want ErrEnrollmentLinkInvalid", err)
	}
	if list, _ := f.store.ListPasskeys(ctx, f.userID); len(list) != 1 {
		t.Errorf("passkeys = %d; want 1", len(list))
	}
}

// A finish must carry the token its ceremony was begun with: another
// account's valid token, a ceremony begun without a link, or text that is
// not a token cannot finish it, and an expired link cannot be begun.
func TestEnrollment_BoundToItsLink(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	alices := f.issueLink(t, f.userID)
	bobs := f.issueLink(t, "u2")
	signer := passkeytest.NewAuthenticator(t, testRPID, testOrigin)

	creation, ceremony, err := f.svc.BeginEnrollment(ctx, alices)
	if err != nil {
		t.Fatal(err)
	}
	response := signer.Create(t, creation)
	if _, _, err := f.svc.FinishEnrollment(ctx, bobs, ceremony, response, "Laptop"); !errors.Is(err, ErrVerification) {
		t.Errorf("finishing alice's ceremony with bob's token = %v; want ErrVerification", err)
	}

	creation, own, err := f.svc.BeginRegistration(ctx, f.userID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.FinishEnrollment(ctx, alices, own, signer.Create(t, creation), "Laptop"); !errors.Is(err, ErrVerification) {
		t.Errorf("finishing a ceremony begun without a link = %v; want ErrVerification", err)
	}
	if _, _, err := f.svc.FinishEnrollment(ctx, "not a token", ceremony, response, "Laptop"); !errors.Is(err, auth.ErrEnrollmentLinkInvalid) {
		t.Errorf("finishing with text that is not a token = %v; want ErrEnrollmentLinkInvalid", err)
	}
	for _, id := range []string{f.userID, "u2"} {
		if list, _ := f.store.ListPasskeys(ctx, id); len(list) != 0 {
			t.Errorf("%s holds %d passkeys; want 0", id, len(list))
		}
	}
	if _, err := f.store.ActiveEnrollmentLink(ctx, mustHash(t, bobs)); err != nil {
		t.Errorf("bob's link after a refused finish = %v; want it still active", err)
	}

	f.store.Now = func() time.Time { return time.Now().Add(auth.EnrollLinkTTL + time.Minute) }
	if _, _, err := f.svc.BeginEnrollment(ctx, bobs); !errors.Is(err, auth.ErrEnrollmentLinkInvalid) {
		t.Errorf("begin with an expired link = %v; want ErrEnrollmentLinkInvalid", err)
	}
	if _, _, err := f.svc.BeginEnrollment(ctx, "not a token"); !errors.Is(err, auth.ErrEnrollmentLinkInvalid) {
		t.Errorf("begin with text that is not a token = %v; want ErrEnrollmentLinkInvalid", err)
	}
}

func mustHash(t *testing.T, token string) []byte {
	t.Helper()
	h, err := HashEnrollmentToken(token)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// Issuing a link for an account that does not exist fails, and nothing
// about the token leaks into the error.
func TestIssueEnrollmentLink_UnknownAccount(t *testing.T) {
	f := newFixture(t)
	token, _, err := f.svc.IssueEnrollmentLink(context.Background(), "ghost", auth.LinkPurposeEnroll, "admin")
	if !errors.Is(err, auth.ErrUserNotFound) || token != "" {
		t.Errorf("issue for a missing account = %q, %v; want no token and ErrUserNotFound", token, err)
	}
}
