package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/kubecenter/kubecenter/internal/auth"
)

// enrollment_links.go — PostgreSQL enrollment links (passkey plan U8, KTD11,
// KTD20; table enrollment_links from migration 000035). Implements
// auth.EnrollmentLinkStore on PasskeyStore, because redeeming a link
// registers a passkey in the same transaction.
//
// A link is active while used_at and superseded_at are NULL and expires_at
// is after the database's now(). The partial unique index
// enrollment_links_one_open_per_user_idx allows one unused, unsuperseded
// link per account; issuing supersedes the old one first.

var _ auth.EnrollmentLinkStore = (*PasskeyStore)(nil)

const enrollmentLinkColumns = `token_hash, user_id, purpose, issued_by, created_at, expires_at`

func scanEnrollmentLink(row pgx.Row) (auth.EnrollmentLink, error) {
	var l auth.EnrollmentLink
	var purpose string
	err := row.Scan(&l.TokenHash, &l.UserID, &purpose, &l.IssuedBy, &l.CreatedAt, &l.ExpiresAt)
	l.Purpose = auth.EnrollmentLinkPurpose(purpose)
	return l, err
}

// IssueEnrollmentLink supersedes the account's unused link, if any, and
// stores the new one. The owner row is locked first (KTD20), so concurrent
// issues for one account serialize and leave exactly one active link.
func (s *PasskeyStore) IssueEnrollmentLink(ctx context.Context, userID string, tokenHash []byte, purpose auth.EnrollmentLinkPurpose, issuedBy string) (auth.EnrollmentLink, error) {
	return s.issueLink(ctx, userID, tokenHash, purpose, issuedBy, false)
}

func (s *PasskeyStore) IssuePendingEnrollmentLink(ctx context.Context, userID string, tokenHash []byte, issuedBy string) (auth.EnrollmentLink, error) {
	return s.issueLink(ctx, userID, tokenHash, auth.LinkPurposeEnroll, issuedBy, true)
}

