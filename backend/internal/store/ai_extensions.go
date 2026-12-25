package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	mcp "github.com/kubecenter/kubecenter/internal/ai/mcp/schema"
)

var _ mcp.Store = (*AIStore)(nil)

// ExtensionRegistration reads only the registration fence. Revoking access
// must remain possible while an unrelated export grant cannot be decrypted.
func (s *AIStore) ExtensionRegistration(ctx context.Context, cluster string) (contract.PolicySet, error) {
	var p contract.PolicySet
	err := pgx.BeginTxFunc(ctx, s.db.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var err error
		p, err = s.registration(ctx, tx, cluster, false)
		return err
	})
	return p, err
}

func RollbackAIMCPMigration(ctx context.Context, databaseURL string) error {
	return rollbackAI(ctx, databaseURL, 62, "migrations/000062_ai_extensions.down.sql")
}

type mcpMode int

const (
	mcpRegistry mcpMode = iota
	mcpTransfer
	mcpSeal
	mcpSealTransfer
	mcpQuarantine
)

// Serialize on the same registration as policy replacement and cluster removal.
// Take the queue or key lock first to match existing transfer and policy writers.
// Disabling and revoking must work while paused or without an available keyring.
func (s *AIStore) mcpTx(ctx context.Context, a mcp.Scope, mode mcpMode, fn func(pgx.Tx, aiKeyring) error) error {
	if a.ActorID == "" || a.SessionID == "" || a.ClusterID == "" {
		return contract.ErrConflict
	}
	err := s.queueTx(ctx, func(tx pgx.Tx) error {
		var ring aiKeyring
		if mode == mcpSeal || mode == mcpSealTransfer {
			var err error
			ring, err = s.lockGrantKeys(ctx, tx)
			if err != nil {
				return err
			}
		}
		if mode == mcpTransfer || mode == mcpSealTransfer {
			if err := lockAdmission(ctx, tx); err != nil {
				return err
			}
		}
		p, err := s.registration(ctx, tx, a.ClusterID, true)
		if err != nil {
			return err
		}
		// An unsafe response must still quarantine the same immutable grant
		// if policy changed while the authorized request was in flight.
		if p.BindingID != a.BindingID || p.Generation != a.Generation || (mode != mcpQuarantine && p.Revision != a.PolicyRev) {
			return contract.ErrConflict
		}
		if err := fn(tx, ring); err != nil {
			return err
		}
		// Sign-out during a lock wait fences even an otherwise successful
		// mutation. Quarantine is protective and must survive disconnection.
		if mode != mcpQuarantine && (a.SessionValid == nil || !a.SessionValid()) {
			return contract.ErrDispatchDenied
		}
		return nil
	})
	if errors.Is(err, pgx.ErrNoRows) || isPgError(err, "23505") {
		return contract.ErrConflict
	}
	return err
}

func (s *AIStore) ReviewMCP(ctx context.Context, a mcp.Scope, t mcp.Tool) (mcp.Tool, error) {
	if t.Protocol != mcp.Protocol || t.Reviewer != a.ActorID {
		return mcp.Tool{}, contract.ErrConflict
	}
	t.State, t.ChangedAt, t.ChangedBy, t.CredentialVersion = "active", nil, "", 0
	t.CredentialRevision = 0
	err := s.mcpTx(ctx, a, mcpRegistry, func(tx pgx.Tx, _ aiKeyring) error {
		return tx.QueryRow(ctx, `INSERT INTO ai_mcp_tools(id,binding_id,generation,endpoint,server_name,server_version,
    server_actors,tool_actors,server_review,tool_review,definition,name,protocol,digest,reviewer)
    VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15) RETURNING reviewed_at`,
			t.ID, a.BindingID, a.Generation, t.Endpoint, t.ServerName, t.ServerVersion, t.ServerActors, t.ToolActors,
			t.ServerReview, t.ToolReview, t.Definition, t.Name, t.Protocol, t.Digest, a.ActorID).Scan(&t.ReviewedAt)
	})
	if err != nil {
		return mcp.Tool{}, err
	}
	return t, nil
}

const mcpPermission = `t.state='active' AND $3=ANY(t.server_actors) AND $3=ANY(t.tool_actors)`

