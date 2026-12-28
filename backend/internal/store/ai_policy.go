package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// AIStore uses a dedicated key. Never substitute the JWT signing key.
type AIStore struct {
	db      *DB
	localID string
	key     string
	keyFile string
}

func NewAIStore(db *DB, localID, key string) *AIStore {
	return &AIStore{db: db, localID: localID, key: key}
}

// registration reads the same generation as YAML target pinning, directly
// from the registration row. A cached TargetSchema alone can lag a deletion.
func (s *AIStore) registration(ctx context.Context, tx pgx.Tx, cluster string, lock bool) (contract.PolicySet, error) {
	p := contract.PolicySet{ClusterID: cluster, Grants: []contract.ExportGrant{}}
	local := cluster == "local"
	if local {
		cluster = s.localID
	}
	q := "SELECT ai_binding_id::text, created_at FROM clusters WHERE id=$1 AND is_local=$2"
	if lock {
		q += " FOR UPDATE"
	}
	var created time.Time
	if err := tx.QueryRow(ctx, q, cluster, local).Scan(&p.BindingID, &created); err != nil {
		return p, err
	}
	p.Generation = created.UTC().Format(time.RFC3339Nano)
	if local {
		p.Generation = "local"
	}
	err := tx.QueryRow(ctx, `SELECT revision FROM ai_policies WHERE binding_id=$1 AND generation=$2`, p.BindingID, p.Generation).Scan(&p.Revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, nil
	}
	return p, err
}

// Called under the registration lock after inserting the first choice. This
// positive revision fences future changes without creating an export grant.
func initializeModelPolicy(ctx context.Context, tx pgx.Tx, p contract.PolicySet, owner string) error {
	_, err := tx.Exec(ctx, `INSERT INTO ai_policies(binding_id,generation,owner_id,revision)
		VALUES($1,$2,$3,1)`, p.BindingID, p.Generation, owner)
	return err
}

// Bind encrypted rules to their registration, policy version and grant row.
type storedGrant struct {
	BindingID  string
	Revision   int64
	Grant      contract.ExportGrant
	Generation string
	Reviews    map[string]accessReview `json:",omitempty"`
}

func (s *AIStore) Policies(ctx context.Context, cluster string) (contract.PolicySet, error) {
	return s.readPolicies(ctx, cluster, true)
}

// BasePolicies is for the policy editor. Never copy a temporary, reviewed
// expansion into the permanent rules when saving an unrelated admin edit.
func (s *AIStore) BasePolicies(ctx context.Context, cluster string) (contract.PolicySet, error) {
	return s.readPolicies(ctx, cluster, false)
}

func (s *AIStore) readPolicies(ctx context.Context, cluster string, effective bool) (contract.PolicySet, error) {
	var p contract.PolicySet
	err := pgx.BeginTxFunc(ctx, s.db.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var err error
		p, err = s.registration(ctx, tx, cluster, false)
		if err != nil || p.Revision == 0 {
			return err
		}
		keys, err := s.keyring()
		if err != nil {
			return err
		}
		reviews := accessReviews{}
		if err := readGrants(ctx, tx, keys, &p, reviews); err != nil || !effective || len(reviews) == 0 {
			return err
		}
		p, err = reviewedPolicies(p, reviews)
		return err
	})
	if err != nil {
		return contract.PolicySet{}, err
	}
	return p, nil
}

func readGrants(ctx context.Context, tx pgx.Tx, keys aiKeyring, p *contract.PolicySet, reviews accessReviews) error {
	rows, err := tx.Query(ctx, `
			SELECT `+grantFields+`
			FROM ai_export_grants g JOIN ai_policies p ON p.id = g.policy_id
			WHERE p.binding_id = $1 AND p.generation = $2
			ORDER BY g.id`, p.BindingID, p.Generation)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var g encryptedGrant
		err := rows.Scan(&g.owner, &g.id, &g.route, &g.binding, &g.generation, &g.revision, &g.routeRev, &g.version, &g.ciphertext)
		if err != nil {
			return err
		}
		grant, err := keys.openGrant(g)
		if err != nil {
			return err
		}
		p.Grants = append(p.Grants, grant.Grant)
		for assignment, review := range grant.Reviews {
			reviews[accessKey{grant.Grant.ID, assignment}] = review
		}
	}
	return rows.Err()
}

