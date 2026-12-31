package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// Keep the session ID inside the encrypted job. JSON separates the four IDs
// unambiguously even if they contain separators.
func consentKey(q contract.Scope) []byte {
	raw, _ := json.Marshal([4]string{q.ActorID, q.SessionID, q.ClusterID, q.InvestigationID})
	key := sha256.Sum256(raw)
	return key[:]
}

func matchConsent(c, want contract.Consent) bool {
	return c.ID == want.ID && c.JobID == want.JobID && c.GrantID == want.GrantID && c.Digest == want.Digest &&
		c.Purpose == want.Purpose && c.Automatic == want.Automatic && c.Strict == want.Strict && contract.SameScope(c.Scope, want.Scope)
}

func consentPool(purpose string) string {
	if purpose == "monitor" {
		return "background"
	}
	return "interactive"
}

// Resolve the effective payer and access revision from this transaction.
// A governance marker, even an empty explicit policy, requires the grant
// path. A budget marker only affects admission, never confers authority.
func (s *AIStore) checkModelAccess(ctx context.Context, tx pgx.Tx, q contract.Scope) (contract.ModelAccess, error) {
	if !q.ModelRead() || !validBudgetID(q.AgentPin) || !validBudgetID(q.InvestigationID) ||
		!contract.ValidBudgetScope(q, time.Now()) || q.Since.IsZero() || !q.Until.Equal(q.ExpiresAt) {
		return contract.ModelAccess{}, contract.ErrDispatchDenied
	}
	a, _, err := s.resolveModelTx(ctx, tx, q.ActorID, q.ClusterID, q.AccessID, false)
	if err != nil {
		return contract.ModelAccess{}, err
	}
	if !a.MatchesRead(q) {
		return contract.ModelAccess{}, contract.ErrDispatchDenied
	}
	key, hash := agentRunKey(q)
	tag, err := tx.Exec(ctx, `SELECT 1 FROM ai_agent_runs r
		JOIN ai_agents ag ON ag.id=r.agent_id
		JOIN ai_agent_revisions v ON v.agent_id=r.agent_id AND v.revision=r.revision
		WHERE r.run_key=$1 AND r.scope_hash=$2 AND r.pin=$3 AND r.agent_id=$4 AND r.revision=$5
		AND r.max_level=1 AND r.deadline>clock_timestamp() AND v.state='published'
		AND ag.active>=r.revision AND v.disable_epoch=ag.disable_epoch
		AND NOT EXISTS(SELECT FROM ai_export_grants WHERE policy_id=$6)`,
		key, hash, q.AgentPin, q.AgentID, q.AgentRev, a.PolicyID)
	if err != nil {
		return contract.ModelAccess{}, err
	}
	if tag.RowsAffected() != 1 {
		return contract.ModelAccess{}, contract.ErrDispatchDenied
	}
	return a, nil
}

func (s *AIStore) checkConsentAuthority(ctx context.Context, tx pgx.Tx, c contract.Consent) error {
	if c.ModelRead() {
		_, err := s.checkModelAccess(ctx, tx, c.Scope)
		return err
	}
	return s.checkConsentGrant(ctx, tx, c)
}