// A directory DN can be reassigned. Never authorize the next sign-in to use
// the prior account's bearer, including through a workflow or a fresh preview.
func mcpSessionHash(a mcp.Scope) []byte {
	if !strings.HasPrefix(a.ActorID, "ldap:") {
		return []byte{}
	}
	login := sha256.Sum256([]byte(a.SessionID))
	return login[:]
}

// The admin history path is list-only. Every lookup by ID requires a live
// grant at both levels, even if the requesting user is also an administrator.
func readMCP(ctx context.Context, tx pgx.Tx, a mcp.Scope, id string, admin bool, offset int) ([]mcp.Tool, error) {
	var ids []string
	if id != "" {
		ids = []string{id}
	}
	return readMCPByIDs(ctx, tx, a, ids, admin, offset)
}

// A workflow references at most twenty distinct reviews. Fetch all of
// them in a single snapshot without walking pages of unrelated grants.
func readMCPByIDs(ctx context.Context, tx pgx.Tx, a mcp.Scope, ids []string, admin bool, offset int) ([]mcp.Tool, error) {
	rows, err := tx.Query(ctx, `SELECT t.id::text,t.endpoint,t.server_name,t.server_version,t.server_actors,t.tool_actors,
   t.server_review,t.tool_review,t.definition,t.name,t.protocol,t.digest,t.reviewer,t.reviewed_at,
   t.state,coalesce(t.changed_by,''),t.changed_at,coalesce(c.version,0),coalesce(e.revision,0)
   FROM ai_mcp_tools t LEFT JOIN ai_mcp_credentials c ON c.tool_id=t.id AND c.actor_id=$3 AND c.login_hash=$7
   LEFT JOIN ai_mcp_credential_edits e ON e.tool_id=t.id AND e.actor_id=$3
   WHERE t.binding_id=$1 AND t.generation=$2 AND ($4 OR (`+mcpPermission+`))
   AND ($5::text[] IS NULL OR t.id::text=ANY($5)) ORDER BY t.reviewed_at DESC,t.id LIMIT 25 OFFSET $6`,
		a.BindingID, a.Generation, a.ActorID, admin, ids, offset, mcpSessionHash(a))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (mcp.Tool, error) {
		var t mcp.Tool
		err := row.Scan(&t.ID, &t.Endpoint, &t.ServerName, &t.ServerVersion, &t.ServerActors, &t.ToolActors,
			&t.ServerReview, &t.ToolReview, &t.Definition, &t.Name, &t.Protocol, &t.Digest, &t.Reviewer, &t.ReviewedAt,
			&t.State, &t.ChangedBy, &t.ChangedAt, &t.CredentialVersion, &t.CredentialRevision)
		return t, err
	})
}

func (s *AIStore) ListMCP(ctx context.Context, a mcp.Scope, admin bool, offset int) ([]mcp.Tool, error) {
	var tools []mcp.Tool
	err := s.mcpTx(ctx, a, mcpRegistry, func(tx pgx.Tx, _ aiKeyring) error {
		var err error
		tools, err = readMCP(ctx, tx, a, "", admin, offset)
		return err
	})
	if err != nil {
		return nil, err
	}
	for i := range tools {
		t := &tools[i]
		if admin {
			t.CredentialVersion = 0
			t.CredentialRevision = 0
		} else {
			t.ServerActors, t.ToolActors = nil, nil
			t.ServerReview, t.ToolReview, t.Reviewer = "", "", ""
		}
	}
	return tools, nil
}

func activeMCP(ctx context.Context, tx pgx.Tx, a mcp.Scope, id string, requireCredential bool) (mcp.Tool, error) {
	if id == "" {
		return mcp.Tool{}, contract.ErrConflict
	}
	result, err := readMCP(ctx, tx, a, id, false, 0)
	if err != nil {
		return mcp.Tool{}, err
	}
	if len(result) != 1 || (requireCredential && (a.CredentialVersion <= 0 || result[0].CredentialVersion != a.CredentialVersion)) {
		return mcp.Tool{}, contract.ErrConflict
	}
	return result[0], nil
}

func (s *AIStore) MCPTool(ctx context.Context, a mcp.Scope, id string) (mcp.Tool, error) {
	var t mcp.Tool
	err := s.mcpTx(ctx, a, mcpRegistry, func(tx pgx.Tx, _ aiKeyring) error {
		var err error
		t, err = activeMCP(ctx, tx, a, id, false)
		return err
	})
	if err != nil {
		return mcp.Tool{}, err
	}
	return t, nil
}

