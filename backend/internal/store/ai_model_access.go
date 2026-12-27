package store

import (
	"context"
	"errors"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

// Hidden, missing and stale destinations must not become an existence oracle.
// Preserve operational failures so they can never be interpreted as an opt-out.
func modelAccessError(err error) error {
	switch {
	case errors.Is(err, pgx.ErrNoRows), errors.Is(err, contract.ErrConnectionNotFound),
		errors.Is(err, contract.ErrInvalidConnection), errors.Is(err, contract.ErrConflict):
		return contract.ErrDispatchDenied
	}
	return err
}

func validModelChoice(a contract.ModelAccess) bool {
	if !validConnectionID(a.RouteID) || a.RouteRev < 1 || !validJobText(a.Model) ||
		(a.Billing != contract.SharedCredential && a.Billing != contract.PersonalKey) ||
		(a.DataScope != contract.ModelChat && a.DataScope != contract.ModelSummaries) || len(a.Audience) > 128 {
		return false
	}
	for n, id := range a.Audience {
		if !validJobText(id) || slices.Contains(a.Audience[:n], id) {
			return false
		}
	}
	return a.ID == "" && a.Revision == 0 || validConnectionID(a.ID) && a.Revision > 0
}

// Model writes use the same lock order as policy replacement and credential
// rotation. Serialize the first selection with registration deletion, too.
func (s *AIStore) modelWrite(ctx context.Context, cluster string, f func(pgx.Tx, contract.PolicySet) error) error {
	return pgx.BeginFunc(ctx, s.db.Pool, func(tx pgx.Tx) error {
		if _, err := s.lockGrantKeys(ctx, tx); err != nil {
			return err
		}
		p, err := s.registration(ctx, tx, cluster, true)
		if err != nil {
			return modelAccessError(err)
		}
		return f(tx, p)
	})
}

// SaveModelAccess edits an administrator's own template choice. Ownership,
// registration and policy references are derived from the live records.
// Changing destination or model requires a new choice and explicit selection.
func (s *AIStore) SaveModelAccess(ctx context.Context, u *auth.User, cluster string, a contract.ModelAccess) (contract.ModelAccess, error) {
	return s.saveModelAccess(ctx, u, cluster, a, false)
}

// SaveModelChoice is the interactive path. Refuse governed destinations and
// duplicate creates under the same lock as a policy or audience change.
func (s *AIStore) SaveModelChoice(ctx context.Context, u *auth.User, cluster string, a contract.ModelAccess) (contract.ModelAccess, error) {
	return s.saveModelAccess(ctx, u, cluster, a, true)
}

func (s *AIStore) saveModelAccess(ctx context.Context, u *auth.User, cluster string, a contract.ModelAccess, interactive bool) (contract.ModelAccess, error) {
	// An unresolved personal-key choice has a template but no payer route.
	if a.ID != "" && a.RouteID == "" && a.RouteRev == 0 {
		a.RouteID, a.RouteRev = a.TemplateID, a.TemplateRev
	}
	if u == nil || u.Scope != "" || !auth.IsAdmin(u) || !validJobText(u.ID) || !validModelChoice(a) {
		return contract.ModelAccess{}, contract.ErrDispatchDenied
	}
	var saved contract.ModelAccess
	err := s.modelWrite(ctx, cluster, func(tx pgx.Tx, p contract.PolicySet) error {
		c, err := loadConnection(ctx, tx, u.ID, a.RouteID, a.RouteRev, nil)
		if err != nil {
			return modelAccessError(err)
		}
		if !c.Shared || c.OwnerID != u.ID || a.Billing == contract.SharedCredential && !c.HasCredential || a.Billing == contract.PersonalKey && !c.AllowPersonal {
			return contract.ErrDispatchDenied
		}
		audience := a.Audience
		if audience == nil {
			audience = []string{}
		}
		if interactive && a.ID == "" {
			var exists bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM ai_model_access WHERE binding_id=$1 AND generation=$2 AND route_id=$3 AND route_revision=$4 AND model=$5)`, p.BindingID, p.Generation, c.ID, c.Revision, a.Model).Scan(&exists); err != nil {
				return err
			}
			if exists {
				return contract.ErrConflict
			}
		}
		if a.ID == "" {
			err = tx.QueryRow(ctx, `INSERT INTO ai_model_access
   (owner_id,binding_id,generation,route_id,route_revision,model,audience,billing,data_scope)
   VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) RETURNING id::text`,
				u.ID, p.BindingID, p.Generation, c.ID, c.Revision, a.Model, audience, a.Billing, a.DataScope).Scan(&a.ID)
			if err != nil {
				return err
			}
		} else {
			tag, err := tx.Exec(ctx, `UPDATE ai_model_access SET revision=revision+1,audience=$1,billing=$2,data_scope=$3
   WHERE id=$4 AND revision=$5 AND owner_id=$6 AND binding_id=$7 AND generation=$8
   AND route_id=$9 AND route_revision=$10 AND model=$11`, audience, a.Billing, a.DataScope, a.ID, a.Revision, u.ID, p.BindingID, p.Generation, c.ID, c.Revision, a.Model)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return contract.ErrConflict
			}
		}
		if p.Revision == 0 {
			if err := initializeModelPolicy(ctx, tx, p, u.ID); err != nil {
				return err
			}
		}
		saved, err = loadModelChoice(ctx, tx, u.ID, p, a.ID)
		if err == nil && interactive && saved.Governed {
			return contract.ErrDispatchDenied
		}
		return err
	})
	if err != nil {
		return contract.ModelAccess{}, err
	}
	return saved, nil
}

// loadModelChoice returns the pinned template, never a credential. Every
// consumer must still resolve the requested billing mode. Policy and budget
// markers only narrow future authorization; they never confer permission.
// Follow historical routes and origins in both directions. UNION visits each
// once, even when multiple clones share a gateway or move back to it.
// A personal key can link providers only for its owner paying with a personal key.
func loadModelChoice(ctx context.Context, tx pgx.Tx, actor string, p contract.PolicySet, id string) (contract.ModelAccess, error) {
	if !validConnectionID(id) {
		return contract.ModelAccess{}, contract.ErrDispatchDenied
	}
	var a contract.ModelAccess
	err := tx.QueryRow(ctx, `SELECT a.id::text,a.revision,a.owner_id,a.generation,a.route_id::text,
 a.route_revision,a.model,a.audience,a.billing,a.data_scope,p.id::text,p.revision,
 restrictions.governed,restrictions.budget_required
 FROM ai_model_access a
 JOIN ai_policies p ON p.binding_id=a.binding_id AND p.generation=a.generation
 JOIN ai_connections c ON c.id=a.route_id AND c.revision=a.route_revision AND c.owner_id=a.owner_id
 CROSS JOIN LATERAL (
    WITH RECURSIVE lineage(route_id,origin) AS (
       VALUES (c.id,NULL::text),(NULL::uuid,ai_model_origin(c.endpoint))
       UNION
       SELECT step.* FROM lineage l CROSS JOIN LATERAL (
          SELECT NULL::uuid,origin FROM ai_model_origins WHERE route_id=l.route_id
          UNION ALL
          SELECT o.route_id,NULL::text FROM ai_model_origins o
          JOIN ai_connections r ON r.id=o.route_id
          WHERE o.origin=l.origin AND (r.shared OR (a.billing='personal_key' AND r.owner_id=$4))
       ) step
    )
    SELECT EXISTS(SELECT FROM ai_model_governance g WHERE
       (g.kind='registration' AND g.ref=$5) OR
       (g.kind='route' AND g.ref IN (SELECT route_id::text FROM lineage)) OR
       (g.kind='origin' AND g.ref IN (SELECT origin FROM lineage))) AS governed,
    EXISTS(SELECT FROM ai_budgets b WHERE (b.binding_id='' OR b.binding_id=a.binding_id::text)
       AND (b.actor_id='' OR b.actor_id=$4) AND (b.model='' OR b.model=a.model)
       AND (b.route_id='' OR b.route_id IN (SELECT route_id::text FROM lineage))) AS budget_required
 ) restrictions
 WHERE a.id=$1 AND a.binding_id=$2 AND a.generation=$3 AND c.shared AND NOT c.revoked
 AND (a.owner_id=$4 OR $4=ANY(a.audience))
 AND ((a.billing='personal_key' AND c.allow_personal) OR
      (a.billing='shared_credential' AND EXISTS(SELECT FROM ai_credentials k
         WHERE k.connection_id=c.id AND k.connection_revision=c.revision)))`,
		id, p.BindingID, p.Generation, actor, p.ClusterID).Scan(&a.ID, &a.Revision, &a.OwnerID, &a.Generation,
		&a.TemplateID, &a.TemplateRev, &a.Model, &a.Audience, &a.Billing, &a.DataScope, &a.PolicyID, &a.PolicyRev, &a.Governed, &a.BudgetRequired)
	if err != nil {
		return contract.ModelAccess{}, modelAccessError(err)
	}
	a.ClusterID, a.BindingID = p.ClusterID, p.BindingID
	if a.Billing == contract.SharedCredential {
		a.RouteID, a.RouteRev = a.TemplateID, a.TemplateRev
	}
	if a.OwnerID != actor {
		a.Audience = nil
	}
	return a, nil
}

func readDefault(ctx context.Context, tx pgx.Tx, actor, binding string) (contract.ModelDefault, error) {
	var d contract.ModelDefault
	err := tx.QueryRow(ctx, `SELECT revision,access_id::text,access_revision,
 COALESCE(personal_id::text,''),COALESCE(personal_revision,0)
 FROM ai_model_defaults WHERE binding_id=$1 AND actor_id=$2`, binding, actor).
		Scan(&d.Revision, &d.AccessID, &d.AccessRev, &d.RouteID, &d.RouteRev)
	if errors.Is(err, pgx.ErrNoRows) {
		return contract.ModelDefault{}, nil
	}
	return d, err
}

func modelDefaultTx(ctx context.Context, tx pgx.Tx, actor string, p contract.PolicySet, d contract.ModelDefault) (contract.ModelAccess, error) {
	a, err := loadModelChoice(ctx, tx, actor, p, d.AccessID)
	if err != nil {
		return contract.ModelAccess{}, err
	}
	if a.Governed {
		return contract.ModelAccess{}, contract.ErrDispatchDenied
	}
	if d.AccessRev != a.Revision {
		return contract.ModelAccess{}, contract.ErrConflict
	}
	if a.Billing == contract.PersonalKey {
		if err := personalModelRoute(ctx, tx, actor, a, d); err != nil {
			return contract.ModelAccess{}, err
		}
		a.RouteID, a.RouteRev = d.RouteID, d.RouteRev
	} else if d.RouteID != "" || d.RouteRev != 0 {
		return contract.ModelAccess{}, contract.ErrDispatchDenied
	}
	current, err := readDefault(ctx, tx, actor, p.BindingID)
	if err != nil {
		return contract.ModelAccess{}, err
	}
	if current.Revision != d.Revision {
		return contract.ModelAccess{}, contract.ErrConflict
	}
	return a, nil
}

// ModelCandidate authorizes a proposed payer without switching defaults.
// Recheck this snapshot around metadata I/O, never hold locks across it.
func (s *AIStore) ModelCandidate(ctx context.Context, actor, cluster string, d contract.ModelDefault) (contract.ModelAccess, contract.ModelSnapshot, error) {
	var a contract.ModelAccess
	var m contract.ModelSnapshot
	err := pgx.BeginTxFunc(ctx, s.db.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		p, err := s.registration(ctx, tx, cluster, false)
		if err != nil {
			return modelAccessError(err)
		}
		a, err = modelDefaultTx(ctx, tx, actor, p, d)
		if err != nil {
			return err
		}
		m, err = accessSnapshot(ctx, tx, a)
		return err
	})
	if err != nil {
		return contract.ModelAccess{}, contract.ModelSnapshot{}, err
	}
	return a, m, nil
}

// SetDefaultModel never edits the access record. A trusted actor selects a
// specific access revision and, only for personal billing, a pinned child.
func (s *AIStore) SetDefaultModel(ctx context.Context, actor, cluster string, d contract.ModelDefault) (contract.ModelDefault, error) {
	if !validJobText(actor) || d.AccessRev <= 0 || d.Revision < 0 {
		return contract.ModelDefault{}, contract.ErrDispatchDenied
	}
	err := s.modelWrite(ctx, cluster, func(tx pgx.Tx, p contract.PolicySet) error {
		if _, err := modelDefaultTx(ctx, tx, actor, p, d); err != nil {
			return err
		}
		d.Revision++
		_, err := tx.Exec(ctx, `INSERT INTO ai_model_defaults
    (binding_id,actor_id,revision,access_id,access_revision,personal_id,personal_revision)
    VALUES($1,$2,$3,$4,$5,NULLIF($6,'')::uuid,NULLIF($7::bigint,0))
    ON CONFLICT (binding_id,actor_id) DO UPDATE SET revision=excluded.revision,
      access_id=excluded.access_id,access_revision=excluded.access_revision,
      personal_id=excluded.personal_id,personal_revision=excluded.personal_revision`,
			p.BindingID, actor, d.Revision, d.AccessID, d.AccessRev, d.RouteID, d.RouteRev)
		return err
	})
	if err != nil {
		return contract.ModelDefault{}, err
	}
	return d, nil
}

// Resolve from one snapshot. Callers must recheck again at the transfer gate.
func (s *AIStore) resolveModel(ctx context.Context, actor, cluster, id string, useDefault bool) (contract.ModelAccess, int64, error) {
	if !validJobText(actor) {
		return contract.ModelAccess{}, 0, contract.ErrDispatchDenied
	}
	var a contract.ModelAccess
	var revision int64
	err := pgx.BeginTxFunc(ctx, s.db.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var err error
		a, revision, err = s.resolveModelTx(ctx, tx, actor, cluster, id, useDefault)
		return err
	})
	if err != nil {
		return contract.ModelAccess{}, revision, err
	}
	return a, revision, nil
}

func (s *AIStore) resolveModelTx(ctx context.Context, tx pgx.Tx, actor, cluster, id string, useDefault bool) (contract.ModelAccess, int64, error) {
	p, err := s.registration(ctx, tx, cluster, false)
	if err != nil {
		return contract.ModelAccess{}, 0, modelAccessError(err)
	}
	d, err := readDefault(ctx, tx, actor, p.BindingID)
	if err != nil {
		return contract.ModelAccess{}, 0, err
	}
	var revision int64
	if useDefault {
		id, revision = d.AccessID, d.Revision
	}
	a, err := loadModelChoice(ctx, tx, actor, p, id)
	if err != nil {
		return contract.ModelAccess{}, revision, err
	}
	if (useDefault || a.Billing == contract.PersonalKey) && (d.AccessID != a.ID || d.AccessRev != a.Revision) {
		return contract.ModelAccess{}, revision, contract.ErrDispatchDenied
	}
	if a.Billing == contract.PersonalKey {
		if err := personalModelRoute(ctx, tx, actor, a, d); err != nil {
			return contract.ModelAccess{}, revision, err
		}
		a.RouteID, a.RouteRev = d.RouteID, d.RouteRev
	}
	return a, revision, nil
}

// ModelForAccess reads observations only for the effective payer's current
// credential. A missing report leaves all capabilities unknown.
func (s *AIStore) ModelForAccess(ctx context.Context, scope contract.Scope) (contract.ModelSnapshot, error) {
	if !validJobText(scope.ActorID) || scope.AssignmentID != "" || !validConnectionID(scope.AccessID) || scope.AccessRev < 1 {
		return contract.ModelSnapshot{}, contract.ErrDispatchDenied
	}
	var m contract.ModelSnapshot
	err := pgx.BeginTxFunc(ctx, s.db.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		a, _, err := s.resolveModelTx(ctx, tx, scope.ActorID, scope.ClusterID, scope.AccessID, false)
		if err != nil {
			return err
		}
		if a.Revision != scope.AccessRev || a.BindingID != scope.BindingID || a.Generation != scope.Generation ||
			a.PolicyRev != scope.PolicyRev || a.RouteID != scope.RouteID || a.RouteRev != scope.RouteRev || a.Model != scope.Model {
			return contract.ErrDispatchDenied
		}
		m, err = accessSnapshot(ctx, tx, a)
		return err
	})
	if err != nil {
		return contract.ModelSnapshot{}, err
	}
	return m, nil
}

func (s *AIStore) ModelAccess(ctx context.Context, actor, cluster, id string) (contract.ModelAccess, error) {
	a, _, err := s.resolveModel(ctx, actor, cluster, id, false)
	return a, err
}

// DefaultModel returns only the actor's default revision on denial, so a
// stale choice can be replaced without disclosing a revoked destination.
func (s *AIStore) DefaultModel(ctx context.Context, actor, cluster string) (contract.ModelAccess, int64, error) {
	return s.resolveModel(ctx, actor, cluster, "", true)
}

func accessSnapshot(ctx context.Context, tx pgx.Tx, a contract.ModelAccess) (contract.ModelSnapshot, error) {
	m := contract.ModelSnapshot{RouteID: a.RouteID, RouteRev: a.RouteRev, Model: a.Model}
	err := tx.QueryRow(ctx, `SELECT observed_at,streaming,tools,structured_output,usage_support,context_limit
			FROM ai_models WHERE connection_id=$1 AND connection_revision=$2 AND model=$3`, a.RouteID, a.RouteRev, a.Model).
		Scan(&m.ObservedAt, &m.Streaming, &m.Tools, &m.StructuredOutput, &m.UsageSupport, &m.ContextLimit)
	if errors.Is(err, pgx.ErrNoRows) {
		return m, nil
	}
	m.ObservedAt = m.ObservedAt.UTC()
	return m, err
}

// ListModelChoices uses one snapshot for eligibility and the default revision.
// A revoked choice contributes only its default revision. Personal templates
// are discoverable before a key is supplied, but never imply a payer.
func (s *AIStore) ListModelChoices(ctx context.Context, actor, cluster string) ([]contract.ModelAccess, contract.ModelDefault, bool, error) {
	var choices []contract.ModelAccess
	var d contract.ModelDefault
	var governed bool
	err := pgx.BeginTxFunc(ctx, s.db.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		p, err := s.registration(ctx, tx, cluster, false)
		if err != nil {
			return modelAccessError(err)
		}
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM ai_model_governance WHERE kind='registration' AND ref=$1)`, cluster).Scan(&governed); err != nil {
			return err
		}
		if governed {
			return nil
		}
		d, err = readDefault(ctx, tx, actor, p.BindingID)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT a.id::text FROM ai_model_access a JOIN ai_connections c ON c.id=a.route_id AND c.revision=a.route_revision
   WHERE a.binding_id=$1 AND a.generation=$2 AND NOT c.revoked AND (a.owner_id=$3 OR $3=ANY(a.audience))
   ORDER BY a.model,a.id`, p.BindingID, p.Generation, actor)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		visible := contract.ModelDefault{Revision: d.Revision}
		for _, id := range ids {
			a, err := loadModelChoice(ctx, tx, actor, p, id)
			if errors.Is(err, contract.ErrDispatchDenied) {
				continue
			}
			if err != nil {
				return err
			}
			if a.Governed {
				continue
			}
			if id == d.AccessID && a.Revision == d.AccessRev {
				if a.Billing == contract.PersonalKey {
					err = personalModelRoute(ctx, tx, actor, a, d)
					if err != nil && !errors.Is(err, contract.ErrDispatchDenied) {
						return err
					}
				}
				if err == nil {
					visible.AccessID, visible.AccessRev = id, a.Revision
				}
			}
			choices = append(choices, a)
		}
		d = visible
		return nil
	})
	if err != nil {
		return nil, contract.ModelDefault{}, false, err
	}
	return choices, d, governed, nil
}