// policyReplay runs under the registration row lock. The receipt and grants
// commit together. The canonical typed request fixes the entire response,
// including its revision, so a retry never needs to read back newer grants.
func policyReplay(ctx context.Context, tx pgx.Tx, actor string, p contract.PolicySet) (bool, error) {
	body, err := json.Marshal(p)
	if err != nil {
		return false, err
	}
	digest := sha256.Sum256(body)
	tag, err := tx.Exec(ctx, `
		INSERT INTO ai_policy_operations (binding_id, actor_id, operation_id, request_hash, result_revision)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (binding_id, actor_id, operation_id) DO NOTHING`,
		p.BindingID, actor, string(p.OperationID), digest[:], p.Revision+1)
	if err != nil || tag.RowsAffected() == 1 {
		return false, err
	}
	var same bool
	err = tx.QueryRow(ctx, `
		SELECT request_hash = $4 AND result_revision = $5 FROM ai_policy_operations
		WHERE binding_id = $1 AND actor_id = $2 AND operation_id = $3`,
		p.BindingID, actor, string(p.OperationID), digest[:], p.Revision+1).Scan(&same)
	if err != nil {
		return false, err
	}
	if !same {
		return false, contract.ErrConflict
	}
	return true, nil
}

// PutPolicies serializes the initial create, updates and cluster deletion on
// the same row. A failed replacement leaves the previous grant set intact.
func (s *AIStore) PutPolicies(ctx context.Context, owner string, p contract.PolicySet) error {
	err := pgx.BeginFunc(ctx, s.db.Pool, func(tx pgx.Tx) error {
		keys, err := s.lockGrantKeys(ctx, tx)
		if err != nil {
			return err
		}
		current, err := s.registration(ctx, tx, p.ClusterID, true)
		if errors.Is(err, pgx.ErrNoRows) {
			return contract.ErrConflict
		}
		if err != nil {
			return err
		}
		if owner == "" || current.BindingID != p.BindingID || current.Generation != p.Generation {
			return contract.ErrConflict
		}
		if p.OperationID != "" {
			replay, err := policyReplay(ctx, tx, owner, p)
			if err != nil || replay {
				return err
			}
		}
		if current.Revision != p.Revision {
			return contract.ErrConflict
		}
		var policyID, policyOwner string
		err = tx.QueryRow(ctx, `
			INSERT INTO ai_policies (binding_id, generation, owner_id, revision)
			VALUES ($1, $2, $3, 1)
			ON CONFLICT (binding_id) DO UPDATE SET revision = ai_policies.revision + 1, updated_at = now()
			WHERE ai_policies.generation = $2 AND ai_policies.revision = $4
			RETURNING id::text, owner_id`, p.BindingID, p.Generation, owner, p.Revision).Scan(&policyID, &policyOwner)
		if errors.Is(err, pgx.ErrNoRows) {
			return contract.ErrConflict
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "DELETE FROM ai_export_grants WHERE policy_id=$1", policyID); err != nil {
			return err
		}
		for _, g := range p.Grants {
			// Connection mutations take the same AI writer lock. Never grant
			// the next revision before its destination has been selected.
			if !validConnectionID(g.RouteID) {
				return contract.ErrConflict
			}
			var live bool
			err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1"+liveConnections+
				" AND c.id=$1 AND c.revision=$2 AND k.connection_id IS NOT NULL)", g.RouteID, g.RouteRev).Scan(&live)
			if err != nil {
				return err
			}
			if !live {
				return contract.ErrConflict
			}
			var expires time.Time
			for _, r := range g.Rules {
				if r.Effect == "allow" && (expires.IsZero() || r.ExpiresAt.Before(expires)) {
					expires = r.ExpiresAt
				}
			}
			ciphertext, version, err := keys.sealGrant(policyOwner, p.BindingID, p.Generation, p.Revision+1, g, nil)
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `
				INSERT INTO ai_export_grants (id, policy_id, generation, route_id, route_revision, ciphertext, key_version, expires_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, g.ID, policyID, p.Generation, g.RouteID, g.RouteRev, ciphertext, version, expires)
			if err != nil {
				return err
			}
		}
		return nil
	})
	if isPgError(err, pgUniqueViolation) {
		return contract.ErrConflict
	}
	return err
}