func (s *AIStore) DisableMCP(ctx context.Context, a mcp.Scope, id string, quarantine bool) error {
	state := "disabled"
	mode := mcpRegistry
	if quarantine {
		state = "quarantined"
		mode = mcpQuarantine
	}
	return s.mcpTx(ctx, a, mode, func(tx pgx.Tx, _ aiKeyring) error {
		tag, err := tx.Exec(ctx, `UPDATE ai_mcp_tools t SET state=$5,changed_by=$3,changed_at=clock_timestamp()
    WHERE binding_id=$1 AND generation=$2 AND id=$4 AND state='active'
    AND (NOT $6 OR (`+mcpPermission+`))`, a.BindingID, a.Generation, a.ActorID, id, state, quarantine)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return contract.ErrConflict
		}
		_, err = tx.Exec(ctx, `DELETE FROM ai_mcp_credentials WHERE tool_id=$1`, id)
		return err
	})
}

// PostgreSQL text disallows NUL. Include the exact audience, reviewed
// capability and registration in addition to the immutable tool ID.
func mcpBinding(a mcp.Scope, t mcp.Tool, login []byte) RecordBinding {
	row := strings.Join([]string{a.BindingID, a.Generation, t.ID, t.Endpoint, t.ServerName, t.ServerVersion, t.Protocol, t.Name, t.Digest}, "\x00")
	if len(login) != 0 {
		row += "\x00" + hex.EncodeToString(login)
	}
	return RecordBinding{a.ActorID, row, "ai_mcp_credentials", a.CredentialVersion}
}