// Recheck registration, policy, route revision and credential. The dispatcher
// separately evaluates encrypted rules, agent and source permissions.
func (s *AIStore) checkConsentGrant(ctx context.Context, tx pgx.Tx, c contract.Consent) error {
	if !c.GrantBacked() {
		return contract.ErrDispatchDenied
	}
	q := c.Scope
	p, err := s.registration(ctx, tx, q.ClusterID, false)
	if errors.Is(err, pgx.ErrNoRows) {
		return contract.ErrDispatchDenied
	}
	if err != nil {
		return err
	}
	if p.BindingID != q.BindingID || p.Generation != q.Generation {
		return contract.ErrDispatchDenied
	}
	if p.Revision != q.PolicyRev {
		return contract.ErrConsentRequired
	}
	if c.Purpose == "monitor" {
		// Recheck the authoritative approval and revision even during a
		// stalled transfer. A disabled or replaced monitor cannot resume.
		tag, err := tx.Exec(ctx, `SELECT 1 FROM ai_monitor_runs r JOIN ai_monitors m ON m.id=r.monitor_id
		    WHERE r.job_id=$1 AND r.revision=m.revision AND m.state='active' AND m.owner_id=$2
		    AND m.cluster_id=$3 AND r.ciphertext IS NOT NULL AND (NOT r.held OR r.approved)`,
			c.JobID, q.ActorID, q.ClusterID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return contract.ErrDispatchDenied
		}
	}
	var live bool
	err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM ai_export_grants g JOIN ai_policies p ON g.policy_id=p.id
	    WHERE p.binding_id=$1 AND p.generation=$2 AND p.revision=$3 AND g.id=$4 AND g.route_id=$5
	    AND g.route_revision=$6 AND g.expires_at>clock_timestamp())
	    AND EXISTS(SELECT 1`+liveConnections+` AND c.id=$5::text::uuid AND c.revision=$6 AND (c.shared OR (c.owner_id=$7 AND NOT $8::boolean))
	    AND k.connection_id IS NOT NULL)`, q.BindingID, q.Generation, q.PolicyRev, c.GrantID, q.RouteID, q.RouteRev, q.ActorID, c.Purpose == "monitor").Scan(&live)
	if err != nil {
		return err
	}
	if !live {
		return contract.ErrDispatchDenied
	}
	return nil
}

// SaveConsent references one immutable job in its purpose's pool. Rewrapping that job
// rotates the only encrypted copy without changing the scope fingerprint.
func (s *AIStore) SaveConsent(ctx context.Context, c contract.Consent) error {
	q := c.Scope
	if !(c.ModelRead() || c.GrantBacked() && validBudgetID(c.GrantID)) || c.Automatic && c.Purpose != "investigation" ||
		!validBudgetID(c.ID) || !validBudgetID(c.JobID) ||
		!validJobText(q.InvestigationID) || c.Digest == ([32]byte{}) || q.MaxBytes <= 0 || c.ExpiresAt.After(q.ExpiresAt) {
		return contract.ErrDispatchDenied
	}
	switch c.Purpose {
	case "probe", "investigation":
	case "monitor":
		if !c.Strict || c.ID != c.JobID {
			return contract.ErrDispatchDenied
		}
	default:
		return contract.ErrDispatchDenied
	}
	pool := consentPool(c.Purpose)
	return s.queueTx(ctx, func(tx pgx.Tx) error {
		var ciphertext []byte
		var version int
		var deadline time.Time
		err := tx.QueryRow(ctx, `SELECT deadline,ciphertext,key_version FROM ai_jobs
		    WHERE id=$1 AND owner_id=$2 AND pool=$3 AND status IN ('queued','waiting','running')
		    AND operation_id IS NULL AND deadline>clock_timestamp() AND (`+liveWait+`) FOR UPDATE`, c.JobID, q.ActorID, pool).Scan(&deadline, &ciphertext, &version)
		if errors.Is(err, pgx.ErrNoRows) {
			return contract.ErrDispatchDenied
		}
		if err != nil {
			return err
		}
		j, err := s.decodeJob(q.ActorID, c.JobID, pool, deadline, ciphertext, version)
		if err != nil {
			return err
		}
		if !contract.SameScope(j.Scope, q) {
			return contract.ErrDispatchDenied
		}
		if err = s.checkConsentAuthority(ctx, tx, c); err != nil {
			return err
		}
		raw, err := json.Marshal(j.Scope)
		if err != nil {
			return err
		}
		hash := sha256.Sum256(raw)
		tag, err := tx.Exec(ctx, `INSERT INTO ai_consents
		    (id,job_id,grant_id,policy_revision,purpose,strict,digest,scope_hash,stop_key,expires_at,automatic,access_id)
		    SELECT $1,$2,NULLIF($3,'')::uuid,$4,$5,$6,$7,$8,$9,$10::timestamptz,$11,NULLIF($12,'')::uuid
		    WHERE $10>clock_timestamp() AND $10<=clock_timestamp()+interval '15 minutes'
		    AND NOT EXISTS(SELECT FROM ai_consent_stops WHERE stop_key=$9)
		    ON CONFLICT (id) DO NOTHING`, c.ID, c.JobID, c.GrantID, q.PolicyRev, c.Purpose, c.Strict, c.Digest[:], hash[:], consentKey(q), c.ExpiresAt, c.Automatic, q.AccessID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 1 {
			if c.Purpose == "monitor" {
				// The active worker owns the lease. Only a reviewed held
				// run may be woken by the separate monitor approval path.
				return nil
			}
			// The job lock orders this against Finish(waiting) and claim.
			// Remember only a fresh approval. A replay must never wake the
			// job twice or cause a loop when the backend has no next step.
			tag, err = tx.Exec(ctx, `UPDATE ai_jobs SET consent_wake=$2
				WHERE id=$1 AND attempt_id IS NULL AND (`+liveWait+`)`, c.JobID, c.ID)
			if err == nil && tag.RowsAffected() != 1 {
				// Roll back the new approval. The caller may retry the same
				// operation after the in-flight attempt has settled.
				return contract.ErrConflict
			}
			return err
		}
		// A matching duplicate keeps the original expiry. Never revive a
		// stopped or expired approval or silently accept a changed request.
		saved, err := s.loadConsent(ctx, tx, q.ActorID, c.ID)
		if err != nil {
			return err
		}
		if !matchConsent(saved, c) {
			return contract.ErrConflict
		}
		return nil
	})
}

func (s *AIStore) LoadConsent(ctx context.Context, actor, id string) (contract.Consent, error) {
	return s.loadConsent(ctx, s.db.Pool, actor, id)
}

func (s *AIStore) loadConsent(ctx context.Context, db connectionReader, actor, id string) (contract.Consent, error) {
	var c contract.Consent
	if !validBudgetID(id) || !validJobText(actor) {
		return c, contract.ErrConsentRequired
	}
	var ciphertext, hash, key, digest []byte
	var version int
	var deadline time.Time
	var revision int64
	var accessID string
	err := db.QueryRow(ctx, `SELECT c.job_id::text,coalesce(c.grant_id::text,''),coalesce(c.access_id::text,''),
	    c.policy_revision,c.purpose,c.strict,c.automatic,c.digest,c.expires_at,c.scope_hash,c.stop_key,
	    j.deadline,j.ciphertext,j.key_version FROM ai_consents c JOIN ai_jobs j ON j.id=c.job_id
	    WHERE c.id=$1 AND j.owner_id=$2 AND j.pool=CASE WHEN c.purpose='monitor' THEN 'background' ELSE 'interactive' END AND c.expires_at>clock_timestamp()
	    AND j.status IN ('queued','waiting','running') AND j.deadline>clock_timestamp() AND j.operation_id IS NULL AND (`+liveWait+`)
	    AND NOT EXISTS(SELECT FROM ai_consent_stops WHERE stop_key=c.stop_key)`, id, actor).
		Scan(&c.JobID, &c.GrantID, &accessID, &revision, &c.Purpose, &c.Strict, &c.Automatic, &digest,
			&c.ExpiresAt, &hash, &key, &deadline, &ciphertext, &version)
	if errors.Is(err, pgx.ErrNoRows) {
		return contract.Consent{}, contract.ErrConsentRequired
	}
	if err != nil {
		return contract.Consent{}, err
	}
	j, err := s.decodeJob(actor, c.JobID, consentPool(c.Purpose), deadline, ciphertext, version)
	if err != nil {
		return contract.Consent{}, err
	}
	raw, err := json.Marshal(j.Scope)
	sum := sha256.Sum256(raw)
	if err != nil || !bytes.Equal(hash, sum[:]) || !bytes.Equal(key, consentKey(j.Scope)) || j.Scope.PolicyRev != revision {
		return contract.Consent{}, errAIRecord
	}
	c.ID = id
	c.ExpiresAt = c.ExpiresAt.UTC()
	c.Scope = j.Scope
	if accessID != j.Scope.AccessID || !(c.ModelRead() || c.GrantBacked() && validBudgetID(c.GrantID)) {
		return contract.Consent{}, contract.ErrDispatchDenied
	}
	c.Scope.Groups = nil
	copy(c.Digest[:], digest)
	return c, nil
}

// Serialize Stop with admission for this investigation without holding the
// installation-wide queue lock while Stop authenticates encrypted jobs.
func lockConsentScope(ctx context.Context, tx pgx.Tx, key []byte) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('kubecenter.ai_consent'), hashtext(encode($1::bytea,'hex')))`, key)
	return err
}

