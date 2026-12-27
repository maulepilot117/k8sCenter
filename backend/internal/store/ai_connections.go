package store

import (
	"context"
	"crypto/hmac"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// The parent check is repeated on reads. A personal route never outlives
// the exact shared destination that the user selected.
const connectionFields = `c.id::text, c.owner_id, c.revision, c.shared, c.kind, c.endpoint, c.trust_ref,
    c.allow_personal, COALESCE(c.template_id::text,''), c.template_revision, k.connection_id IS NOT NULL`
const liveConnections = ` FROM ai_connections c
    LEFT JOIN ai_credentials k ON k.connection_id=c.id AND k.connection_revision=c.revision
    WHERE NOT c.revoked AND (c.shared OR EXISTS (
        SELECT FROM ai_connections p WHERE p.id=c.template_id AND p.shared AND p.allow_personal
        AND NOT p.revoked AND p.revision=c.template_revision AND p.kind=c.kind
        AND p.endpoint=c.endpoint AND p.trust_ref=c.trust_ref))`

func scanAIConnection(row pgx.Row, extra ...any) (contract.Connection, error) {
	var c contract.Connection
	fields := []any{&c.ID, &c.OwnerID, &c.Revision, &c.Shared, &c.Kind, &c.Endpoint, &c.TrustRef,
		&c.AllowPersonal, &c.TemplateID, &c.TemplateRev, &c.HasCredential}
	err := row.Scan(append(fields, extra...)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return contract.Connection{}, contract.ErrConnectionNotFound
	}
	return c, err
}

func (s *AIStore) Connections(ctx context.Context, actor string, shared bool) ([]contract.Connection, error) {
	if actor == "" {
		return nil, contract.ErrInvalidConnection
	}
	rows, err := s.db.Pool.Query(ctx, "SELECT "+connectionFields+liveConnections+
		" AND c.shared=$1 AND (c.shared OR c.owner_id=$2) ORDER BY c.id", shared, actor)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (contract.Connection, error) { return scanAIConnection(row) })
}

func validConnectionID(id string) bool {
	u, err := uuid.Parse(id)
	return err == nil && u != uuid.Nil && u.String() == id
}

type connectionReader interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

type encryptedCredential struct {
	ciphertext []byte
	version    int
}

func loadConnection(ctx context.Context, q connectionReader, actor, id string, revision int64, key *encryptedCredential) (contract.Connection, error) {
	if actor == "" || !validConnectionID(id) || revision < 1 {
		return contract.Connection{}, contract.ErrInvalidConnection
	}
	fields := connectionFields
	var extra []any
	if key != nil {
		fields += ", k.ciphertext, COALESCE(k.key_version,0)"
		extra = []any{&key.ciphertext, &key.version}
	}
	c, err := scanAIConnection(q.QueryRow(ctx, "SELECT "+fields+liveConnections+
		" AND c.id=$1 AND (c.shared OR c.owner_id=$2)", id, actor), extra...)
	if err != nil {
		return contract.Connection{}, err
	}
	if c.Revision != revision {
		return contract.Connection{}, contract.ErrConflict
	}
	return c, nil
}

func (s *AIStore) Connection(ctx context.Context, actor, id string, revision int64) (contract.Connection, error) {
	return loadConnection(ctx, s.db.Pool, actor, id, revision, nil)
}

// A visible template is never a substitute for the user's own credential.
// liveConnections also checks the parent's current revision and destination.
func personalModelRoute(ctx context.Context, tx pgx.Tx, actor string, a contract.ModelAccess, d contract.ModelDefault) error {
	c, err := loadConnection(ctx, tx, actor, d.RouteID, d.RouteRev, nil)
	if err != nil {
		return modelAccessError(err)
	}
	if c.Shared || !c.HasCredential || c.OwnerID != actor || c.TemplateID != a.TemplateID || c.TemplateRev != a.TemplateRev {
		return contract.ErrDispatchDenied
	}
	return nil
}

