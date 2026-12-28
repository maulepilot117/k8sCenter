package store

import (
	"bytes"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"math"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// RecordBinding is supplied independently by the reader. Never take these
// values from the ciphertext being checked.
type RecordBinding struct {
	OwnerID, RowID, Purpose string
	Revision                int64
}

func (b RecordBinding) valid() bool {
	return b.OwnerID != "" && b.RowID != "" && b.Purpose != "" && b.Revision > 0
}

type aiEnvelope struct {
	Binding RecordBinding
	Version int
	Payload []byte
}

type aiKeyring struct {
	Active int            `json:"active"`
	Keys   map[int]string `json:"keys"`
}

var errAIRing = errors.New("invalid or unavailable AI encryption keyring")
var errAIRecord = errors.New("invalid AI encrypted record")

// NewAIStoreWithKeyFile reads a mounted Secret. Each operation opens one
// immutable snapshot so atomic file replacement cannot split a batch.
func NewAIStoreWithKeyFile(db *DB, localID, path string) (*AIStore, error) {
	s := &AIStore{db: db, localID: localID, keyFile: path}
	if _, err := s.keyring(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *AIStore) keyring() (aiKeyring, error) {
	r := aiKeyring{Active: 1, Keys: map[int]string{1: s.key}}
	if s.keyFile != "" {
		const maxBytes = 64 << 10
		f, err := os.Open(s.keyFile)
		if err != nil {
			return aiKeyring{}, errAIRing
		}
		defer f.Close()
		data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
		r = aiKeyring{}
		// Never expose key material through parse diagnostics.
		if err != nil || len(data) > maxBytes || jsonv2.Unmarshal(data, &r, jsonv2.RejectUnknownMembers(true)) != nil {
			return aiKeyring{}, errAIRing
		}
	}
	if r.Keys[r.Active] == "" {
		return aiKeyring{}, errAIRing
	}
	for version, key := range r.Keys {
		if version < 1 || version > math.MaxInt32 || len(strings.TrimSpace(key)) < 32 {
			return aiKeyring{}, errAIRing
		}
	}
	return r, nil
}

// Seal uses the current external key and authenticates the entire binding.
func (s *AIStore) Seal(b RecordBinding, plaintext []byte) ([]byte, int, error) {
	r, err := s.keyring()
	if err != nil {
		return nil, 0, err
	}
	return r.seal(b, plaintext)
}

func (r aiKeyring) seal(b RecordBinding, plaintext []byte) ([]byte, int, error) {
	if !b.valid() {
		return nil, 0, errAIRecord
	}
	raw, err := json.Marshal(aiEnvelope{b, r.Active, plaintext})
	if err != nil {
		return nil, 0, err
	}
	c, err := Encrypt(raw, r.Keys[r.Active])
	return c, r.Active, err
}

// Open releases plaintext only after checking the expected identity and version.
func (s *AIStore) Open(b RecordBinding, c []byte, version int) ([]byte, error) {
	r, err := s.keyring()
	if err != nil {
		return nil, err
	}
	raw, err := Decrypt(c, r.Keys[version])
	if err != nil {
		return nil, errAIRecord
	}
	return unpackAIRecord(b, raw, version)
}

func unpackAIRecord(b RecordBinding, raw []byte, version int) ([]byte, error) {
	var e aiEnvelope
	if !b.valid() || json.Unmarshal(raw, &e) != nil || e.Binding != b || e.Version != version {
		return nil, errAIRecord
	}
	return e.Payload, nil
}

type encryptedGrant struct {
	owner, id, route, binding, generation string
	revision, routeRev                    int64
	version                               int
	ciphertext                            []byte
}

const grantFields = `p.owner_id, g.id::text, g.route_id, p.binding_id::text, p.generation,
 p.revision, g.route_revision, g.key_version, g.ciphertext`

func grantBinding(owner, id string, revision int64) RecordBinding {
	return RecordBinding{owner, id, "ai_export_grants", revision}
}

func (r aiKeyring) openGrant(g encryptedGrant) (storedGrant, error) {
	raw, err := Decrypt(g.ciphertext, r.Keys[g.version])
	if err != nil {
		return storedGrant{}, errAIRecord
	}
	// Only PR01 grants used this exact serialized prefix. They predate
	// encrypted owner and generation fields. Never retry a failed envelope
	// validation as a legacy decode, even when using the original key.
	legacy := g.version == 1 && bytes.HasPrefix(raw, []byte(`{"BindingID":`))
	if !legacy {
		raw, err = unpackAIRecord(grantBinding(g.owner, g.id, g.revision), raw, g.version)
		if err != nil {
			return storedGrant{}, err
		}
	}
	var row storedGrant
	if json.Unmarshal(raw, &row) != nil || row.BindingID != g.binding || row.Revision != g.revision ||
		row.Grant.ID != g.id || row.Grant.RouteID != g.route || row.Grant.RouteRev != g.routeRev ||
		(!legacy && row.Generation != g.generation) || (legacy && row.Generation != "") {
		return storedGrant{}, errAIRecord
	}
	return row, nil
}

func (r aiKeyring) sealGrant(owner, binding, generation string, revision int64, grant contract.ExportGrant, reviews map[string]accessReview) ([]byte, int, error) {
	data, err := json.Marshal(storedGrant{binding, revision, grant, generation, reviews})
	if err != nil {
		return nil, 0, err
	}
	return r.seal(grantBinding(owner, grant.ID, revision), data)
}

// lockGrantKeys must be the first lock taken by both writers and rewrappers.
// A rotation waits for any previous writer to commit before scanning. Later
// writers reload the mount under the same lock and must meet the durable
// version floor even when all grants have since been revoked.
func (s *AIStore) lockGrantKeys(ctx context.Context, tx pgx.Tx) (aiKeyring, error) {
	var floor int
	if err := tx.QueryRow(ctx, "SELECT version FROM ai_key_state WHERE singleton FOR UPDATE").Scan(&floor); err != nil {
		return aiKeyring{}, err
	}
	r, err := s.keyring()
	if err != nil {
		return aiKeyring{}, err
	}
	if r.Active < floor {
		return aiKeyring{}, errors.New("stale AI encryption key version")
	}
	if r.Active > floor {
		tag, err := tx.Exec(ctx, "UPDATE ai_key_state SET version=$1 WHERE singleton", r.Active)
		if err != nil {
			return aiKeyring{}, err
		}
		if tag.RowsAffected() != 1 {
			return aiKeyring{}, contract.ErrConflict
		}
	}
	return r, nil
}

// RewrapGrants advances one bounded batch. Key versions increase monotonically
// so a replica with an older mount cannot undo a newer replica's rotation.
func (s *AIStore) RewrapGrants(ctx context.Context, limit int) (int, error) {
	if limit < 1 || limit > 1000 {
		return 0, errors.New("invalid AI rewrap batch size")
	}
	count := 0
	// The scan must see commits made while waiting for the singleton.
	err := pgx.BeginTxFunc(ctx, s.db.Pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		r, err := s.lockGrantKeys(ctx, tx)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
            SELECT `+grantFields+`, c.is_local, c.created_at
            FROM ai_export_grants g JOIN ai_policies p ON p.id = g.policy_id
            JOIN clusters c ON c.ai_binding_id = p.binding_id
            WHERE g.key_version < $1 ORDER BY g.id
            LIMIT $2 FOR UPDATE OF g`, r.Active, limit)
		if err != nil {
			return err
		}
		batch, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (encryptedGrant, error) {
			var g encryptedGrant
			var local bool
			var created time.Time
			err := row.Scan(&g.owner, &g.id, &g.route, &g.binding, &g.generation, &g.revision, &g.routeRev, &g.version, &g.ciphertext, &local, &created)
			if err != nil {
				return g, err
			}
			generation := created.UTC().Format(time.RFC3339Nano)
			if local {
				generation = "local"
			}
			if g.generation != generation {
				return g, errAIRecord
			}
			return g, nil
		})
		if err != nil {
			return err
		}
		for _, g := range batch {
			grant, err := r.openGrant(g)
			if err != nil {
				return err
			}
			c, v, err := r.sealGrant(g.owner, g.binding, g.generation, g.revision, grant.Grant, grant.Reviews)
			if err != nil {
				return err
			}
			tag, err := tx.Exec(ctx, `
                UPDATE ai_export_grants g SET ciphertext=$1, key_version=$2
                FROM ai_policies p WHERE g.policy_id=p.id AND g.id=$3 AND g.key_version=$4
                AND p.revision=$5 AND p.binding_id=$6 AND p.owner_id=$7`, c, v, g.id, g.version, g.revision, g.binding, g.owner)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return contract.ErrConflict
			}
			count++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}