// Stop can precede the first approval. Search only this owner's active jobs,
// bounded by queue capacity. Never create records for unknown investigations.
func (s *AIStore) StopConsent(ctx context.Context, actor, session, cluster, investigation, operationID string) error {
	if !validJobText(actor) || !validJobText(session) || !validJobText(cluster) || !validJobText(investigation) || !validBudgetID(operationID) {
		return contract.ErrDispatchDenied
	}
	key := consentKey(contract.Scope{ActorID: actor, SessionID: session, ClusterID: cluster, InvestigationID: investigation})
	return s.queueTx(ctx, func(tx pgx.Tx) error {
		if err := lockConsentScope(ctx, tx, key); err != nil {
			return err
		}
		// Keep exactly one receipt per stopped target, even after the job
		// becomes terminal. A changed operation or target is a conflict.
		const receipt = `SELECT operation_id=$1 AND stop_key=$2 FROM ai_consent_stops
			WHERE operation_id=$1 OR stop_key=$2`
		var same bool
		err := tx.QueryRow(ctx, receipt, operationID, key).Scan(&same)
		if err == nil && !same {
			return contract.ErrConflict
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT id::text,deadline,ciphertext,key_version FROM ai_jobs WHERE owner_id=$1 AND pool='interactive'
		    AND status IN ('queued','waiting','running') AND deadline>clock_timestamp()`, actor)
		if err != nil {
			return err
		}
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var id string
			var deadline time.Time
			var ciphertext []byte
			var version int
			if err := rows.Scan(&id, &deadline, &ciphertext, &version); err != nil {
				return err
			}
			j, err := s.decodeJob(actor, id, "interactive", deadline, ciphertext, version)
			if err != nil {
				return err
			}
			if bytes.Equal(key, consentKey(j.Scope)) {
				ids = append(ids, id)
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(ids) == 0 {
			return contract.ErrDispatchDenied
		}
		// Lock even in-flight rows. Either EndDispatch has already released
		// its marker, or it will see our receipt after acquiring the lock.
		if _, err := tx.Exec(ctx, `SELECT id FROM ai_jobs WHERE id=ANY($1::uuid[]) ORDER BY id FOR UPDATE`, ids); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO ai_consent_stops(job_id,stop_key,operation_id)
			VALUES($1,$2,$3) ON CONFLICT DO NOTHING`, ids[0], key, operationID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			// A concurrent Stop for another target used the same operation.
			return contract.ErrConflict
		}
		_, err = tx.Exec(ctx, `UPDATE ai_jobs SET status='canceled',worker_id=NULL,lease_until=NULL,consent_wake=NULL
			WHERE id=ANY($1::uuid[]) AND status IN ('queued','waiting','running')
			AND attempt_id IS NULL AND operation_id IS NULL`, ids)
		return err
	})
}