// Construct the authenticated purpose from the live row, never from data
// supplied alongside the ciphertext. JSON keeps all string boundaries intact.
func credentialBinding(c contract.Connection) RecordBinding {
	destination, _ := json.Marshal([]any{c.Shared, c.Kind, c.Endpoint, c.TrustRef, c.TemplateID, c.TemplateRev, c.AllowPersonal})
	return RecordBinding{c.OwnerID, c.ID, "ai_credentials:" + string(destination), c.Revision}
}

func (r aiKeyring) openCredential(c contract.Connection, k encryptedCredential) ([]byte, error) {
	raw, err := Decrypt(k.ciphertext, r.Keys[k.version])
	if err != nil {
		return nil, errAIRecord
	}
	return unpackAIRecord(credentialBinding(c), raw, k.version)
}

func (s *AIStore) ConnectionCredential(ctx context.Context, actor string, expected contract.Connection) ([]byte, error) {
	var key encryptedCredential
	c, err := loadConnection(ctx, s.db.Pool, actor, expected.ID, expected.Revision, &key)
	if err != nil {
		return nil, err
	}
	// The caller has already validated and pinned this precise destination.
	// Compare against the same snapshot that supplied the ciphertext.
	if c != expected {
		return nil, contract.ErrConflict
	}
	if !c.HasCredential {
		return nil, nil
	}
	ring, err := s.keyring()
	if err != nil {
		return nil, err
	}
	return ring.openCredential(c, key)
}

// Compare the original request with its still-live result under the same
// writer lock. A superseded receipt is a conflict, never a fresh create.
func replayConnection(ctx context.Context, tx pgx.Tx, ring aiKeyring, actor string, c contract.Connection, credential []byte) (contract.Connection, bool, error) {
	var id string
	var rev int64
	err := tx.QueryRow(ctx, `SELECT connection_id::text,result_revision FROM ai_connection_operations
        WHERE actor_id=$1 AND operation_id=$2`, actor, c.OperationID).Scan(&id, &rev)
	if errors.Is(err, pgx.ErrNoRows) {
		return contract.Connection{}, false, nil
	}
	if err != nil {
		return contract.Connection{}, false, err
	}
	var key encryptedCredential
	current, err := loadConnection(ctx, tx, actor, id, rev, &key)
	if errors.Is(err, contract.ErrConnectionNotFound) {
		return contract.Connection{}, false, contract.ErrConflict
	}
	if err != nil {
		return contract.Connection{}, false, err
	}
	if c.ID == "" {
		c.ID = id
	}
	c.Revision++
	c.OwnerID = current.OwnerID
	c.OperationID = ""
	if c != current {
		return contract.Connection{}, false, contract.ErrConflict
	}
	if current.HasCredential {
		existing, err := ring.openCredential(current, key)
		if err != nil {
			return contract.Connection{}, false, err
		}
		defer clear(existing)
		if !hmac.Equal(existing, credential) {
			return contract.Connection{}, false, contract.ErrConflict
		}
	}
	return current, true, nil
}

