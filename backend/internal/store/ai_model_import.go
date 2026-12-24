package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// AIModelReport is trusted operator input only. Missing capabilities are
// unknown, including when they were present in an older report.
type AIModelReport struct {
	ConnectionID       string    `json:"connectionId"`
	ConnectionRevision int64     `json:"connectionRevision"`
	Kind               string    `json:"kind"`
	Model              string    `json:"model"`
	ObservedAt         time.Time `json:"observedAt"`
	Streaming          *bool     `json:"streaming"`
	Tools              *bool     `json:"tools"`
	StructuredOutput   *bool     `json:"structuredOutput"`
	ContextLimit       *int64    `json:"contextLimit"`
	UsageSupport       *bool     `json:"usageSupport"`
}

// ImportAIModel requires a current shared connection with a credential, but
// never selects the ciphertext. Serialize against revision changes and record
// both safe audit phases in the same transaction as the capability snapshot.
func ImportAIModel(ctx context.Context, db interface {
	BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
}, r AIModelReport) error {
	_, offset := r.ObservedAt.Zone()
	if !validBudgetID(r.ConnectionID) || r.ConnectionRevision <= 0 || !validJobText(r.Kind) || !validJobText(r.Model) ||
		strings.IndexFunc(r.Model, unicode.IsControl) >= 0 || r.ObservedAt.Unix() <= 0 || offset != 0 || r.ObservedAt.After(time.Now()) ||
		r.ContextLimit != nil && *r.ContextLimit <= 0 {
		return contract.ErrInvalidAgent
	}
	return pgx.BeginTxFunc(ctx, db, pgx.TxOptions{}, func(tx pgx.Tx) error {
		var actor string
		err := tx.QueryRow(ctx, `SELECT current_user FROM ai_connections c
 JOIN ai_credentials k ON k.connection_id=c.id AND k.connection_revision=c.revision
 WHERE c.id=$1 AND c.revision=$2 AND c.kind=$3 AND c.shared AND NOT c.revoked
 FOR UPDATE OF c`, r.ConnectionID, r.ConnectionRevision, r.Kind).Scan(&actor)
		if errors.Is(err, pgx.ErrNoRows) {
			return contract.ErrConnectionNotFound
		}
		if err != nil {
			return err
		}
		audit := contract.AuditEntry{
			ActorID: actor, OperationID: uuid.NewString(), AttemptID: uuid.NewString(),
			Action: "agent.model.import", Phase: "attempt", RouteRev: r.ConnectionRevision,
			RouteID: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(r.ConnectionID))),
			Model:   fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(r.Model))),
		}
		if err = recordAudit(ctx, tx, audit); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO ai_models
 (connection_id,connection_revision,model,observed_at,streaming,tools,structured_output,context_limit,usage_support)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)
 ON CONFLICT(connection_id,model) DO UPDATE SET
 observed_at=excluded.observed_at,streaming=excluded.streaming,tools=excluded.tools,
 structured_output=excluded.structured_output,context_limit=excluded.context_limit,usage_support=excluded.usage_support
 WHERE ai_models.connection_revision=excluded.connection_revision AND ai_models.observed_at<excluded.observed_at`,
			r.ConnectionID, r.ConnectionRevision, r.Model, r.ObservedAt, r.Streaming, r.Tools, r.StructuredOutput, r.ContextLimit, r.UsageSupport)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return contract.ErrConflict
		}
		audit.Phase, audit.Verdict, audit.Outcome = "outcome", "allow", "success"
		return recordAudit(ctx, tx, audit)
	})
}