func dispatchAudit(ctx context.Context, tx pgx.Tx, a contract.DispatchAttempt, actual contract.Usage, outcome string) error {
	q := a.Consent.Scope
	e := contract.AuditEntry{AttemptID: a.AttemptID, OperationID: a.Consent.ID, ActorID: q.ActorID, ApproverID: q.ActorID, ClusterID: q.ClusterID,
		BindingID: q.BindingID, Action: "dispatch", AgentID: q.AgentID, AgentRev: q.AgentRev, RouteID: q.RouteID, RouteRev: q.RouteRev,
		Model: q.Model, PolicyRev: q.PolicyRev, Phase: "attempt", Verdict: "allow"}
	if a.Consent.Automatic {
		e.ApproverID = ""
	}
	if a.Consent.Purpose == "monitor" {
		// Strict monitor consent is single-use even for unattended jobs.
		// Only a reviewed hold has a human approver. Use the run and job
		// owner so an edit or reassignment cannot change the outcome audit.
		e.OperationID = a.Consent.JobID
		if err := tx.QueryRow(ctx, `SELECT CASE WHEN r.approved THEN j.owner_id ELSE '' END
			FROM ai_monitor_runs r JOIN ai_jobs j ON j.id=r.job_id WHERE r.job_id=$1`,
			e.OperationID).Scan(&e.ApproverID); err != nil {
			return err
		}
	}
	if outcome != "" {
		e.Phase = "outcome"
		e.Outcome = outcome
		e.InputTokens = actual.InputTokens
		e.OutputTokens = actual.OutputTokens
		if outcome == "denied" {
			e.Verdict = "deny"
		}
	}
	return recordAudit(ctx, tx, e)
}