// All connection mutations serialize on ai_key_state. Invalidate model
// snapshots and credentials before bumping the referenced revisions.
func invalidateConnection(ctx context.Context, tx pgx.Tx, id string) error {
	_, err := tx.Exec(ctx, `WITH affected AS (
        SELECT id FROM ai_connections WHERE (id=$1 OR template_id=$1) AND NOT revoked
    ), cleared AS (
        DELETE FROM ai_credentials WHERE connection_id IN (SELECT id FROM affected)
    ) DELETE FROM ai_models WHERE connection_id IN (SELECT id FROM affected)`, id)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE ai_connections SET revoked=true,revision=revision+1,updated_at=now()
        WHERE template_id=$1 AND NOT revoked`, id)
	return err
}

func (s *AIStore) SaveConnection(ctx context.Context, actor string, c contract.Connection, credential []byte) (contract.Connection, error) {
	if actor == "" || len(actor) > 1024 || len(credential) > 16<<10 || c.Revoked ||
		(c.OperationID != "" && !validConnectionID(c.OperationID)) ||
		(c.ID == "" && c.Revision != 0) || (c.ID != "" && (!validConnectionID(c.ID) || c.Revision < 1)) {
		return contract.Connection{}, contract.ErrInvalidConnection
	}
	if c.Shared {
		if c.TemplateID != "" || c.TemplateRev != 0 || c.Kind == "" || c.Endpoint == "" || len(c.Endpoint) > 4096 || len(c.TrustRef) > 1024 {
			return contract.Connection{}, contract.ErrInvalidConnection
		}
	} else if len(credential) == 0 || !validConnectionID(c.TemplateID) || c.TemplateRev < 1 || c.AllowPersonal || c.Kind != "" || c.Endpoint != "" || c.TrustRef != "" {
		return contract.Connection{}, contract.ErrInvalidConnection
	}
	c.HasCredential = len(credential) > 0
	c.OwnerID = actor
	err := pgx.BeginTxFunc(ctx, s.db.Pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		ring, err := s.lockGrantKeys(ctx, tx)
		if err != nil {
			return err
		}
		if c.LocalOwner {
			if err := requireLocalOwner(ctx, tx, actor); err != nil {
				return err
			}
			c.LocalOwner = false
		}
		if !c.Shared {
			// Filter visibility before comparing revisions. A hidden template
			// and a missing UUID must produce the same response.
			p, err := scanAIConnection(tx.QueryRow(ctx, "SELECT "+connectionFields+liveConnections+
				" AND c.id=$1 AND c.shared AND c.allow_personal", c.TemplateID))
			if err != nil {
				return err
			}
			if p.Revision != c.TemplateRev {
				return contract.ErrConflict
			}
			c.Kind, c.Endpoint, c.TrustRef = p.Kind, p.Endpoint, p.TrustRef
		}
		if c.OperationID != "" {
			prior, found, err := replayConnection(ctx, tx, ring, actor, c, credential)
			if err != nil {
				return err
			}
			if found {
				c = prior
				return nil
			}
		}
		if c.ID == "" {
			// The singleton writer lock serializes this count with every
			// create and revoke. Exact retries and updates consume no slot.
			const maxLiveConnections = 128
			var live int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM ai_connections
                WHERE NOT revoked AND shared=$1 AND (shared OR owner_id=$2)`, c.Shared, actor).Scan(&live); err != nil {
				return err
			}
			if live >= maxLiveConnections {
				return contract.ErrConnectionLimit
			}
			err = tx.QueryRow(ctx, `INSERT INTO ai_connections
                (owner_id,shared,kind,endpoint,trust_ref,allow_personal,template_id,template_revision)
                VALUES($1,$2,$3,$4,$5,$6,NULLIF($7,'')::uuid,$8) RETURNING id::text,revision`,
				actor, c.Shared, c.Kind, c.Endpoint, c.TrustRef, c.AllowPersonal, c.TemplateID, c.TemplateRev).Scan(&c.ID, &c.Revision)
		} else {
			current, err := scanAIConnection(tx.QueryRow(ctx, "SELECT "+connectionFields+liveConnections+
				" AND c.id=$1 AND c.shared=$2 AND (c.shared OR c.owner_id=$3)", c.ID, c.Shared, actor))
			if err != nil {
				return err
			}
			if current.Revision != c.Revision {
				return contract.ErrConflict
			}
			c.OwnerID = current.OwnerID
			if err := invalidateConnection(ctx, tx, c.ID); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, `UPDATE ai_connections SET kind=$1,endpoint=$2,trust_ref=$3,allow_personal=$4,
                template_id=NULLIF($5,'')::uuid,template_revision=$6,revision=revision+1,updated_at=now()
                WHERE id=$7 AND revision=$8 AND shared=$9 AND NOT revoked RETURNING revision`,
				c.Kind, c.Endpoint, c.TrustRef, c.AllowPersonal, c.TemplateID, c.TemplateRev, c.ID, c.Revision, c.Shared).Scan(&c.Revision); err != nil {
				return err
			}
		}
		if err != nil {
			return err
		}
		if c.HasCredential {
			sealed, version, err := ring.seal(credentialBinding(c), credential)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO ai_credentials(connection_id,connection_revision,key_version,ciphertext)
                VALUES($1,$2,$3,$4)`, c.ID, c.Revision, version, sealed); err != nil {
				return err
			}
		}
		if c.OperationID != "" {
			_, err = tx.Exec(ctx, `INSERT INTO ai_connection_operations(actor_id,operation_id,connection_id,result_revision)
                VALUES($1,$2,$3,$4)`, actor, c.OperationID, c.ID, c.Revision)
			c.OperationID = ""
		}
		return err
	})
	if isPgError(err, "23514") {
		return contract.Connection{}, contract.ErrInvalidConnection
	}
	if err != nil {
		return contract.Connection{}, err
	}
	return c, nil
}

func (s *AIStore) RevokeConnection(ctx context.Context, actor string, shared bool, id string, revision int64) error {
	if actor == "" || len(actor) > 1024 || !validConnectionID(id) || revision < 1 {
		return contract.ErrInvalidConnection
	}
	return pgx.BeginTxFunc(ctx, s.db.Pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		// Keep revocation available even if the key mount is unavailable.
		if _, err := tx.Exec(ctx, "SELECT version FROM ai_key_state WHERE singleton FOR UPDATE"); err != nil {
			return err
		}
		var rev int64
		var revoked bool
		var by string
		err := tx.QueryRow(ctx, `SELECT revision,revoked,COALESCE(revoked_by,'') FROM ai_connections
            WHERE id=$1 AND shared=$2 AND (shared OR owner_id=$3) FOR UPDATE`, id, shared, actor).Scan(&rev, &revoked, &by)
		if errors.Is(err, pgx.ErrNoRows) {
			return contract.ErrConnectionNotFound
		}
		if err != nil {
			return err
		}
		if revoked {
			if rev-1 == revision && by == actor {
				return nil
			}
			return contract.ErrConnectionNotFound
		}
		if rev != revision {
			return contract.ErrConflict
		}
		if err := invalidateConnection(ctx, tx, id); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE ai_connections SET revoked=true,revoked_by=$2,
            revision=revision+1,updated_at=now() WHERE id=$1`, id, actor)
		return err
	})
}

