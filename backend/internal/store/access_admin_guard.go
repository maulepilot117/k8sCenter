package store

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/config"
)

// Evaluate the final state of the complete batch under the same lock as
// DeleteLeavingAnAdmin and RevokePasskeys. An administrator must be able
// to start a full session under the current passkey requirement.
func checkShadowAdminSuspensions(ctx context.Context, tx pgx.Tx, excluded, promoted []string, managed bool) error {
	if len(excluded) == 0 && len(promoted) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext($1))", lastAdminLock); err != nil {
		return fmt.Errorf("locking admin inventory: %w", err)
	}
	var remains, requirePasskeys bool
	var rpID string
	if managed {
		// Pilot startup saves its preset before serving. Lock both the policy
		// and hostname through commit so a handoff checks a single configuration.
		var origins []string
		if err := tx.QueryRow(ctx, `SELECT require_passkeys,passkeys_rp_id,passkeys_origins
			FROM app_settings WHERE id=1 FOR SHARE`).Scan(&requirePasskeys, &rpID, &origins); err != nil {
			return err
		}
		// Match sessionScope: with no usable hostname a password gives a
		// full session, and stored credentials cannot start a ceremony.
		if rpID == "" || config.ValidatePasskeyHostname(rpID, origins) != nil {
			rpID, requirePasskeys = "", false
		}
	}
	err := tx.QueryRow(ctx, `
SELECT EXISTS (
	SELECT FROM local_users u
	WHERE ('admin'=ANY(u.roles) OR u.id=ANY($2::text[])) AND NOT (u.id=ANY($1::text[]))
	  -- Migration 34 rollback locked passwordless accounts with a non-null sentinel.
	  AND ((NOT $3 AND u.password_phc NOT IN ('','!locked:passkey-only-account-rolled-back')) OR EXISTS (
		SELECT FROM webauthn_credentials c WHERE c.user_id=u.id
		  AND (NOT $4 OR ($5<>'' AND c.rp_id=$5))))
)`, excluded, promoted, requirePasskeys, managed, rpID).Scan(&remains)
	if err != nil {
		return fmt.Errorf("checking remaining signable admins: %w", err)
	}
	if !remains {
		return auth.ErrLastAdmin
	}
	return nil
}