// The job lock serializes admission across every approval for that job.
// Count the maximum of unsettled attempts, even across strict reapprovals.
// Only a successful first transfer can unlock default follow-ups.
func (s *AIStore) BeginDispatch(ctx context.Context, l contract.Lease, a contract.DispatchAttempt) error {
	c := a.Consent
	q := c.Scope
	if !validBudgetID(a.AttemptID) || a.Digest == ([32]byte{}) || l.JobID != c.JobID {
		return contract.ErrDispatchDenied
	}
	if !a.Maximum.ValidMaximum() {
		return contract.ErrInvalidUsage
	}
	return s.queueTx(ctx, func(tx pgx.Tx) error {
		if err := lockLease(ctx, tx, l); err != nil {
			return err
		}
		saved, err := s.loadConsent(ctx, tx, q.ActorID, c.ID)
		if err != nil {
			return err
		}
		if !matchConsent(saved, c) || !saved.ExpiresAt.Equal(c.ExpiresAt.Truncate(time.Microsecond)) {
			return contract.ErrConsentRequired
		}
		if err = s.checkConsentAuthority(ctx, tx, c); err != nil {
			return err
		}
		// Pinned investigations may have several jobs and generations.
		// Serialize admissions with handoff, then take a fresh READ COMMITTED
		// snapshot for the sum. The stop key is stable across agent switches.
		predicate := "c.job_id=$2"
		var envelope any = c.JobID
		pinned := c.Purpose == "investigation" && q.AgentPin != ""
		if pinned {
			key, hash := agentRunKey(q)
			tag, err := tx.Exec(ctx, `SELECT 1 FROM ai_agent_runs r
 JOIN ai_agents ag ON ag.id=r.agent_id
 JOIN ai_agent_revisions v ON v.agent_id=r.agent_id AND v.revision=r.revision
 WHERE r.run_key=$1 AND r.scope_hash=$2 AND r.pin=$3 AND r.agent_id=$4 AND r.revision=$5
 AND r.deadline>clock_timestamp() AND v.state='published' AND ag.active>=r.revision
 AND v.disable_epoch=ag.disable_epoch FOR UPDATE OF r`, key, hash, q.AgentPin, q.AgentID, q.AgentRev)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return contract.ErrDispatchDenied
			}
			predicate = "c.stop_key=$2 AND c.purpose='investigation'"
			envelope = consentKey(q)
		}
		var used, started, room bool
		err = tx.QueryRow(ctx, `SELECT count(*) FILTER(WHERE d.consent_id=$1)>0,
		    count(*) FILTER(WHERE d.consent_id=$1 AND d.outcome='success')>0,
		    coalesce(sum(coalesce(r.actual_bytes,r.max_bytes)),0)+$3::bigint<=$4::bigint
		    FROM ai_consents c JOIN ai_dispatches d ON d.consent_id=c.id JOIN ai_reservations r USING(attempt_id)
		    WHERE `+predicate, c.ID, envelope, a.Maximum.Bytes, q.MaxBytes).Scan(&used, &started, &room)
		if err != nil {
			return err
		}
		if pinned && !room {
			// The byte limit spans approvals and handoffs. A new preview
			// cannot restore capacity for this request.
			return contract.ErrBudgetExceeded
		}
		if !room || used && (c.Strict || c.Purpose == "probe") || !started && a.Digest != c.Digest {
			return contract.ErrConsentRequired
		}
		if err = dispatchAudit(ctx, tx, a, contract.Usage{}, ""); err != nil {
			return err
		}
		if err = s.reserveBudget(ctx, tx, a.AttemptID, q, a.Maximum, &c); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO ai_dispatches(attempt_id,consent_id,epoch,digest) VALUES($1,$2,$3,$4)`, a.AttemptID, c.ID, l.Epoch, a.Digest[:])
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE ai_jobs SET attempt_id=$4,consent_wake=NULL WHERE `+liveJob+`
		    AND operation_id IS NULL AND attempt_id IS NULL AND $5::timestamptz>clock_timestamp()
		    AND NOT EXISTS(SELECT FROM ai_consent_stops WHERE stop_key=$6)`, l.JobID, l.WorkerID, l.Epoch, a.AttemptID, saved.ExpiresAt, consentKey(q))
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			if err := lockLease(ctx, tx, l); err != nil {
				return err
			}
			return contract.ErrConsentRequired
		}
		// The budget lock can block behind a concurrent reservation. A
		// fresh snapshot here avoids consuming a strict approval under a
		// policy or destination superseded during that wait.
		return s.checkConsentAuthority(ctx, tx, c)
	})
}

