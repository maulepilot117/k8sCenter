package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kubecenter/kubecenter/internal/auth"
)

// passkeys.go — PostgreSQL passkeys and WebAuthn ceremonies (passkey plan U8;
// tables from migrations 000034 and 000035). Implements auth.PasskeyStore;
// see that interface for the contract.
//
// Every method that changes an account's credentials locks its local_users
// row FOR UPDATE first (KTD20), so the "first passkey" and "last passkey"
// decisions cannot race. Expiry uses the database clock (KTD22).

// PasskeyStore is the PostgreSQL auth.PasskeyStore.
type PasskeyStore struct {
	pool *pgxpool.Pool
}

var _ auth.PasskeyStore = (*PasskeyStore)(nil)

// SessionEpoch returns the account's session epoch, for a passkey sign-in
// to read before it verifies the passkey (passkey plan KTD6). A missing
// account is auth.ErrUserNotFound.
func (s *PasskeyStore) SessionEpoch(ctx context.Context, userID string) (int64, error) {
	return (&UserStore{pool: s.pool}).SessionEpoch(ctx, userID)
}

// NewPasskeyStore returns a passkey store over pool.
func NewPasskeyStore(pool *pgxpool.Pool) *PasskeyStore {
	return &PasskeyStore{pool: pool}
}

// pgInvalidTextRepresentation is PostgreSQL's SQLSTATE for a malformed value,
// such as an id that is not a UUID. Ids come from URLs, so a malformed one is
// reported as not found rather than as a server error.
const pgInvalidTextRepresentation = "22P02"

func isPgError(err error, code string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == code
}

const passkeyColumns = `id, user_id, credential_id, public_key, rp_id, attestation_format, aaguid,
	sign_count, backup_eligible, backup_state, user_verified, transports, name, created_at, last_used_at`

func scanPasskey(row pgx.Row) (auth.PasskeyCredential, error) {
	var c auth.PasskeyCredential
	var signCount int64
	err := row.Scan(&c.ID, &c.UserID, &c.CredentialID, &c.PublicKey, &c.RPID, &c.AttestationFormat, &c.AAGUID,
		&signCount, &c.BackupEligible, &c.BackupState, &c.UserVerified, &c.Transports, &c.Name, &c.CreatedAt, &c.LastUsedAt)
	c.SignCount = uint32(signCount) // the column CHECK bounds it to uint32
	return c, err
}

// EnsureUserHandle stores candidate as the account's user handle unless it
// already has one, and returns the stored handle either way.
func (s *PasskeyStore) EnsureUserHandle(ctx context.Context, userID string, candidate []byte) ([]byte, error) {
	if err := auth.ValidateUserHandle(candidate); err != nil {
		return nil, err
	}
	var handle []byte
	err := s.pool.QueryRow(ctx, `
UPDATE local_users SET webauthn_user_handle = COALESCE(webauthn_user_handle, $2)
 WHERE id = $1
RETURNING webauthn_user_handle`, userID, candidate).Scan(&handle)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, auth.ErrUserNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("storing user handle: %w", err)
	}
	return handle, nil
}

// UserIDByHandle maps a user handle back to its account.
func (s *PasskeyStore) UserIDByHandle(ctx context.Context, handle []byte) (string, error) {
	var id string
	err := s.pool.QueryRow(ctx, `SELECT id FROM local_users WHERE webauthn_user_handle = $1`, handle).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", auth.ErrUserNotFound
	}
	if err != nil {
		return "", fmt.Errorf("looking up user handle: %w", err)
	}
	return id, nil
}

