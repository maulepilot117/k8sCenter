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

// UserStore handles CRUD for the local_users table.
// Implements auth.UserStore.
type UserStore struct {
	pool *pgxpool.Pool
}

// NewUserStore creates a user store backed by PostgreSQL.
func NewUserStore(pool *pgxpool.Pool) *UserStore {
	return &UserStore{pool: pool}
}

// Create inserts a new local user. Returns auth.ErrDuplicateUser on unique violation.
func (s *UserStore) Create(ctx context.Context, u auth.UserRecord) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO local_users (id, username, password_phc, k8s_username, k8s_groups, roles)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		u.ID, u.Username, u.PasswordPHC, u.K8sUsername, u.K8sGroups, u.Roles)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" { // unique_violation
			return auth.ErrDuplicateUser
		}
		return fmt.Errorf("creating user: %w", err)
	}
	return nil
}

// CreateFirstUser atomically inserts a user only if no users exist.
// Uses a PostgreSQL advisory lock to prevent concurrent setup requests from
// both succeeding (INSERT ... WHERE NOT EXISTS is not atomic under READ COMMITTED).
// Returns true if the user was created, false if users already exist.
func (s *UserStore) CreateFirstUser(ctx context.Context, u auth.UserRecord) (bool, error) {
	// The first SELECT may wait for another replica's setup transaction.
	// Give the count after that wait a new snapshot even if the connection
	// defaults to repeatable read.
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return false, fmt.Errorf("beginning transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	// Advisory lock ensures only one CreateFirstUser can run at a time.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('create_first_user'))`); err != nil {
		return false, fmt.Errorf("acquiring advisory lock: %w", err)
	}

	var count int
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM local_users`).Scan(&count); err != nil {
		return false, fmt.Errorf("counting users: %w", err)
	}
	if count > 0 {
		return false, nil
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO local_users (id, username, password_phc, k8s_username, k8s_groups, roles)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		u.ID, u.Username, u.PasswordPHC, u.K8sUsername, u.K8sGroups, u.Roles)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return false, auth.ErrDuplicateUser
		}
		return false, fmt.Errorf("inserting first user: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("committing first user: %w", err)
	}
	return true, nil
}

// GetByUsername looks up a user by username. It reads the session epoch in
// the same row read as the password hash (auth.UserRecord.SessionEpoch).
func (s *UserStore) GetByUsername(ctx context.Context, username string) (*auth.UserRecord, error) {
	var u auth.UserRecord
	err := s.pool.QueryRow(ctx, `
		SELECT id, username, password_phc, k8s_username, k8s_groups, roles, session_epoch
		FROM local_users WHERE username = $1`, username).Scan(
		&u.ID, &u.Username, &u.PasswordPHC, &u.K8sUsername, &u.K8sGroups, &u.Roles, &u.SessionEpoch)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, auth.ErrUserNotFound
		}
		return nil, fmt.Errorf("getting user by username: %w", err)
	}
	return &u, nil
}

// GetByID looks up a user by ID.
func (s *UserStore) GetByID(ctx context.Context, id string) (*auth.UserRecord, error) {
	var u auth.UserRecord
	err := s.pool.QueryRow(ctx, `
		SELECT id, username, password_phc, k8s_username, k8s_groups, roles
		FROM local_users WHERE id = $1`, id).Scan(
		&u.ID, &u.Username, &u.PasswordPHC, &u.K8sUsername, &u.K8sGroups, &u.Roles)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, auth.ErrUserNotFound
		}
		return nil, fmt.Errorf("getting user by ID: %w", err)
	}
	return &u, nil
}

// List returns all local users (without password data).
func (s *UserStore) List(ctx context.Context) ([]auth.UserRecord, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, username, password_phc, k8s_username, k8s_groups, roles
		FROM local_users ORDER BY username ASC`)
	if err != nil {
		return nil, fmt.Errorf("listing users: %w", err)
	}
	defer rows.Close()

	var users []auth.UserRecord
	for rows.Next() {
		var u auth.UserRecord
		if err := rows.Scan(&u.ID, &u.Username, &u.PasswordPHC, &u.K8sUsername, &u.K8sGroups, &u.Roles); err != nil {
			return nil, fmt.Errorf("scanning user: %w", err)
		}
		users = append(users, u)
	}
	return users, rows.Err()
}