// Match the exact attempt before checking liveness or recording an outcome.
// A stopped request still needs durable accounting, so the completion path
// can authenticate a closed consent without authorizing another transfer.
func (s *AIStore) checkAttempt(ctx context.Context, tx pgx.Tx, l contract.Lease, a contract.DispatchAttempt) (bool, error) {
	c := a.Consent
	if !(c.GrantBacked() || c.ModelRead()) || !validBudgetID(a.AttemptID) || !validBudgetID(c.ID) || l.JobID != c.JobID || !validBudgetID(l.JobID) || !a.Maximum.ValidMaximum() {
		return false, contract.ErrDispatchDenied
	}
	var live bool
	var ciphertext []byte
	var deadline time.Time
	var version int
	m := a.Maximum
	err := tx.QueryRow(ctx, `SELECT j.status='running' AND j.lease_until>clock_timestamp() AND j.deadline>clock_timestamp(),
	    j.deadline,j.ciphertext,j.key_version FROM ai_jobs j JOIN ai_dispatches d ON j.attempt_id=d.attempt_id
	    JOIN ai_consents c ON c.id=d.consent_id AND c.job_id=j.id JOIN ai_reservations r ON r.attempt_id=d.attempt_id
	    WHERE j.id=$1 AND (j.worker_id=$2 OR j.status='uncertain') AND j.epoch=$3 AND d.epoch=j.epoch AND j.owner_id=$4
	    AND d.attempt_id=$5 AND d.digest=$6 AND d.outcome IS NULL AND c.id=$7 AND c.digest=$8
	    AND coalesce(c.grant_id::text,'')=$9 AND coalesce(c.access_id::text,'')=$20
	    AND c.purpose=$10 AND c.strict=$11 AND c.expires_at=$12 AND r.settled_at IS NULL
	    AND r.max_bytes=$13 AND r.max_input_tokens=$14 AND r.max_output_tokens=$15
	    AND (r.max_cost_micros IS NOT NULL)=$16 AND coalesce(r.max_cost_micros,0)=$17 AND r.currency=$18 AND c.automatic=$19`,
		l.JobID, l.WorkerID, l.Epoch, c.Scope.ActorID, a.AttemptID, a.Digest[:], c.ID, c.Digest[:], c.GrantID, c.Purpose, c.Strict, c.ExpiresAt,
		m.Bytes, m.InputTokens, m.OutputTokens, m.CostKnown, m.CostMicros, m.Currency, c.Automatic, c.Scope.AccessID).Scan(&live, &deadline, &ciphertext, &version)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, contract.ErrConflict
	}
	if err != nil {
		return false, err
	}
	job, err := s.decodeJob(c.Scope.ActorID, l.JobID, consentPool(c.Purpose), deadline, ciphertext, version)
	if err != nil {
		return false, err
	}
	if !contract.SameScope(job.Scope, c.Scope) {
		return false, contract.ErrDispatchDenied
	}
	return live, nil
}

func (s *AIStore) CheckDispatch(ctx context.Context, l contract.Lease, a contract.DispatchAttempt) error {
	return s.checkDispatch(ctx, l, a, false)
}

// CheckDispatchWithRun is restricted to a common dispatch and agent store.
// Keep separate checks when a registry uses another authority.
func (s *AIStore) CheckDispatchWithRun(ctx context.Context, l contract.Lease, a contract.DispatchAttempt, registry any) (bool, error) {
	if registry != s || a.Consent.Purpose != "investigation" {
		return false, nil
	}
	if !validBudgetID(a.Consent.Scope.AgentPin) {
		return true, contract.ErrDispatchDenied
	}
	return true, s.checkDispatch(ctx, l, a, true)
}

