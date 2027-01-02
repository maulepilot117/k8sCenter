package store

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/auth"
)

// checkShadowAdminSuspensions evaluates the complete proposed suspension
// set. Call before taking user row locks in a READ COMMITTED transaction.
// Serialize with DeleteLeavingAnAdmin and RevokePasskeys without changing
// the actual user's permissions or invalidating sessions in shadow mode.
func checkShadowAdminSuspensions(ctx context.Context, tx pgx.Tx, suspendedLocalUserIDs []string) error {
	if len(suspendedLocalUserIDs) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext($1))", lastAdminLock); err != nil {
		return fmt.Errorf("locking admin inventory: %w", err)
	}
	var remains bool
	err := tx.QueryRow(ctx, `
SELECT EXISTS (
	SELECT FROM local_users u
	WHERE 'admin'=ANY(u.roles) AND NOT (u.id=ANY($1::text[]))
	  AND (u.password_phc IS NOT NULL OR EXISTS (
		SELECT FROM webauthn_credentials c WHERE c.user_id=u.id))
)`, suspendedLocalUserIDs).Scan(&remains)
	if err != nil {
		return fmt.Errorf("checking remaining signable admins: %w", err)
	}
	if !remains {
		return auth.ErrLastAdmin
	}
	return nil
}
