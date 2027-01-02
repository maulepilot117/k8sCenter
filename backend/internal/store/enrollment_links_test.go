package store

// enrollment_links_test.go — enrollment links. Env-gated through testDB.
// Token hashes are derived from the owner id (testBytes), so the primary key
// is test-controlled (isolation contract in testdb_test.go).

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kubecenter/kubecenter/internal/auth"
)

func activeLinkCount(t *testing.T, pool *pgxpool.Pool, userID string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM enrollment_links
		WHERE user_id = $1 AND used_at IS NULL AND superseded_at IS NULL`, userID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestEnrollmentLinks_PendingOnlyAfterOwnerLock(t *testing.T) {
	pool := testDB(t)
	ctx := t.Context()
	s := NewPasskeyStore(pool)
	id := newPasskeyUser(t, NewUserStore(pool), s)
	issue := func() error {
		_, err := s.IssuePendingEnrollmentLink(ctx, id, testBytes(id, "onboarding", 32), "admin")
		return err
	}
	if err := issue(); !errors.Is(err, auth.ErrEnrollmentComplete) {
		t.Fatalf("pending issuance for password user: %v", err)
	}
	if _, err := pool.Exec(ctx, "UPDATE local_users SET password_phc=NULL WHERE id=$1", id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IssuePendingEnrollmentLink(ctx, id, testBytes(id, "initial", 32), "admin"); err != nil {
		t.Fatal(err)
	}
	// Simulate the transaction registering the first passkey. The issuance
	// statement starts before the credential exists and waits for our lock.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := lockPasskeyOwner(ctx, tx, id); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- issue() }()
	start := time.Now()
	for {
		var blocked bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM pg_locks WHERE NOT granted
			AND pg_backend_pid()=ANY(pg_blocking_pids(pid)))`).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		if time.Since(start) > 5*time.Second {
			t.Fatal("issuance did not wait for the account lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, _, err := insertPasskeyTx(ctx, tx, testPasskey(id, "first")); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, auth.ErrEnrollmentComplete) {
		t.Fatalf("pending issuance after enrollment: %v", err)
	}
	if _, err := s.ActiveEnrollmentLink(ctx, testBytes(id, "initial", 32)); err != nil {
		t.Fatalf("rejected issue superseded the existing link: %v", err)
	}
	if _, err := s.IssueEnrollmentLink(ctx, id, testBytes(id, "recovery", 32), auth.LinkPurposeEnroll, "admin"); err != nil {
		t.Fatalf("generic recovery refused: %v", err)
	}
}

func TestEnrollmentLinks_IssueAndActive(t *testing.T) {
	pool := testDB(t)
	ctx := t.Context()
	users, s := NewUserStore(pool), NewPasskeyStore(pool)
	id := newPasskeyUser(t, users, s)
	hash := testBytes(id, "link-a", 32)

	link, err := s.IssueEnrollmentLink(ctx, id, hash, auth.LinkPurposeEnroll, "admin-1")
	if err != nil {
		t.Fatalf("IssueEnrollmentLink: %v", err)
	}
	if link.UserID != id || link.Purpose != auth.LinkPurposeEnroll || link.IssuedBy != "admin-1" {
		t.Errorf("issued link = %+v", link)
	}
	if ttl := link.ExpiresAt.Sub(link.CreatedAt); ttl != auth.EnrollLinkTTL {
		t.Errorf("enroll link lifetime = %v, want %v", ttl, auth.EnrollLinkTTL)
	}
	if got, err := s.ActiveEnrollmentLink(ctx, hash); err != nil || got.UserID != id {
		t.Errorf("ActiveEnrollmentLink = %+v, %v", got, err)
	}

	recovery, err := s.IssueEnrollmentLink(ctx, id, testBytes(id, "link-r", 32), auth.LinkPurposeRecovery, "system:recovery")
	if err != nil {
		t.Fatal(err)
	}
	if ttl := recovery.ExpiresAt.Sub(recovery.CreatedAt); ttl != auth.RecoveryLinkTTL {
		t.Errorf("recovery link lifetime = %v, want %v", ttl, auth.RecoveryLinkTTL)
	}

	for _, tc := range []struct {
		name     string
		userID   string
		hash     []byte
		purpose  auth.EnrollmentLinkPurpose
		issuedBy string
		want     error
	}{
		{"missing user", id + "-missing", testBytes(id, "x1", 32), auth.LinkPurposeEnroll, "admin", auth.ErrUserNotFound},
		{"short hash", id, []byte("short"), auth.LinkPurposeEnroll, "admin", auth.ErrEnrollmentLinkInvalid},
	} {
		if _, err := s.IssueEnrollmentLink(ctx, tc.userID, tc.hash, tc.purpose, tc.issuedBy); !errors.Is(err, tc.want) {
			t.Errorf("issue with %s = %v, want %v", tc.name, err, tc.want)
		}
	}
	if _, err := s.IssueEnrollmentLink(ctx, id, testBytes(id, "x2", 32), "other", "admin"); err == nil {
		t.Error("issue with an unknown purpose succeeded")
	}
	if _, err := s.IssueEnrollmentLink(ctx, id, testBytes(id, "x3", 32), auth.LinkPurposeEnroll, ""); err == nil {
		t.Error("issue without an issuer succeeded")
	}
	if _, err := s.ActiveEnrollmentLink(ctx, testBytes(id, "unknown", 32)); !errors.Is(err, auth.ErrEnrollmentLinkInvalid) {
		t.Errorf("unknown link = %v, want ErrEnrollmentLinkInvalid", err)
	}
}

