package store

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// Called under the AI writer lock. The delete path holds the local user
// row before taking that lock. Use a snapshot read to avoid reversing the
// lock order. A concurrent uncommitted delete will clear our write next.
func requireLocalOwner(ctx context.Context, tx pgx.Tx, actor string) error {
	var exists bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM local_users WHERE id=$1)", actor).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return contract.ErrConnectionNotFound
	}
	return nil
}

func revokePersonalConnections(ctx context.Context, tx pgx.Tx, actor string) error {
	if _, err := tx.Exec(ctx, "SELECT version FROM ai_key_state WHERE singleton FOR UPDATE"); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `WITH owned AS (
		SELECT id FROM ai_connections WHERE owner_id=$1 AND NOT shared AND NOT revoked
	), removed_keys AS (
		DELETE FROM ai_credentials WHERE connection_id IN (SELECT id FROM owned)
	) DELETE FROM ai_models WHERE connection_id IN (SELECT id FROM owned)`, actor)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE ai_connections SET revoked=true,revision=revision+1,updated_at=now()
		WHERE owner_id=$1 AND NOT shared AND NOT revoked`, actor)
	return err
}