// Delete removes a local user by ID, with its step-up grants in the same
// transaction. Its passkeys, enrollment links and ceremonies go by their
// foreign-key cascades (000035). Grants are keyed by subject, not a foreign
// key, because any provider's user can hold one.
func (s *UserStore) Delete(ctx context.Context, id string) error {
	// Revocation needs a fresh snapshot after waiting for the AI writer lock.
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return fmt.Errorf("beginning user delete: %w", err)
	}
	defer tx.Rollback(ctx)

	if err := deleteUserTx(ctx, tx, id); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("committing user delete: %w", err)
	}
	return nil
}

// DeleteLeavingAnAdmin implements auth.UserStore. It takes the last-admin
// advisory lock RevokePasskeys takes, then locks the account's row, so a
// delete and a passkey revoke decide in turn and each sees the other's
// result.
func (s *UserStore) DeleteLeavingAnAdmin(ctx context.Context, id string) error {
	// As in Delete, include any credential committed while we waited.
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return fmt.Errorf("beginning user delete: %w", err)
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, lastAdminLock); err != nil {
		return fmt.Errorf("taking the last-admin lock: %w", err)
	}
	var isAdmin, canSignIn bool
	err = tx.QueryRow(ctx, `
SELECT 'admin' = ANY(u.roles),
       u.password_phc IS NOT NULL OR EXISTS (SELECT 1 FROM webauthn_credentials c WHERE c.user_id = u.id)
  FROM local_users u WHERE u.id = $1 FOR UPDATE`, id).Scan(&isAdmin, &canSignIn)
	if errors.Is(err, pgx.ErrNoRows) {
		return auth.ErrUserNotFound
	}
	if err != nil {
		return fmt.Errorf("locking user: %w", err)
	}
	if isAdmin {
		var admins, able int
		if err := tx.QueryRow(ctx, `
SELECT count(*),
       count(*) FILTER (WHERE u.password_phc IS NOT NULL
                        OR EXISTS (SELECT 1 FROM webauthn_credentials c WHERE c.user_id = u.id))
  FROM local_users u WHERE u.id <> $1 AND 'admin' = ANY(u.roles)`, id).Scan(&admins, &able); err != nil {
			return fmt.Errorf("counting admins: %w", err)
		}
		// The same rule as auth.LeavesNoAdmin.
		if admins == 0 || (canSignIn && able == 0) {
			return auth.ErrLastAdmin
		}
	}

	if err := deleteUserTx(ctx, tx, id); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("committing user delete: %w", err)
	}
	return nil
}