func (s *AIStore) checkDispatch(ctx context.Context, l contract.Lease, a contract.DispatchAttempt, withRun bool) error {
	var end time.Time
	var level int
	err := s.queueTx(ctx, func(tx pgx.Tx) error {
		if err := s.checkConsentAuthority(ctx, tx, a.Consent); err != nil {
			return err
		}
		live, err := s.checkAttempt(ctx, tx, l, a)
		if err != nil {
			return err
		}
		if !live {
			return contract.ErrLeaseLost
		}
		const liveSQL = `SELECT 1 FROM ai_jobs WHERE ` + liveJob + ` AND attempt_id=$4
		    AND $5::timestamptz>clock_timestamp() AND NOT EXISTS(SELECT FROM ai_consent_stops WHERE stop_key=$6)`
		args := []any{l.JobID, l.WorkerID, l.Epoch, a.AttemptID, a.Consent.ExpiresAt, consentKey(a.Consent.Scope)}
		if !withRun {
			tag, err := tx.Exec(ctx, liveSQL, args...)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return contract.ErrConsentRequired
			}
			return nil
		}
		// Batch only the final reads. The consent and encrypted-job checks
		// above still run before these queries, in the same transaction.
		q := a.Consent.Scope
		key, hash := agentRunKey(q)
		var batch pgx.Batch
		batch.Queue(liveSQL, args...)
		batch.Queue(checkAgentRunSQL, key, hash, q.AgentPin, q.AgentID, q.AgentRev)
		results := tx.SendBatch(ctx, &batch)
		defer results.Close()
		tag, err := results.Exec()
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return contract.ErrConsentRequired
		}
		err = results.QueryRow().Scan(&end, &level)
		if errors.Is(err, pgx.ErrNoRows) {
			return contract.ErrDispatchDenied
		}
		if err != nil {
			return err
		}
		return results.Close()
	})
	if err == nil && withRun && (level < 1 || level > 3 || !end.After(time.Now())) {
		return contract.ErrDispatchDenied
	}
	return err
}

// EndDispatch commits settlement, outcome and marker release together. Lost
// leases and ambiguous transfers retain the marker and all reservation holds.
// No expired worker can advance the job or report a successful transfer.
func (s *AIStore) EndDispatch(ctx context.Context, l contract.Lease, a contract.DispatchAttempt, actual contract.Usage, outcome string) error {
	switch outcome {
	case "success":
		if !actual.Fits(a.Maximum) || !actual.BytesKnown || actual.Bytes <= 0 {
			return contract.ErrInvalidUsage
		}
	case "denied":
		if actual != (contract.Usage{BytesKnown: true, InputKnown: true, OutputKnown: true, CostKnown: a.Maximum.CostKnown, Currency: a.Maximum.Currency}) {
			return contract.ErrInvalidUsage
		}
	case "uncertain":
		actual = contract.Usage{}
	default:
		return contract.ErrInvalidUsage
	}
	var lost bool
	err := s.queueTx(ctx, func(tx pgx.Tx) error {
		if !validBudgetID(l.JobID) {
			return contract.ErrLeaseLost
		}
		// Recovery already closed any attempt belonging to a fenced job.
		locked, err := tx.Exec(ctx, `SELECT 1 FROM ai_jobs WHERE id=$1 AND status='running'
			AND worker_id=$2 AND epoch=$3 FOR UPDATE`, l.JobID, l.WorkerID, l.Epoch)
		if err != nil {
			return err
		}
		if locked.RowsAffected() != 1 {
			return contract.ErrLeaseLost
		}
		live, err := s.checkAttempt(ctx, tx, l, a)
		if err != nil {
			return err
		}
		if !live {
			lost = true
			outcome = "uncertain"
			actual = contract.Usage{}
		}
		if err = settleBudget(ctx, tx, a.AttemptID, actual, true); err != nil {
			return err
		}
		if err = dispatchAudit(ctx, tx, a, actual, outcome); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE ai_dispatches SET completed_at=clock_timestamp(),outcome=$2 WHERE attempt_id=$1 AND outcome IS NULL`, a.AttemptID, outcome)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return contract.ErrConflict
		}
		if outcome == "uncertain" {
			return nil
		}
		// A Stop during transfer deferred cancellation until the attempt
		// could be settled. Never leave a resumable lease for that target.
		tag, err = tx.Exec(ctx, `UPDATE ai_jobs SET attempt_id=NULL,
			status=CASE WHEN stopped THEN 'canceled' ELSE status END,
			worker_id=CASE WHEN NOT stopped THEN worker_id END,
			lease_until=CASE WHEN NOT stopped THEN lease_until END
			FROM (SELECT EXISTS(SELECT FROM ai_consent_stops WHERE stop_key=$5) AS stopped) stop
			WHERE `+liveJob+` AND attempt_id=$4`, l.JobID, l.WorkerID, l.Epoch, a.AttemptID, consentKey(a.Consent.Scope))
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return contract.ErrLeaseLost
		}
		return nil
	})
	if err == nil && lost {
		return contract.ErrLeaseLost
	}
	return err
}