func (s *AIStore) RewrapCredentials(ctx context.Context, limit int) (int, error) {
	if limit < 1 || limit > 1000 {
		return 0, errors.New("invalid AI rewrap batch size")
	}
	count := 0
	err := pgx.BeginTxFunc(ctx, s.db.Pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		ring, err := s.lockGrantKeys(ctx, tx)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, "SELECT "+connectionFields+`,k.ciphertext,k.key_version
            FROM ai_credentials k JOIN ai_connections c ON c.id=k.connection_id AND c.revision=k.connection_revision
            WHERE k.key_version<$1 ORDER BY k.key_version,k.connection_id LIMIT $2 FOR UPDATE OF k`, ring.Active, limit)
		if err != nil {
			return err
		}
		type entry struct {
			c   contract.Connection
			key encryptedCredential
		}
		batch, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (entry, error) {
			var k encryptedCredential
			c, err := scanAIConnection(row, &k.ciphertext, &k.version)
			return entry{c, k}, err
		})
		if err != nil {
			return err
		}
		for _, item := range batch {
			raw, err := ring.openCredential(item.c, item.key)
			if err != nil {
				return err
			}
			sealed, v, err := ring.seal(credentialBinding(item.c), raw)
			clear(raw)
			if err != nil {
				return err
			}
			tag, err := tx.Exec(ctx, `UPDATE ai_credentials SET ciphertext=$1,key_version=$2
                WHERE connection_id=$3 AND connection_revision=$4 AND key_version=$5`, sealed, v, item.c.ID, item.c.Revision, item.key.version)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return contract.ErrConflict
			}
			count++
		}
		if remaining := limit - count; remaining > 0 {
			n, err := rewrapMCP(ctx, tx, ring, remaining)
			if err != nil {
				return err
			}
			count += n
		}
		if remaining := limit - count; remaining > 0 {
			n, err := rewrapWorkflowResults(ctx, tx, ring, remaining)
			if err != nil {
				return err
			}
			count += n
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}