// deleteUserTx deletes the account and its step-up grants and revokes
// personal AI credentials in the same transaction.
func deleteUserTx(ctx context.Context, tx pgx.Tx, id string) error {
	result, err := tx.Exec(ctx, `DELETE FROM local_users WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("deleting user: %w", err)
	}
	if result.RowsAffected() == 0 {
		return auth.ErrUserNotFound
	}
	if _, err := tx.Exec(ctx, `DELETE FROM step_up_grants WHERE subject = $1`, id); err != nil {
		return fmt.Errorf("deleting user's step-up grants: %w", err)
	}
	if err := revokePersonalConnections(ctx, tx, id); err != nil {
		return fmt.Errorf("revoking personal AI connections: %w", err)
	}
	return nil
}

// SessionEpoch returns the user's current session epoch (passkey plan KTD6).
// Tokens minted at a lower epoch are no longer valid.
func (s *UserStore) SessionEpoch(ctx context.Context, id string) (int64, error) {
	var epoch int64
	err := s.pool.QueryRow(ctx, `SELECT session_epoch FROM local_users WHERE id = $1`, id).Scan(&epoch)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, auth.ErrUserNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("reading session epoch: %w", err)
	}
	return epoch, nil
}

// BumpSessionEpoch increments the user's session epoch on its own and
// returns the new value, ending every session minted before it and every
// step-up window those sessions hold. Changes that must bump it atomically
// with another write call bumpSessionEpochTx inside their own transaction
// instead.
func (s *UserStore) BumpSessionEpoch(ctx context.Context, id string) (int64, error) {
	return bumpSessionEpochTx(ctx, s.pool, id, "")
}

// rowQuerier is the part of pgxpool.Pool and pgx.Tx the epoch bump needs.
type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// bumpSessionEpochTx increments the session epoch through q, which is a
// transaction when the bump belongs to a larger change (first enrollment,
// passkey removal, link redemption). It returns the new value.
//
// The same statement ends the step-up grants of every session the bump ends
// (KTD5). Another replica, or the server after a recovery run, can accept an
// ended session's token until its epoch cache expires; without this its
// open window would let it make guarded changes in that time. keepSessionID
// is the session making a change to its own account, which continues at the
// new epoch with its window (KTD6); empty ends every grant the account has.
func bumpSessionEpochTx(ctx context.Context, q rowQuerier, id, keepSessionID string) (int64, error) {
	var epoch int64
	err := q.QueryRow(ctx, `
WITH ended_grants AS (
    DELETE FROM step_up_grants WHERE subject = $1 AND session_id <> $2
)
UPDATE local_users SET session_epoch = session_epoch + 1 WHERE id = $1 RETURNING session_epoch`,
		id, keepSessionID).Scan(&epoch)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, auth.ErrUserNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("bumping session epoch: %w", err)
	}
	return epoch, nil
}

// UpdatePassword sets a user's password hash, refusing with
// auth.ErrHasPasskeys when the account has passkeys. It locks the account's
// row first, as passkey enrollment does (KTD20), so a reset racing a first
// enrollment ends with a password or with passkeys, never both.
func (s *UserStore) UpdatePassword(ctx context.Context, id, passwordPHC string) error {
	_, err := s.setPassword(ctx, id, passwordPHC, false)
	return err
}

// ResetPasswordRemovingPasskeys sets a user's password hash and deletes the
// account's passkeys in the same transaction. Like UpdatePassword it bumps
// the session epoch. It returns how many passkeys it removed.
func (s *UserStore) ResetPasswordRemovingPasskeys(ctx context.Context, id, passwordPHC string) (int, error) {
	return s.setPassword(ctx, id, passwordPHC, true)
}

func (s *UserStore) setPassword(ctx context.Context, id, passwordPHC string, removePasskeys bool) (int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("beginning password update: %w", err)
	}
	defer tx.Rollback(ctx)

	var locked string
	err = tx.QueryRow(ctx, `SELECT id FROM local_users WHERE id = $1 FOR UPDATE`, id).Scan(&locked)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, auth.ErrUserNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("locking user: %w", err)
	}

	removed := 0
	if removePasskeys {
		tag, err := tx.Exec(ctx, `DELETE FROM webauthn_credentials WHERE user_id = $1`, id)
		if err != nil {
			return 0, fmt.Errorf("removing passkeys: %w", err)
		}
		removed = int(tag.RowsAffected())
	} else {
		var hasPasskeys bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM webauthn_credentials WHERE user_id = $1)`, id).Scan(&hasPasskeys); err != nil {
			return 0, fmt.Errorf("checking passkeys: %w", err)
		}
		if hasPasskeys {
			return 0, auth.ErrHasPasskeys
		}
	}

	if _, err := tx.Exec(ctx, `UPDATE local_users SET password_phc = $2 WHERE id = $1`, id, passwordPHC); err != nil {
		return 0, fmt.Errorf("updating password: %w", err)
	}
	// A new password ends every existing session, including one signed in
	// with the old (possibly leaked) password or with removed passkeys.
	if _, err := bumpSessionEpochTx(ctx, tx, id, ""); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("committing password update: %w", err)
	}
	return removed, nil
}

// Count returns the number of local users.
func (s *UserStore) Count(ctx context.Context) (int, error) {
	var count int
	err := s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM local_users`).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("counting users: %w", err)
	}
	return count, nil
}