func (s *AIStore) SetMCPCredential(ctx context.Context, a mcp.Scope, id, token string) error {
	mode := mcpRegistry
	if token != "" {
		mode = mcpSeal
	}
	return s.mcpTx(ctx, a, mode, func(tx pgx.Tx, ring aiKeyring) error {
		tool, err := activeMCP(ctx, tx, a, id, false)
		if err != nil {
			return err
		}
		// A credential request started before revocation or rotation may
		// not overwrite the newer state. Revocation always removes the key.
		if token != "" && tool.CredentialRevision != a.CredentialVersion {
			return contract.ErrConflict
		}
		_, err = tx.Exec(ctx, `DELETE FROM ai_mcp_credentials WHERE tool_id=$1 AND actor_id=$2`, id, a.ActorID)
		if err != nil {
			return err
		}
		// mcpTx holds the registration lock through this edit and any enrollment.
		err = tx.QueryRow(ctx, `INSERT INTO ai_mcp_credential_edits(tool_id,actor_id,revision)
    VALUES($1,$2,nextval(pg_get_serial_sequence('ai_mcp_credentials','version')))
    ON CONFLICT (tool_id,actor_id) DO UPDATE SET revision=EXCLUDED.revision
    RETURNING revision`, id, a.ActorID).Scan(&a.CredentialVersion)
		if err != nil || token == "" {
			return err
		}
		raw := []byte(token)
		login := mcpSessionHash(a)
		sealed, v, err := ring.seal(mcpBinding(a, tool, login), raw)
		clear(raw)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO ai_mcp_credentials(tool_id,actor_id,version,ciphertext,key_version,login_hash)
    OVERRIDING SYSTEM VALUE VALUES ($1,$2,$3,$4,$5,$6)`, id, a.ActorID, a.CredentialVersion, sealed, v, login)
		return err
	})
}

func (s *AIStore) MCPCredential(ctx context.Context, a mcp.Scope, id string) (string, error) {
	var raw []byte
	err := s.mcpTx(ctx, a, mcpTransfer, func(tx pgx.Tx, _ aiKeyring) error {
		tool, err := activeMCP(ctx, tx, a, id, true)
		if err != nil {
			return err
		}
		var ciphertext []byte
		var version int
		if err := tx.QueryRow(ctx, `SELECT ciphertext,key_version FROM ai_mcp_credentials
    WHERE tool_id=$1 AND actor_id=$2 AND version=$3`, id, a.ActorID, a.CredentialVersion).Scan(&ciphertext, &version); err != nil {
			return err
		}
		raw, err = s.Open(mcpBinding(a, tool, mcpSessionHash(a)), ciphertext, version)
		return err
	})
	defer clear(raw)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// Share the existing key rotation lock and remaining connection batch budget.
func rewrapMCP(ctx context.Context, tx pgx.Tx, ring aiKeyring, limit int) (int, error) {
	rows, err := tx.Query(ctx, `SELECT t.binding_id::text,t.generation,t.id::text,t.endpoint,t.server_name,t.server_version,
    t.protocol,t.name,t.digest,c.actor_id,c.version,c.key_version,c.ciphertext,c.login_hash
    FROM ai_mcp_credentials c JOIN ai_mcp_tools t ON t.id=c.tool_id
    WHERE c.key_version<$1 ORDER BY c.key_version,c.tool_id,c.actor_id LIMIT $2 FOR UPDATE OF c`, ring.Active, limit)
	if err != nil {
		return 0, err
	}
	type entry struct {
		a          mcp.Scope
		t          mcp.Tool
		version    int
		ciphertext []byte
		login      []byte
	}
	batch, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (entry, error) {
		var e entry
		err := row.Scan(&e.a.BindingID, &e.a.Generation, &e.t.ID, &e.t.Endpoint, &e.t.ServerName, &e.t.ServerVersion,
			&e.t.Protocol, &e.t.Name, &e.t.Digest, &e.a.ActorID, &e.a.CredentialVersion, &e.version, &e.ciphertext, &e.login)
		return e, err
	})
	if err != nil {
		return 0, err
	}
	for _, e := range batch {
		b := mcpBinding(e.a, e.t, e.login)
		raw, err := Decrypt(e.ciphertext, ring.Keys[e.version])
		if err != nil {
			return 0, errAIRecord
		}
		token, err := unpackAIRecord(b, raw, e.version)
		clear(raw)
		if err != nil {
			return 0, err
		}
		sealed, v, err := ring.seal(b, token)
		clear(token)
		if err != nil {
			return 0, err
		}
		tag, err := tx.Exec(ctx, `UPDATE ai_mcp_credentials SET ciphertext=$1,key_version=$2
    WHERE tool_id=$3 AND actor_id=$4 AND version=$5`, sealed, v, e.t.ID, e.a.ActorID, e.a.CredentialVersion)
		if err != nil {
			return 0, err
		}
		if tag.RowsAffected() != 1 {
			return 0, contract.ErrConflict
		}
	}
	return len(batch), nil
}

func (s *AIStore) PreviewMCP(ctx context.Context, a mcp.Scope, id, nonce, digest string) error {
	return s.mcpPreview(ctx, a, id, nonce, digest, false)
}

func (s *AIStore) ConsumeMCP(ctx context.Context, a mcp.Scope, id, nonce, digest string) error {
	return s.mcpPreview(ctx, a, id, nonce, digest, true)
}

func (s *AIStore) mcpPreview(ctx context.Context, a mcp.Scope, id, nonce, digest string, consume bool) error {
	return s.mcpTx(ctx, a, mcpTransfer, func(tx pgx.Tx, _ aiKeyring) error {
		if _, err := activeMCP(ctx, tx, a, id, true); err != nil {
			return err
		}
		// The immutable tool ID binds registration and generation. A credential
		// change cascades to these records and the policy revision must still match.
		session := sha256.Sum256([]byte(a.SessionID))
		query := `DELETE FROM ai_mcp_previews WHERE nonce=$1 AND tool_id=$2 AND actor_id=$3 AND credential_version=$4
    AND session_hash=$5 AND cluster_id=$6 AND policy_revision=$7 AND digest=$8 AND expires_at>clock_timestamp()`
		if !consume {
			if _, err := tx.Exec(ctx, `DELETE FROM ai_mcp_previews WHERE nonce IN
     (SELECT nonce FROM ai_mcp_previews WHERE expires_at<=statement_timestamp() ORDER BY expires_at LIMIT 256)`); err != nil {
				return err
			}
			query = `INSERT INTO ai_mcp_previews(nonce,tool_id,actor_id,credential_version,session_hash,cluster_id,policy_revision,digest)
     SELECT $1,$2,$3,$4,$5,$6,$7,$8 WHERE (SELECT count(*) FROM ai_mcp_previews
       WHERE actor_id=$3 AND cluster_id=$6 AND expires_at>statement_timestamp())<32`
		}
		tag, err := tx.Exec(ctx, query, nonce, id, a.ActorID, a.CredentialVersion, session[:], a.ClusterID, a.PolicyRev, digest)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return contract.ErrConflict
		}
		return nil
	})
}