// ListPasskeys returns the account's passkeys, oldest first.
func (s *PasskeyStore) ListPasskeys(ctx context.Context, userID string) ([]auth.PasskeyCredential, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+passkeyColumns+` FROM webauthn_credentials
WHERE user_id = $1 ORDER BY created_at, id`, userID)
	if err != nil {
		return nil, fmt.Errorf("listing passkeys: %w", err)
	}
	defer rows.Close()
	out := []auth.PasskeyCredential{}
	for rows.Next() {
		c, err := scanPasskey(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning passkey: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// PasskeyByCredentialID looks a passkey up by the authenticator's id.
func (s *PasskeyStore) PasskeyByCredentialID(ctx context.Context, credentialID []byte) (auth.PasskeyCredential, error) {
	c, err := scanPasskey(s.pool.QueryRow(ctx,
		`SELECT `+passkeyColumns+` FROM webauthn_credentials WHERE credential_id = $1`, credentialID))
	if errors.Is(err, pgx.ErrNoRows) {
		return auth.PasskeyCredential{}, auth.ErrPasskeyNotFound
	}
	if err != nil {
		return auth.PasskeyCredential{}, fmt.Errorf("looking up passkey: %w", err)
	}
	return c, nil
}

// AddPasskey registers cred. The account must already have a user handle
// (EnsureUserHandle at registration begin). On its first passkey the
// account's password is removed and its epoch bumped, in this transaction.
func (s *PasskeyStore) AddPasskey(ctx context.Context, cred auth.PasskeyCredential) (auth.PasskeyCredential, int64, error) {
	return s.addPasskey(ctx, cred, nil)
}

// ownChange is the signed-in session changing its own account's passkeys.
type ownChange struct {
	sessionID string
	epoch     int64
}

// checkCaller refuses an own change from a session that has already ended:
// once the owner row is locked, an epoch other than the session's means a
// change committed after it signed in (a removal on another replica, a link
// redemption, a recovery run) has ended it. Its token can still pass the
// epoch cache for a while, and a change it made then would re-mint it at
// the current epoch.
func (c *ownChange) checkCaller(lockedEpoch int64) error {
	if c != nil && c.epoch != lockedEpoch {
		return auth.ErrSessionRevoked
	}
	return nil
}

// keepSessionID is the session whose step-up grant survives the change's
// epoch bump: the caller's own, when it continues at the new epoch.
func (c *ownChange) keepSessionID() string {
	if c == nil {
		return ""
	}
	return c.sessionID
}

// AddOwnPasskey is AddPasskey for a signed-in user registering a passkey on
// their own account from session sessionID at sessionEpoch. It refuses with
// ErrSessionRevoked, storing nothing, when that session has ended, and a
// first passkey's bump leaves the session's step-up window open.
func (s *PasskeyStore) AddOwnPasskey(ctx context.Context, cred auth.PasskeyCredential, sessionID string, sessionEpoch int64) (auth.PasskeyCredential, int64, error) {
	return s.addPasskey(ctx, cred, &ownChange{sessionID: sessionID, epoch: sessionEpoch})
}

func (s *PasskeyStore) addPasskey(ctx context.Context, cred auth.PasskeyCredential, own *ownChange) (auth.PasskeyCredential, int64, error) {
	if err := validateNewPasskey(cred); err != nil {
		return auth.PasskeyCredential{}, 0, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return auth.PasskeyCredential{}, 0, fmt.Errorf("beginning passkey add: %w", err)
	}
	defer tx.Rollback(ctx)

	epoch, err := lockPasskeyOwner(ctx, tx, cred.UserID)
	if err != nil {
		return auth.PasskeyCredential{}, 0, err
	}
	if err := own.checkCaller(epoch); err != nil {
		return auth.PasskeyCredential{}, 0, err
	}
	stored, first, err := insertPasskeyTx(ctx, tx, cred)
	if err != nil {
		return auth.PasskeyCredential{}, 0, err
	}
	if first {
		// Every session minted before the account became passkey-only ends
		// (KTD6).
		if epoch, err = bumpSessionEpochTx(ctx, tx, cred.UserID, own.keepSessionID()); err != nil {
			return auth.PasskeyCredential{}, 0, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return auth.PasskeyCredential{}, 0, fmt.Errorf("committing passkey add: %w", err)
	}
	return stored, epoch, nil
}

// lockPasskeyOwner locks the account's local_users row (the first lock of
// every credential change, KTD20) and returns its session epoch. The account
// must already have a user handle: discoverable sign-in finds the account by
// it, so a passkey without one could never sign in.
func lockPasskeyOwner(ctx context.Context, tx pgx.Tx, userID string) (int64, error) {
	var hasHandle bool
	var epoch int64
	err := tx.QueryRow(ctx, `SELECT webauthn_user_handle IS NOT NULL, session_epoch
FROM local_users WHERE id = $1 FOR UPDATE`, userID).Scan(&hasHandle, &epoch)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, auth.ErrUserNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("locking user: %w", err)
	}
	if !hasHandle {
		return 0, fmt.Errorf("%w: the account has no user handle yet", auth.ErrUserHandleInvalid)
	}
	return epoch, nil
}

// insertPasskeyTx inserts cred for an owner lockPasskeyOwner has locked, and
// reports whether it is the account's first passkey. A first passkey makes
// the account passkey-only (KTD4): its password is removed here, in the same
// transaction. The caller decides on the epoch bump.
func insertPasskeyTx(ctx context.Context, tx pgx.Tx, cred auth.PasskeyCredential) (auth.PasskeyCredential, bool, error) {
	var existing int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM webauthn_credentials WHERE user_id = $1`, cred.UserID).Scan(&existing); err != nil {
		return auth.PasskeyCredential{}, false, fmt.Errorf("counting passkeys: %w", err)
	}
	transports := cred.Transports
	if transports == nil {
		transports = []string{}
	}
	stored, err := scanPasskey(tx.QueryRow(ctx, `
INSERT INTO webauthn_credentials (user_id, credential_id, public_key, rp_id, attestation_format, aaguid,
	sign_count, backup_eligible, backup_state, user_verified, transports, name)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
RETURNING `+passkeyColumns,
		cred.UserID, cred.CredentialID, cred.PublicKey, cred.RPID, cred.AttestationFormat, cred.AAGUID,
		int64(cred.SignCount), cred.BackupEligible, cred.BackupState, cred.UserVerified, transports, cred.Name))
	switch {
	case isPgError(err, pgUniqueViolation):
		return auth.PasskeyCredential{}, false, auth.ErrDuplicatePasskey
	case isPgError(err, pgCheckViolation):
		return auth.PasskeyCredential{}, false, fmt.Errorf("invalid passkey: %w", err)
	case err != nil:
		return auth.PasskeyCredential{}, false, fmt.Errorf("inserting passkey: %w", err)
	}
	if existing > 0 {
		return stored, false, nil
	}
	if _, err := tx.Exec(ctx, `UPDATE local_users SET password_phc = NULL WHERE id = $1`, cred.UserID); err != nil {
		return auth.PasskeyCredential{}, false, fmt.Errorf("removing password: %w", err)
	}
	return stored, true, nil
}

func validateNewPasskey(c auth.PasskeyCredential) error {
	if err := auth.ValidatePasskeyName(c.Name); err != nil {
		return err
	}
	switch {
	case c.UserID == "":
		return errors.New("invalid passkey: no user")
	case len(c.CredentialID) < 16 || len(c.CredentialID) > 1023:
		return errors.New("invalid passkey: credential id must be 16-1023 bytes")
	case len(c.PublicKey) == 0:
		return errors.New("invalid passkey: no public key")
	case len(c.AAGUID) != 16:
		return errors.New("invalid passkey: AAGUID must be 16 bytes")
	case c.RPID == "" || len(c.RPID) > 253:
		return errors.New("invalid passkey: RP ID must be 1-253 characters")
	case len(c.AttestationFormat) > 64:
		return errors.New("invalid passkey: attestation format over 64 characters")
	case len(c.Transports) > 16:
		return errors.New("invalid passkey: more than 16 transports")
	}
	return nil
}

// RenamePasskey renames the account's passkey.
func (s *PasskeyStore) RenamePasskey(ctx context.Context, userID, id, name string) error {
	if err := auth.ValidatePasskeyName(name); err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, `UPDATE webauthn_credentials SET name = $3 WHERE id = $2 AND user_id = $1`, userID, id, name)
	switch {
	case isPgError(err, pgInvalidTextRepresentation):
		return auth.ErrPasskeyNotFound
	case isPgError(err, pgCheckViolation):
		return fmt.Errorf("%w: %w", auth.ErrPasskeyNameInvalid, err)
	case err != nil:
		return fmt.Errorf("renaming passkey: %w", err)
	case tag.RowsAffected() == 0:
		return auth.ErrPasskeyNotFound
	}
	return nil
}

// RecordPasskeyUse writes back a successful assertion (KTD16).
func (s *PasskeyStore) RecordPasskeyUse(ctx context.Context, credentialID []byte, use auth.PasskeyUse) error {
	tag, err := s.pool.Exec(ctx, `
UPDATE webauthn_credentials
   SET sign_count = $2, backup_state = $3, user_verified = $4, last_used_at = now()
 WHERE credential_id = $1`, credentialID, int64(use.SignCount), use.BackupState, use.UserVerified)
	if err != nil {
		return fmt.Errorf("recording passkey use: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return auth.ErrPasskeyNotFound
	}
	return nil
}

// DeletePasskey removes the account's passkey unless it is the last one, and
// bumps the epoch so sessions signed in with the removed passkey end.
func (s *PasskeyStore) DeletePasskey(ctx context.Context, userID, id string) (int64, error) {
	return s.deletePasskey(ctx, userID, id, nil)
}

// DeleteOwnPasskey is DeletePasskey for a signed-in user removing one of
// their own passkeys from session sessionID at sessionEpoch. It refuses with
// ErrSessionRevoked when that session has ended, and the bump leaves the
// session's step-up window open.
func (s *PasskeyStore) DeleteOwnPasskey(ctx context.Context, userID, id, sessionID string, sessionEpoch int64) (int64, error) {
	return s.deletePasskey(ctx, userID, id, &ownChange{sessionID: sessionID, epoch: sessionEpoch})
}

func (s *PasskeyStore) deletePasskey(ctx context.Context, userID, id string, own *ownChange) (int64, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("beginning passkey delete: %w", err)
	}
	defer tx.Rollback(ctx)

	// Lock the owner first: two concurrent deletes of an account's last two
	// passkeys serialize here, and the second sees one left.
	var locked int64
	err = tx.QueryRow(ctx, `SELECT session_epoch FROM local_users WHERE id = $1 FOR UPDATE`, userID).Scan(&locked)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, auth.ErrPasskeyNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("locking user: %w", err)
	}
	if err := own.checkCaller(locked); err != nil {
		return 0, err
	}
	var owned bool
	var count int
	err = tx.QueryRow(ctx, `
SELECT COALESCE(bool_or(id = $2::uuid), false), count(*)
  FROM webauthn_credentials WHERE user_id = $1`, userID, id).Scan(&owned, &count)
	switch {
	case isPgError(err, pgInvalidTextRepresentation):
		return 0, auth.ErrPasskeyNotFound
	case err != nil:
		return 0, fmt.Errorf("checking passkeys: %w", err)
	case !owned:
		return 0, auth.ErrPasskeyNotFound
	case count <= 1:
		return 0, auth.ErrLastPasskey
	}
	if _, err := tx.Exec(ctx, `DELETE FROM webauthn_credentials WHERE id = $2 AND user_id = $1`, userID, id); err != nil {
		return 0, fmt.Errorf("deleting passkey: %w", err)
	}
	epoch, err := bumpSessionEpochTx(ctx, tx, userID, own.keepSessionID())
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("committing passkey delete: %w", err)
	}
	return epoch, nil
}

// lastAdminLock is the transaction advisory lock every decision about
// whether an admin is left able to sign in takes (KTD20).
const lastAdminLock = "local_users_last_admin"

// RevokePasskeys implements auth.EnrollmentLinkStore.
func (s *PasskeyStore) RevokePasskeys(ctx context.Context, rev auth.PasskeyRevocation) (auth.PasskeyRevocationResult, error) {
	var res auth.PasskeyRevocationResult
	if rev.Link != nil {
		if err := validateEnrollmentLinkRequest(rev.Link.TokenHash, rev.Link.Purpose, rev.Link.IssuedBy); err != nil {
			return res, err
		}
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return res, fmt.Errorf("beginning passkey revoke: %w", err)
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, lastAdminLock); err != nil {
		return res, fmt.Errorf("taking the last-admin lock: %w", err)
	}
	var hasPassword, isAdmin bool
	err = tx.QueryRow(ctx, `
SELECT password_phc IS NOT NULL, 'admin' = ANY(roles)
  FROM local_users WHERE id = $1 FOR UPDATE`, rev.UserID).Scan(&hasPassword, &isAdmin)
	if errors.Is(err, pgx.ErrNoRows) {
		return res, auth.ErrUserNotFound
	}
	if err != nil {
		return res, fmt.Errorf("locking user: %w", err)
	}

	var rows pgx.Rows
	if rev.PasskeyID == "" {
		rows, err = tx.Query(ctx, `SELECT `+passkeyColumns+` FROM webauthn_credentials
WHERE user_id = $1 ORDER BY created_at, id`, rev.UserID)
	} else {
		rows, err = tx.Query(ctx, `SELECT `+passkeyColumns+` FROM webauthn_credentials
WHERE user_id = $1 AND id = $2::uuid`, rev.UserID, rev.PasskeyID)
	}
	if err != nil {
		return res, fmt.Errorf("finding passkeys to revoke: %w", err)
	}
	res.Revoked, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (auth.PasskeyCredential, error) {
		return scanPasskey(row)
	})
	switch {
	case isPgError(err, pgInvalidTextRepresentation):
		return res, auth.ErrPasskeyNotFound
	case err != nil:
		return res, fmt.Errorf("finding passkeys to revoke: %w", err)
	case rev.PasskeyID != "" && len(res.Revoked) == 0:
		return res, auth.ErrPasskeyNotFound
	}

	var held int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM webauthn_credentials WHERE user_id = $1`, rev.UserID).Scan(&held); err != nil {
		return res, fmt.Errorf("counting passkeys: %w", err)
	}
	if held == len(res.Revoked) && !hasPassword && isAdmin && rev.Link == nil {
		// Another admin counts only while they can sign in: one whose own
		// passkeys were just revoked still holds the role. The advisory lock
		// makes two such revocations take turns, so the second sees the
		// first's result.
		var otherAdmins int
		if err := tx.QueryRow(ctx, `
SELECT count(*) FROM local_users u
 WHERE u.id <> $1 AND 'admin' = ANY(u.roles)
   AND (u.password_phc IS NOT NULL
        OR EXISTS (SELECT 1 FROM webauthn_credentials c WHERE c.user_id = u.id))`, rev.UserID).Scan(&otherAdmins); err != nil {
			return res, fmt.Errorf("counting admins able to sign in: %w", err)
		}
		if otherAdmins == 0 {
			return res, auth.ErrLastAdminPasskeys
		}
	}

	if len(res.Revoked) > 0 {
		ids := make([]string, len(res.Revoked))
		for i, c := range res.Revoked {
			ids[i] = c.ID
		}
		if _, err := tx.Exec(ctx, `DELETE FROM webauthn_credentials WHERE user_id = $1 AND id = ANY($2::uuid[])`,
			rev.UserID, ids); err != nil {
			return res, fmt.Errorf("revoking passkeys: %w", err)
		}
	}
	if res.Epoch, err = bumpSessionEpochTx(ctx, tx, rev.UserID, ""); err != nil {
		return res, err
	}
	if rev.Link != nil {
		link, err := insertEnrollmentLinkTx(ctx, tx, rev.UserID, rev.Link.TokenHash, rev.Link.Purpose, rev.Link.IssuedBy)
		if err != nil {
			return res, err
		}
		res.Link = &link
	}
	if err := tx.Commit(ctx); err != nil {
		return res, fmt.Errorf("committing passkey revoke: %w", err)
	}
	return res, nil
}

// CreateCeremony stores c and returns its id; it expires CeremonyTTL from now.
func (s *PasskeyStore) CreateCeremony(ctx context.Context, c auth.PasskeyCeremony) (string, error) {
	if err := auth.ValidateCeremony(c); err != nil {
		return "", err
	}
	var id string
	err := s.pool.QueryRow(ctx, `
INSERT INTO webauthn_ceremonies (kind, user_id, session_id, link_token_hash, session_data, expires_at)
VALUES ($1, NULLIF($2, ''), NULLIF($3, ''), $4, $5, now() + make_interval(secs => $6))
RETURNING id`, string(c.Kind), c.UserID, c.SessionID, c.LinkTokenHash, c.SessionData, auth.CeremonyTTL.Seconds()).Scan(&id)
	switch {
	case isPgError(err, pgForeignKeyViolation):
		return "", auth.ErrUserNotFound
	case err != nil:
		return "", fmt.Errorf("creating ceremony: %w", err)
	}
	return id, nil
}

// ConsumeCeremony deletes and returns the unexpired ceremony of this kind.
// A second consume, an expired ceremony, another kind and a malformed id are
// all ErrCeremonyNotFound.
func (s *PasskeyStore) ConsumeCeremony(ctx context.Context, id string, kind auth.CeremonyKind) (auth.PasskeyCeremony, error) {
	var c auth.PasskeyCeremony
	var k string
	err := s.pool.QueryRow(ctx, `
DELETE FROM webauthn_ceremonies
 WHERE id = $1 AND kind = $2 AND expires_at > now()
RETURNING id, kind, COALESCE(user_id, ''), COALESCE(session_id, ''), link_token_hash, session_data, expires_at`,
		id, string(kind)).Scan(&c.ID, &k, &c.UserID, &c.SessionID, &c.LinkTokenHash, &c.SessionData, &c.ExpiresAt)
	switch {
	case errors.Is(err, pgx.ErrNoRows), isPgError(err, pgInvalidTextRepresentation):
		return auth.PasskeyCeremony{}, auth.ErrCeremonyNotFound
	case err != nil:
		return auth.PasskeyCeremony{}, fmt.Errorf("consuming ceremony: %w", err)
	}
	c.Kind = auth.CeremonyKind(k)
	return c, nil
}

// PasskeyUsage counts each account's passkeys and when one was last used,
// keyed by user id, in one read for the admin user list (U16). Accounts
// without passkeys are absent.
func (s *PasskeyStore) PasskeyUsage(ctx context.Context) (map[string]auth.PasskeyUsage, error) {
	rows, err := s.pool.Query(ctx, `SELECT user_id, count(*), max(last_used_at) FROM webauthn_credentials GROUP BY user_id`)
	if err != nil {
		return nil, fmt.Errorf("counting passkeys by account: %w", err)
	}
	defer rows.Close()
	out := map[string]auth.PasskeyUsage{}
	for rows.Next() {
		var (
			id string
			u  auth.PasskeyUsage
		)
		if err := rows.Scan(&id, &u.Count, &u.LastUsedAt); err != nil {
			return nil, fmt.Errorf("scanning passkey usage: %w", err)
		}
		out[id] = u
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("counting passkeys by account: %w", err)
	}
	return out, nil
}

// PasskeyInventory counts registered passkeys by RP ID, and local accounts
// with no password, for the passkey health check (auth.CheckPasskeyHealth,
// R3). Two plain reads: a change between them only shifts a count the
// operator reads as a warning.
func (s *PasskeyStore) PasskeyInventory(ctx context.Context) (auth.PasskeyInventory, error) {
	inv := auth.PasskeyInventory{CredentialsByRPID: map[string]int{}}
	rows, err := s.pool.Query(ctx, `SELECT rp_id, count(*) FROM webauthn_credentials GROUP BY rp_id`)
	if err != nil {
		return inv, fmt.Errorf("counting passkeys by RP ID: %w", err)
	}
	for rows.Next() {
		var (
			rpID string
			n    int
		)
		if err := rows.Scan(&rpID, &n); err != nil {
			rows.Close()
			return inv, fmt.Errorf("scanning passkey counts: %w", err)
		}
		inv.CredentialsByRPID[rpID] = n
	}
	if err := rows.Err(); err != nil {
		return inv, fmt.Errorf("counting passkeys by RP ID: %w", err)
	}
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM local_users WHERE password_phc IS NULL`).Scan(&inv.PasskeyOnlyAccounts); err != nil {
		return inv, fmt.Errorf("counting passwordless accounts: %w", err)
	}
	return inv, nil
}
