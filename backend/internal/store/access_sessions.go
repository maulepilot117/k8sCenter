package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/access"
	"github.com/kubecenter/kubecenter/internal/auth"
)

// Link only after successful provider verification. A link cannot authorize
// any request until the first refresh digest is installed.
func (s *AccessStore) LinkAccessSession(ctx context.Context, sid, principal, user, provider string) error {
	if sid == "" || user == "" {
		return auth.ErrSessionNotFound
	}
	tag, err := s.pool.Exec(ctx, `INSERT INTO access_sessions(family,principal_id,user_id,provider)
 SELECT $1,id,$3,provider FROM access_principals WHERE id=$2 AND provider=$4 AND NOT suspended
 AND (provider<>'local' OR subject=$3) FOR SHARE`, sid, principal, user, provider)
	if err == nil && tag.RowsAffected() != 1 {
		return auth.ErrSessionNotFound
	}
	return err
}

func accessFingerprint(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// Publish the new refresh token only when the previous one is consumed in
// this transaction. A failed mint or failed commit leaves the old one usable.
func (s *AccessStore) SaveAccessSession(ctx context.Context, next auth.RefreshSession, previous *auth.RefreshSession) error {
	if next.Token == "" || next.SessionID == "" {
		return auth.ErrSessionNotFound
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var initial bool
		err := tx.QueryRow(ctx, `SELECT verified_at IS NULL FROM access_sessions WHERE family=$1 AND user_id=$2 AND provider=$3
 AND revoked_at IS NULL AND expires_at>clock_timestamp() FOR UPDATE`, next.SessionID, next.UserID, next.Provider).Scan(&initial)
		if errors.Is(err, pgx.ErrNoRows) {
			return auth.ErrSessionNotFound
		}
		if err != nil {
			return err
		}
		if previous != nil {
			tag, err := tx.Exec(ctx, `UPDATE access_refresh SET spent=true WHERE family=$1 AND fingerprint=$2 AND NOT spent`, next.SessionID, accessFingerprint(previous.Token))
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return auth.ErrSessionNotFound
			}
		} else if !initial {
			// Passkey reissuance is allowed only after the local epoch advanced.
			tag, err := tx.Exec(ctx, `UPDATE access_refresh r SET spent=true FROM access_sessions s,local_users u
 WHERE r.family=$1 AND r.family=s.family AND NOT r.spent AND s.provider='local'
 AND s.user_id=u.id AND s.epoch<$2 AND u.session_epoch=$2`, next.SessionID, next.SessionEpoch)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return auth.ErrSessionNotFound
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO access_refresh(family,fingerprint) VALUES ($1,$2)`, next.SessionID, accessFingerprint(next.Token)); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE access_sessions SET epoch=$2,cached_user=$3,verified_at=$4,
 expires_at=CASE WHEN verified_at IS NOT NULL AND provider='oidc' THEN LEAST(expires_at,$5::timestamptz) ELSE $5 END WHERE family=$1`, next.SessionID, next.SessionEpoch, next.CachedUser, next.LastRevalidated, next.ExpiresAt)
		return err
	})
}

func (s *AccessStore) ReadAccessSession(ctx context.Context, token string, logout bool) (*auth.RefreshSession, error) {
	var row auth.RefreshSession
	q := `SELECT s.family,s.user_id,s.provider,s.epoch,s.cached_user,s.verified_at,s.expires_at
 FROM access_sessions s JOIN access_refresh r USING(family) JOIN access_principals p ON p.id=s.principal_id
 WHERE r.fingerprint=$1 AND NOT r.spent AND s.revoked_at IS NULL AND NOT p.suspended AND s.expires_at>clock_timestamp()
 AND (p.provider<>'local' OR EXISTS(SELECT FROM local_users u WHERE u.id=s.user_id AND u.session_epoch=s.epoch))`
	if logout {
		q = `UPDATE access_sessions s SET revoked_at=clock_timestamp() FROM access_refresh r
 WHERE r.fingerprint=$1 AND s.family=r.family AND s.revoked_at IS NULL
 RETURNING s.family,s.user_id,s.provider,s.epoch,s.cached_user,s.verified_at,s.expires_at`
	}
	err := s.pool.QueryRow(ctx, q, accessFingerprint(token)).Scan(&row.SessionID, &row.UserID, &row.Provider, &row.SessionEpoch, &row.CachedUser, &row.LastRevalidated, &row.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, auth.ErrSessionNotFound
	}
	if err != nil {
		return nil, err
	}
	row.Token = token
	return &row, nil
}

// AccessPrincipal verifies current local roles and epoch directly, including
// for administration. Cached claims cannot survive demotion or suspension.
func (s *AccessStore) AccessPrincipal(ctx context.Context, user *auth.User) (string, bool, time.Time, error) {
	var id string
	var admin bool
	var at time.Time
	err := s.pool.QueryRow(ctx, `SELECT p.id::text,COALESCE('admin'=ANY(u.roles),false),clock_timestamp()
 FROM access_sessions s JOIN access_principals p ON p.id=s.principal_id
 LEFT JOIN local_users u ON s.provider='local' AND s.user_id=u.id
 WHERE s.family=$1 AND s.provider=$2 AND s.user_id=$3 AND s.epoch=$4
 AND (s.provider<>'local' OR u.session_epoch=s.epoch)
 AND s.verified_at IS NOT NULL AND s.expires_at>clock_timestamp() AND s.revoked_at IS NULL AND NOT p.suspended`,
		user.SessionID, user.Provider, user.ID, user.SessionEpoch).Scan(&id, &admin, &at)
	if errors.Is(err, pgx.ErrNoRows) {
		err = auth.ErrSessionNotFound
	}
	return id, admin, at, err
}

// Provider subjects never change on a principal. A reused DN must not
// replace evidence for the account that owned it at sign-in.
func (s *AccessStore) RenewDirectoryIdentity(ctx context.Context, sid string, id access.Identity) error {
	if id.Provider != "ldap" || !id.Valid() {
		return auth.ErrInvalidCredentials
	}
	var matches bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM access_sessions f JOIN access_principals p ON f.principal_id=p.id
	WHERE f.family=$1 AND f.revoked_at IS NULL AND f.expires_at>clock_timestamp()
	AND p.provider='ldap' AND p.instance=$2 AND p.subject=$3 AND NOT p.suspended)`, sid, id.Instance, id.Subject).Scan(&matches)
	if err != nil {
		return err
	}
	if !matches {
		return auth.ErrInvalidCredentials
	}
	_, err = s.ObserveIdentity(ctx, id)
	return err
}

func (s *AccessStore) CleanAccessSessions(ctx context.Context) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM access_sessions WHERE family IN
 (SELECT family FROM access_sessions WHERE expires_at<now() OR revoked_at IS NOT NULL LIMIT 500)`)
	return err
}