func (s *PasskeyStore) issueLink(ctx context.Context, userID string, tokenHash []byte, purpose auth.EnrollmentLinkPurpose, issuedBy string, pendingOnly bool) (auth.EnrollmentLink, error) {
	if err := validateEnrollmentLinkRequest(tokenHash, purpose, issuedBy); err != nil {
		return auth.EnrollmentLink{}, err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return auth.EnrollmentLink{}, fmt.Errorf("beginning link issue: %w", err)
	}
	defer tx.Rollback(ctx)

	var hasPassword bool
	err = tx.QueryRow(ctx, `SELECT password_phc IS NOT NULL FROM local_users WHERE id = $1 FOR UPDATE`, userID).Scan(&hasPassword)
	if errors.Is(err, pgx.ErrNoRows) {
		return auth.EnrollmentLink{}, auth.ErrUserNotFound
	}
	if err != nil {
		return auth.EnrollmentLink{}, fmt.Errorf("locking user: %w", err)
	}
	if pendingOnly {
		// A redemption may have committed while we waited for the user lock.
		// Read credentials in a new statement so its snapshot sees that commit.
		var hasPasskey bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM webauthn_credentials WHERE user_id=$1)`, userID).Scan(&hasPasskey); err != nil {
			return auth.EnrollmentLink{}, fmt.Errorf("checking pending enrollment: %w", err)
		}
		if hasPassword || hasPasskey {
			return auth.EnrollmentLink{}, auth.ErrEnrollmentComplete
		}
	}
	link, err := insertEnrollmentLinkTx(ctx, tx, userID, tokenHash, purpose, issuedBy)
	if err != nil {
		return auth.EnrollmentLink{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return auth.EnrollmentLink{}, fmt.Errorf("committing link issue: %w", err)
	}
	return link, nil
}

// validateEnrollmentLinkRequest checks a link before any transaction opens.
func validateEnrollmentLinkRequest(tokenHash []byte, purpose auth.EnrollmentLinkPurpose, issuedBy string) error {
	if err := auth.ValidateEnrollmentLinkHash(tokenHash); err != nil {
		return err
	}
	if purpose.TTL() == 0 {
		return fmt.Errorf("unknown enrollment link purpose %q", purpose)
	}
	if issuedBy == "" {
		return errors.New("enrollment link has no issuer")
	}
	return nil
}

// insertEnrollmentLinkTx supersedes the account's unused links and stores a
// new one with the purpose's TTL, in tx, which already holds the account's
// row lock (KTD20). The request was validated by
// validateEnrollmentLinkRequest.
func insertEnrollmentLinkTx(ctx context.Context, tx pgx.Tx, userID string, tokenHash []byte, purpose auth.EnrollmentLinkPurpose, issuedBy string) (auth.EnrollmentLink, error) {
	if _, err := supersedeEnrollmentLinksTx(ctx, tx, userID); err != nil {
		return auth.EnrollmentLink{}, err
	}
	link, err := scanEnrollmentLink(tx.QueryRow(ctx, `
INSERT INTO enrollment_links (token_hash, user_id, purpose, issued_by, expires_at)
VALUES ($1, $2, $3, $4, now() + make_interval(secs => $5))
RETURNING `+enrollmentLinkColumns, tokenHash, userID, string(purpose), issuedBy, purpose.TTL().Seconds()))
	if err != nil {
		return auth.EnrollmentLink{}, fmt.Errorf("inserting link: %w", err)
	}
	return link, nil
}

// supersedeEnrollmentLinksTx ends the account's unused links in tx, which
// already holds the account's row lock (KTD20), and returns how many it
// ended.
func supersedeEnrollmentLinksTx(ctx context.Context, tx pgx.Tx, userID string) (int64, error) {
	tag, err := tx.Exec(ctx, `
UPDATE enrollment_links SET superseded_at = now()
 WHERE user_id = $1 AND used_at IS NULL AND superseded_at IS NULL`, userID)
	if err != nil {
		return 0, fmt.Errorf("superseding links: %w", err)
	}
	return tag.RowsAffected(), nil
}

// SupersedeEnrollmentLinks ends the account's unused links without issuing
// a new one, and returns how many it ended (recover-admin
// --one-time-password, so a link printed by an earlier run stops working).
// It locks the owner row like a redemption does (KTD20), so a redemption
// in flight either finishes first or finds the link superseded.
func (s *PasskeyStore) SupersedeEnrollmentLinks(ctx context.Context, userID string) (int64, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("beginning link supersede: %w", err)
	}
	defer tx.Rollback(ctx)

	var locked string
	err = tx.QueryRow(ctx, `SELECT id FROM local_users WHERE id = $1 FOR UPDATE`, userID).Scan(&locked)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, auth.ErrUserNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("locking user: %w", err)
	}
	n, err := supersedeEnrollmentLinksTx(ctx, tx, userID)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("committing link supersede: %w", err)
	}
	return n, nil
}

// ActiveEnrollmentLink returns the link if it can still be redeemed.
func (s *PasskeyStore) ActiveEnrollmentLink(ctx context.Context, tokenHash []byte) (auth.EnrollmentLink, error) {
	if err := auth.ValidateEnrollmentLinkHash(tokenHash); err != nil {
		return auth.EnrollmentLink{}, err
	}
	link, err := scanEnrollmentLink(s.pool.QueryRow(ctx, `SELECT `+enrollmentLinkColumns+`
FROM enrollment_links
WHERE token_hash = $1 AND used_at IS NULL AND superseded_at IS NULL AND expires_at > now()`, tokenHash))
	if errors.Is(err, pgx.ErrNoRows) {
		return auth.EnrollmentLink{}, auth.ErrEnrollmentLinkInvalid
	}
	if err != nil {
		return auth.EnrollmentLink{}, fmt.Errorf("reading link: %w", err)
	}
	return link, nil
}

// RedeemEnrollmentLink consumes the link and registers cred for the link's
// account in one transaction.
//
// Lock order (KTD20): the link row is read unlocked only to learn its owner;
// the owner's local_users row is then locked, and the link is consumed with
// a conditional UPDATE that re-checks it is still active and still that
// owner's. Of two concurrent redemptions, the second finds it used.
func (s *PasskeyStore) RedeemEnrollmentLink(ctx context.Context, tokenHash []byte, cred auth.PasskeyCredential) (auth.PasskeyCredential, auth.EnrollmentLink, int64, error) {
	fail := func(err error) (auth.PasskeyCredential, auth.EnrollmentLink, int64, error) {
		return auth.PasskeyCredential{}, auth.EnrollmentLink{}, 0, err
	}
	if err := auth.ValidateEnrollmentLinkHash(tokenHash); err != nil {
		return fail(err)
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fail(fmt.Errorf("beginning link redemption: %w", err))
	}
	defer tx.Rollback(ctx)

	var owner string
	err = tx.QueryRow(ctx, `SELECT user_id FROM enrollment_links WHERE token_hash = $1`, tokenHash).Scan(&owner)
	if errors.Is(err, pgx.ErrNoRows) {
		return fail(auth.ErrEnrollmentLinkInvalid)
	}
	if err != nil {
		return fail(fmt.Errorf("reading link: %w", err))
	}
	// The owner always comes from the link row, never the request.
	cred.UserID = owner
	if err := validateNewPasskey(cred); err != nil {
		return fail(err)
	}
	if _, err := lockPasskeyOwner(ctx, tx, owner); err != nil {
		return fail(err)
	}
	link, err := scanEnrollmentLink(tx.QueryRow(ctx, `
UPDATE enrollment_links SET used_at = now()
 WHERE token_hash = $1 AND user_id = $2
   AND used_at IS NULL AND superseded_at IS NULL AND expires_at > now()
RETURNING `+enrollmentLinkColumns, tokenHash, owner))
	if errors.Is(err, pgx.ErrNoRows) {
		return fail(auth.ErrEnrollmentLinkInvalid)
	}
	if err != nil {
		return fail(fmt.Errorf("consuming link: %w", err))
	}
	stored, _, err := insertPasskeyTx(ctx, tx, cred)
	if err != nil {
		return fail(err)
	}
	// Redemption on an existing account ends its other sessions, and a new
	// account has none to end, so the epoch is bumped either way (KTD6).
	epoch, err := bumpSessionEpochTx(ctx, tx, owner, "")
	if err != nil {
		return fail(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fail(fmt.Errorf("committing link redemption: %w", err))
	}
	return stored, link, epoch, nil
}