// Covers AE3: issuing link B supersedes link A; A no longer works, B does.
func TestEnrollmentLinks_IssueSupersedes(t *testing.T) {
	pool := testDB(t)
	ctx := t.Context()
	users, s := NewUserStore(pool), NewPasskeyStore(pool)
	id := newPasskeyUser(t, users, s)
	a, b := testBytes(id, "link-a", 32), testBytes(id, "link-b", 32)

	if _, err := s.IssueEnrollmentLink(ctx, id, a, auth.LinkPurposeEnroll, "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IssueEnrollmentLink(ctx, id, b, auth.LinkPurposeEnroll, "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ActiveEnrollmentLink(ctx, a); !errors.Is(err, auth.ErrEnrollmentLinkInvalid) {
		t.Errorf("superseded link A active = %v, want ErrEnrollmentLinkInvalid", err)
	}
	if _, _, _, err := s.RedeemEnrollmentLink(ctx, a, testPasskey(id, "via-a")); !errors.Is(err, auth.ErrEnrollmentLinkInvalid) {
		t.Errorf("redeeming superseded link A = %v, want ErrEnrollmentLinkInvalid", err)
	}
	if _, _, _, err := s.RedeemEnrollmentLink(ctx, b, testPasskey(id, "via-b")); err != nil {
		t.Errorf("redeeming link B: %v", err)
	}
	if n := activeLinkCount(t, pool, id); n != 0 {
		t.Errorf("open links after redeeming B = %d, want 0", n)
	}
}

// recover-admin --one-time-password ends the account's open link without
// issuing another; a redeemed link stays redeemed and is not counted.
func TestEnrollmentLinks_SupersedeWithoutIssue(t *testing.T) {
	pool := testDB(t)
	ctx := t.Context()
	users, s := NewUserStore(pool), NewPasskeyStore(pool)
	id := newPasskeyUser(t, users, s)
	used, open := testBytes(id, "used", 32), testBytes(id, "open", 32)

	if _, err := s.IssueEnrollmentLink(ctx, id, used, auth.LinkPurposeEnroll, "admin"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.RedeemEnrollmentLink(ctx, used, testPasskey(id, "via-used")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IssueEnrollmentLink(ctx, id, open, auth.LinkPurposeRecovery, "system:recovery"); err != nil {
		t.Fatal(err)
	}

	n, err := s.SupersedeEnrollmentLinks(ctx, id)
	if err != nil || n != 1 {
		t.Fatalf("SupersedeEnrollmentLinks = %d, %v; want 1, nil", n, err)
	}
	if _, err := s.ActiveEnrollmentLink(ctx, open); !errors.Is(err, auth.ErrEnrollmentLinkInvalid) {
		t.Errorf("superseded link active = %v, want ErrEnrollmentLinkInvalid", err)
	}
	if _, _, _, err := s.RedeemEnrollmentLink(ctx, open, testPasskey(id, "via-open")); !errors.Is(err, auth.ErrEnrollmentLinkInvalid) {
		t.Errorf("redeeming superseded link = %v, want ErrEnrollmentLinkInvalid", err)
	}
	if n, err := s.SupersedeEnrollmentLinks(ctx, id); err != nil || n != 0 {
		t.Errorf("second SupersedeEnrollmentLinks = %d, %v; want 0, nil", n, err)
	}
	if _, err := s.SupersedeEnrollmentLinks(ctx, "no-such-user"); !errors.Is(err, auth.ErrUserNotFound) {
		t.Errorf("unknown account = %v, want ErrUserNotFound", err)
	}
}

// An expired, unused link cannot be used and is superseded by the next issue.
func TestEnrollmentLinks_Expired(t *testing.T) {
	pool := testDB(t)
	ctx := t.Context()
	users, s := NewUserStore(pool), NewPasskeyStore(pool)
	id := newPasskeyUser(t, users, s)
	old := testBytes(id, "old", 32)
	if _, err := pool.Exec(ctx, `INSERT INTO enrollment_links (token_hash, user_id, purpose, issued_by, created_at, expires_at)
		VALUES ($1, $2, 'enroll', 'admin', now() - interval '2 days', now() - interval '1 day')`, old, id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ActiveEnrollmentLink(ctx, old); !errors.Is(err, auth.ErrEnrollmentLinkInvalid) {
		t.Errorf("expired link active = %v, want ErrEnrollmentLinkInvalid", err)
	}
	if _, _, _, err := s.RedeemEnrollmentLink(ctx, old, testPasskey(id, "a")); !errors.Is(err, auth.ErrEnrollmentLinkInvalid) {
		t.Errorf("redeeming an expired link = %v, want ErrEnrollmentLinkInvalid", err)
	}
	if _, err := s.IssueEnrollmentLink(ctx, id, testBytes(id, "new", 32), auth.LinkPurposeEnroll, "admin"); err != nil {
		t.Fatalf("issuing over an expired unused link: %v", err)
	}
	var superseded bool
	if err := pool.QueryRow(ctx, `SELECT superseded_at IS NOT NULL FROM enrollment_links WHERE token_hash = $1`, old).Scan(&superseded); err != nil || !superseded {
		t.Errorf("expired link superseded = %v, %v; want true", superseded, err)
	}
}

// Redemption registers the passkey for the link's account whatever the
// request says, removes the password on a first passkey, and bumps the epoch.
func TestEnrollmentLinks_Redeem(t *testing.T) {
	pool := testDB(t)
	ctx := t.Context()
	users, s := NewUserStore(pool), NewPasskeyStore(pool)
	owner := newPasskeyUser(t, users, s)
	attacker := newPasskeyUser(t, users, s)
	hash := testBytes(owner, "link", 32)
	if _, err := s.IssueEnrollmentLink(ctx, owner, hash, auth.LinkPurposeEnroll, "admin"); err != nil {
		t.Fatal(err)
	}

	cred := testPasskey(owner, "a")
	cred.UserID = attacker // a request naming another account is ignored
	stored, link, epoch, err := s.RedeemEnrollmentLink(ctx, hash, cred)
	if err != nil {
		t.Fatalf("RedeemEnrollmentLink: %v", err)
	}
	if stored.UserID != owner || link.UserID != owner {
		t.Errorf("passkey owner = %q, link owner = %q; want %q for both", stored.UserID, link.UserID, owner)
	}
	if epoch != 1 {
		t.Errorf("epoch after redemption = %d, want 1", epoch)
	}
	if !passwordIsNull(t, users, owner) {
		t.Error("password kept after the first passkey came from a link")
	}
	if list, _ := s.ListPasskeys(ctx, attacker); len(list) != 0 {
		t.Errorf("the account named in the request got %d passkeys", len(list))
	}
	if _, _, _, err := s.RedeemEnrollmentLink(ctx, hash, testPasskey(owner, "b")); !errors.Is(err, auth.ErrEnrollmentLinkInvalid) {
		t.Errorf("redeeming a used link = %v, want ErrEnrollmentLinkInvalid", err)
	}

	// A second link on an account that already has a passkey adds another
	// and still bumps the epoch, ending the sessions of whoever lost access.
	second := testBytes(owner, "link-2", 32)
	if _, err := s.IssueEnrollmentLink(ctx, owner, second, auth.LinkPurposeRecovery, "system:recovery"); err != nil {
		t.Fatal(err)
	}
	if _, _, epoch, err := s.RedeemEnrollmentLink(ctx, second, testPasskey(owner, "c")); err != nil || epoch != 2 {
		t.Errorf("second redemption epoch = %d, %v; want 2", epoch, err)
	}
	if list, err := s.ListPasskeys(ctx, owner); err != nil || len(list) != 2 {
		t.Errorf("owner passkeys = %d, %v; want 2", len(list), err)
	}
}

// A failed passkey insert leaves the link unused, so the user can retry.
func TestEnrollmentLinks_RedeemIsAtomic(t *testing.T) {
	pool := testDB(t)
	ctx := t.Context()
	users, s := NewUserStore(pool), NewPasskeyStore(pool)
	id := newPasskeyUser(t, users, s)
	if _, _, err := s.AddPasskey(ctx, testPasskey(id, "a")); err != nil {
		t.Fatal(err)
	}
	hash := testBytes(id, "link", 32)
	if _, err := s.IssueEnrollmentLink(ctx, id, hash, auth.LinkPurposeEnroll, "admin"); err != nil {
		t.Fatal(err)
	}
	epochBefore, err := users.SessionEpoch(ctx, id)
	if err != nil {
		t.Fatal(err)
	}

	if _, _, _, err := s.RedeemEnrollmentLink(ctx, hash, testPasskey(id, "a")); !errors.Is(err, auth.ErrDuplicatePasskey) {
		t.Fatalf("redeeming with a duplicate credential = %v, want ErrDuplicatePasskey", err)
	}
	if _, err := s.ActiveEnrollmentLink(ctx, hash); err != nil {
		t.Errorf("link after a failed redemption = %v, want still active", err)
	}
	if epoch, err := users.SessionEpoch(ctx, id); err != nil || epoch != epochBefore {
		t.Errorf("epoch after a failed redemption = %d, %v; want %d", epoch, err, epochBefore)
	}
	if _, _, _, err := s.RedeemEnrollmentLink(ctx, hash, testPasskey(id, "b")); err != nil {
		t.Errorf("retrying with a new passkey: %v", err)
	}
}

// Two concurrent issues for one account both succeed and leave one active
// link. The rendezvous holds the first issue after it supersedes until the
// second has too: with the owner lock the second waits instead, and without
// it both find nothing to supersede and the second insert hits the unique
// index.
func TestEnrollmentLinks_ConcurrentIssue(t *testing.T) {
	setup := testDB(t)
	ctx := t.Context()
	users := NewUserStore(setup)
	rv := newIncidentLockRendezvous("UPDATE enrollment_links SET superseded_at = now()")
	s := NewPasskeyStore(testDBWithOptions(t, 4, func(c *pgxpool.Config) { c.ConnConfig.Tracer = rv }))
	id := newPasskeyUser(t, users, NewPasskeyStore(setup))

	var wg sync.WaitGroup
	for _, label := range []string{"a", "b"} {
		wg.Go(func() {
			if _, err := s.IssueEnrollmentLink(ctx, id, testBytes(id, "link-"+label, 32), auth.LinkPurposeEnroll, "admin"); err != nil {
				t.Errorf("concurrent issue %s: %v", label, err)
			}
		})
	}
	wg.Wait()
	if n := activeLinkCount(t, setup, id); n != 1 {
		t.Errorf("active links after two concurrent issues = %d, want 1", n)
	}
}

// Two concurrent redemptions of one link register exactly one passkey.
func TestEnrollmentLinks_ConcurrentRedeem(t *testing.T) {
	pool := testDBWithMaxConns(t, 4)
	ctx := t.Context()
	users, s := NewUserStore(pool), NewPasskeyStore(pool)
	id := newPasskeyUser(t, users, s)
	hash := testBytes(id, "link", 32)
	if _, err := s.IssueEnrollmentLink(ctx, id, hash, auth.LinkPurposeEnroll, "admin"); err != nil {
		t.Fatal(err)
	}

	var ok, invalid atomic.Int32
	var wg sync.WaitGroup
	for _, label := range []string{"a", "b"} {
		wg.Go(func() {
			_, _, _, err := s.RedeemEnrollmentLink(ctx, hash, testPasskey(id, label))
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, auth.ErrEnrollmentLinkInvalid):
				invalid.Add(1)
			default:
				t.Errorf("concurrent redeem: %v", err)
			}
		})
	}
	wg.Wait()
	if ok.Load() != 1 || invalid.Load() != 1 {
		t.Errorf("concurrent redemptions: %d succeeded, %d refused; want 1 and 1", ok.Load(), invalid.Load())
	}
	if list, err := s.ListPasskeys(ctx, id); err != nil || len(list) != 1 {
		t.Errorf("passkeys after concurrent redemptions = %d, %v; want 1", len(list), err)
	}
}
