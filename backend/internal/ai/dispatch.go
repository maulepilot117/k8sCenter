package ai

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

// BeginDispatch atomically verifies the job, lease, grant and first/strict
// digest, consumes approval, reserves the maximum and records intent.
type DispatchStore interface {
	SaveConsent(context.Context, contract.Consent) error
	LoadConsent(context.Context, string, string) (contract.Consent, error)
	StopConsent(context.Context, string, string, string, string, string) error
	BeginDispatch(context.Context, contract.Lease, contract.DispatchAttempt) error
	CheckDispatch(context.Context, contract.Lease, contract.DispatchAttempt) error
	EndDispatch(context.Context, contract.Lease, contract.DispatchAttempt, contract.Usage, string) error
}

// PreparedTransfer owns the exact encoded body. Stream must call BeforeTransfer
// immediately before transport I/O, after any DNS or credential lookup.
type PreparedTransfer interface {
	Digest() [32]byte
	Stream(context.Context, func(contract.Delta) error) (contract.Usage, error)
}

// Dispatcher is configured by the backend for one owned job. Authorize must
// resolve a current session, pinned agent revision and every evidence source.
// Prepare may encode the request but must not contact the provider.
type Dispatcher struct {
	// Set only by the in-process interactive engine that enforces active time.
	interactive bool
	automatic   bool
	Store       DispatchStore
	Service     *Service
	Authorize   func(context.Context, contract.Request) (*auth.User, time.Time, error)
	Prepare     func(Route, contract.Decision, contract.Request, contract.Usage) (PreparedTransfer, error)
	Maximum     contract.Usage
	ConsentID   string
	AttemptID   string // backend action ID for replay-safe worker requests
	Purpose     string
	PreviewedAt time.Time // immutable backend preview timestamp
}

func ValidProbeRequest(q contract.Request) bool {
	return q.Scope.AccessID == "" && q.Scope.AccessRev == 0 && q.Scope.ReadPrincipal == "" &&
		len(q.Messages) == 1 && q.Messages[0] == (contract.Message{Role: "user", Content: "Reply with exactly OK."}) &&
		len(q.EvidenceIDs) == 0 && len(q.Tools) == 0 && len(q.ResponseSchema) == 0 && q.MaxOutputTokens > 0 && q.MaxOutputTokens <= 128
}

// Only stable errors cross the worker or HTTP boundary.
func dispatchError(err error) error {
	for _, safe := range []error{context.Canceled, context.DeadlineExceeded, contract.ErrConsentRequired, contract.ErrDispatchDenied, contract.ErrConflict,
		contract.ErrLeaseLost, contract.ErrBudgetExceeded, contract.ErrInvalidUsage, contract.ErrConnectionNotFound} {
		if errors.Is(err, safe) {
			return safe
		}
	}
	return contract.ErrDispatchUnavailable
}

func (d *Dispatcher) prepareTransfer(ctx context.Context, grantID string, q contract.Request) (PreparedTransfer, bool, time.Time, error) {
	deny := func(err error) (PreparedTransfer, bool, time.Time, error) { return nil, false, time.Time{}, err }
	if d.Service == nil || d.Service.Router == nil || d.Service.Store == nil || d.Prepare == nil {
		return deny(contract.ErrDispatchUnavailable)
	}
	s := q.Scope
	s.Groups = nil
	q.Scope = s
	if d.Authorize == nil || !validScope(s, time.Now()) || !validIdentity(s.InvestigationID) || s.Since.IsZero() || s.Until.IsZero() ||
		(d.Purpose != "investigation" && d.Purpose != "probe" && d.Purpose != "monitor") || (d.Purpose == "probe" && !ValidProbeRequest(q)) {
		return deny(contract.ErrDispatchDenied)
	}
	if s.AccessID != "" {
		if !d.interactive || d.Purpose != "investigation" || grantID != "" || !validUUID(s.AgentPin) ||
			!validUUID(s.InvestigationID) || len(q.ResponseSchema) != 0 ||
			s.Intent == "chat" && (len(q.EvidenceIDs) != 0 || len(q.Tools) != 0) {
			return deny(contract.ErrDispatchDenied)
		}
	} else if !validUUID(grantID) || d.Service.Clients == nil {
		return deny(contract.ErrDispatchDenied)
	}
	if !d.Maximum.ValidMaximum() || d.Maximum.Bytes > 1<<20 || d.Maximum.Bytes > s.MaxBytes || q.MaxOutputTokens <= 0 || q.MaxOutputTokens > d.Maximum.OutputTokens {
		return deny(contract.ErrInvalidUsage)
	}
	// Only a live access denial retires a generation. Bad schemas, encoding
	// errors, transient failures and probe requests cannot revoke a run.
	accessFailure := func(err error) error {
		if d.Purpose == "investigation" && errors.Is(err, contract.ErrDispatchDenied) {
			return d.Service.Agents.expireRun(ctx, s)
		}
		return dispatchError(err)
	}
	user, sessionEnd, err := d.Authorize(ctx, q)
	if err != nil {
		return deny(accessFailure(err))
	}
	if user == nil || user.ID != s.ActorID || user.SessionID != s.SessionID || !sessionEnd.After(time.Now()) {
		return deny(accessFailure(contract.ErrDispatchDenied))
	}
	var decision contract.Decision
	if s.AccessID != "" {
		err = d.Service.RecheckRead(ctx, user, s)
		// Strict binds each internal approval to a single encoded body.
		decision = contract.Decision{Allowed: err == nil, Scope: s, Level: 1, Strict: true}
	} else {
		decision, err = d.Service.Eligible(ctx, user, s.ClusterID, grantID, s.AssignmentID)
	}
	if err != nil {
		return deny(accessFailure(err))
	}
	live := decision.Scope
	if !decision.Allowed || live.BindingID != s.BindingID || live.Generation != s.Generation || live.RouteID != s.RouteID || live.RouteRev != s.RouteRev ||
		live.AgentID != s.AgentID || live.AgentRev != s.AgentRev || live.Model != s.Model || live.Profile != s.Profile {
		return deny(accessFailure(contract.ErrDispatchDenied))
	}
	if live.PolicyRev != s.PolicyRev {
		return deny(contract.ErrConsentRequired)
	}
	// Resolve applies the full live policy to the requested subset, including
	// deny selectors. Eligible's potentially broader scope must never be sent.
	q.Scope.Groups = slices.Clone(user.KubernetesGroups)
	route, err := d.Service.Router.Resolve(ctx, q.Scope)
	if errors.Is(err, contract.ErrConnectionNotFound) {
		return deny(accessFailure(contract.ErrDispatchDenied))
	}
	if err != nil {
		return deny(dispatchError(err))
	}
	if d.Purpose == "probe" && route.connection.Shared && !auth.IsAdmin(user) {
		return deny(contract.ErrDispatchDenied)
	}
	if d.Purpose == "monitor" && (!route.connection.Shared || len(q.Tools) != 0 || len(q.ResponseSchema) != 0 ||
		len(q.Messages) != 1 || q.Messages[0].Role != "user" || !slices.Equal(q.EvidenceIDs, []string{"monitor-event"})) {
		return deny(contract.ErrDispatchDenied)
	}
	decision.Scope = cloneScope(q.Scope)
	// Check the exact subset and declared schema versions after resolving
	// fresh groups, including at the last preflight before network I/O.
	decision, agent, err := d.Service.Agents.constrainAgent(ctx, decision, q.Tools)
	if errors.Is(err, contract.ErrInvalidAgent) {
		return deny(contract.ErrDispatchDenied)
	}
	if err != nil {
		return deny(accessFailure(err))
	}
	if d.Purpose == "investigation" {
		end, level, err := d.Service.Agents.checkRunFence(ctx, s)
		if err != nil {
			return deny(err)
		}
		if end.Before(sessionEnd) {
			sessionEnd = end
		}
		decision.Level = min(decision.Level, level)
	}
	// The generation is internal to job storage, consent and preflight.
	q.Scope.AgentPin = ""
	decision.Scope.AgentPin = ""
	now := time.Now()
	agentEnd := d.PreviewedAt.Add(time.Duration(agent.MaxSeconds) * time.Second)
	if d.PreviewedAt.After(now) || !d.interactive && agent.MaxSeconds > 0 && !agentEnd.After(now) {
		return deny(contract.ErrConsentRequired)
	}
	if !d.interactive && agent.MaxSeconds > 0 && agentEnd.Before(sessionEnd) {
		sessionEnd = agentEnd
	}
	decision.Strict = decision.Strict || d.Purpose == "probe"
	if s.AccessID != "" && route.TrustRef == "internal" && (route.Kind == "lm-studio" || route.Kind == "ollama" || route.Kind == "vllm") {
		key, err := d.Service.Router.Store.ConnectionCredential(ctx, s.ActorID, route.connection)
		defer clear(key)
		if err != nil || len(key) == 0 || bytes.Contains([]byte(s.Model), key) {
			return deny(contract.ErrDispatchDenied)
		}
		pinned, ok := route.pinReadCredential(key)
		if !ok {
			return deny(contract.ErrDispatchDenied)
		}
		route = pinned
	}
	p, err := d.Prepare(route, decision, q, d.Maximum)
	if err != nil || p == nil || p.Digest() == ([32]byte{}) {
		return deny(contract.ErrDispatchDenied)
	}
	// Monitor policy can authorize unattended work. Each event still
	// consumes exactly one digest-bound approval, including on redelivery.
	return p, decision.Strict || d.Purpose == "monitor", sessionEnd, nil
}

// ApproveMonitor encodes the backend-owned event after the monitor's own
// approval and authority checks. The immutable job ID fixes one consent key.
func (d *Dispatcher) ApproveMonitor(ctx context.Context, jobID, grantID string, q contract.Request) error {
	if d == nil || d.Purpose != "monitor" || d.ConsentID != jobID {
		return contract.ErrDispatchDenied
	}
	p, _, _, err := d.prepareTransfer(ctx, grantID, q)
	if err != nil {
		return err
	}
	_, err = d.Approve(ctx, jobID, jobID, grantID, q, p.Digest())
	return err
}

func (d *Dispatcher) Approve(ctx context.Context, id, jobID, grantID string, q contract.Request, expected [32]byte) (contract.Consent, error) {
	if d == nil || d.Store == nil {
		return contract.Consent{}, contract.ErrDispatchUnavailable
	}
	if !validUUID(id) || !validUUID(jobID) || q.Scope.AccessID != "" && !d.automatic {
		return contract.Consent{}, contract.ErrDispatchDenied
	}
	now := time.Now()
	expiry := d.PreviewedAt.Add(contract.ConsentLifetime)
	if d.PreviewedAt.IsZero() || d.PreviewedAt.After(now) || !expiry.After(now) {
		return contract.Consent{}, contract.ErrConsentRequired
	}
	p, strict, sessionEnd, err := d.prepareTransfer(ctx, grantID, q)
	if err != nil {
		return contract.Consent{}, err
	}
	if p.Digest() != expected {
		return contract.Consent{}, contract.ErrConsentRequired
	}
	if sessionEnd.Before(expiry) {
		expiry = sessionEnd
	}
	if q.Scope.ExpiresAt.Before(expiry) {
		expiry = q.Scope.ExpiresAt
	}
	if !expiry.After(time.Now()) {
		return contract.Consent{}, contract.ErrConsentRequired
	}
	scope := cloneScope(q.Scope)
	scope.Groups = nil
	c := contract.Consent{Automatic: d.automatic, ID: id, JobID: jobID, GrantID: grantID, Purpose: d.Purpose, Scope: scope, Digest: expected, Strict: strict, ExpiresAt: expiry.UTC().Truncate(time.Microsecond)}
	if err := d.Store.SaveConsent(ctx, c); err != nil {
		return contract.Consent{}, dispatchError(err)
	}
	// Idempotent retries return the original expiry, never an extension.
	saved, err := d.Store.LoadConsent(ctx, scope.ActorID, id)
	if err != nil {
		return contract.Consent{}, dispatchError(err)
	}
	return saved, nil
}

func (d *Dispatcher) Stop(ctx context.Context, actor, session, cluster, investigation, operationID string) error {
	if d == nil || d.Store == nil {
		return contract.ErrDispatchUnavailable
	}
	if !validIdentity(actor) || !validIdentity(session) || !validIdentity(cluster) || !validIdentity(investigation) || !validUUID(operationID) {
		return contract.ErrDispatchDenied
	}
	if err := d.Store.StopConsent(ctx, actor, session, cluster, investigation, operationID); err != nil {
		return dispatchError(err)
	}
	return nil
}

type transferCheckKey struct{}

// BeforeTransfer is a one-use check for the adapter on this exact attempt.
// Neither a detached worker nor a redirect can reuse it to authorize a send.
func BeforeTransfer(ctx context.Context) error {
	check, ok := ctx.Value(transferCheckKey{}).(func(context.Context) error)
	if !ok {
		return contract.ErrDispatchDenied
	}
	return check(ctx)
}

// Stop may arrive via a different HTTP handler. Watch the durable record so
// even a provider stalled before its first response byte can be interrupted.
func (d *Dispatcher) watchDispatch(ctx context.Context, cancel context.CancelFunc, l contract.Lease, a contract.DispatchAttempt, done chan<- struct{}) {
	defer close(done)
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			check, stop := context.WithTimeout(ctx, time.Second)
			err := d.checkActiveDispatch(check, l, a)
			stop()
			if err != nil {
				cancel()
				return
			}
		}
	}
}

// The settlement wrapper changes EndDispatch only. Other store pairs
// retain their own fence implementation and ordering.
func (d *Dispatcher) checkActiveDispatch(ctx context.Context, l contract.Lease, a contract.DispatchAttempt) error {
	if a.Consent.Purpose != "investigation" {
		return d.Store.CheckDispatch(ctx, l, a)
	}
	if d.Service == nil || d.Service.Agents == nil {
		return contract.ErrDispatchDenied
	}
	store := d.Store
	if wrapper, ok := store.(*investigationSettlement); ok {
		store = wrapper.DispatchStore
	}
	if combined, ok := store.(interface {
		CheckDispatchWithRun(context.Context, contract.Lease, contract.DispatchAttempt, any) (bool, error)
	}); ok {
		if used, err := combined.CheckDispatchWithRun(ctx, l, a, d.Service.Agents.Store); used {
			return err
		}
	}
	if err := d.Store.CheckDispatch(ctx, l, a); err != nil {
		return err
	}
	_, _, err := d.Service.Agents.checkRunFence(ctx, a.Consent.Scope)
	return err
}

// Only a failed reservation proves that a budget error preceded provider I/O.
var errBudgetAdmission = fmt.Errorf("before dispatch: %w", contract.ErrBudgetExceeded)

// Only failed preparation proves no bytes left. Settlement errors replace
// this marker, even if they also report an unavailable store.
var errPreflightUnavailable = fmt.Errorf("before transfer: %w", contract.ErrDispatchUnavailable)

func (d *Dispatcher) Send(ctx context.Context, lease contract.Lease, q contract.Request, emit func(contract.Delta) error) (actual contract.Usage, err error) {
	if d == nil || d.Store == nil || emit == nil {
		return contract.Usage{}, contract.ErrDispatchUnavailable
	}
	if !validUUID(d.ConsentID) {
		return contract.Usage{}, contract.ErrConsentRequired
	}
	if err := ctx.Err(); err != nil {
		return contract.Usage{}, err
	}
	c, err := d.Store.LoadConsent(ctx, q.Scope.ActorID, d.ConsentID)
	if err != nil {
		return contract.Usage{}, dispatchError(err)
	}
	if c.ID != d.ConsentID || c.JobID != lease.JobID || c.Purpose != d.Purpose || !contract.SameScope(c.Scope, q.Scope) || !c.ExpiresAt.After(time.Now()) ||
		q.Scope.AccessID != "" && !c.ModelRead() {
		return contract.Usage{}, contract.ErrConsentRequired
	}
	prepare := func(checkCtx context.Context) (PreparedTransfer, bool, time.Time, error) {
		p, strict, end, err := d.prepareTransfer(checkCtx, c.GrantID, q)
		if d.interactive && errors.Is(err, contract.ErrDispatchUnavailable) {
			err = errPreflightUnavailable
		}
		return p, strict, end, err
	}
	p, strict, sessionEnd, err := prepare(ctx)
	if err != nil {
		return contract.Usage{}, err
	}
	if strict != c.Strict || strict && p.Digest() != c.Digest {
		return contract.Usage{}, contract.ErrConsentRequired
	}
	deadline := time.Now().Add(2 * time.Minute)
	if d.Purpose == "investigation" {
		deadline = c.ExpiresAt
	}
	// Heartbeats can extend this lease without changing its epoch. The live
	// epoch and expiry are checked by the store before and during transfer.
	for _, end := range []time.Time{sessionEnd, c.ExpiresAt, c.Scope.ExpiresAt} {
		if end.Before(deadline) {
			deadline = end
		}
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return contract.Usage{}, err
	}
	attemptID := d.AttemptID
	if attemptID == "" {
		attemptID = uuid.NewString()
	} else if !validUUID(attemptID) {
		return contract.Usage{}, contract.ErrDispatchDenied
	}
	a := contract.DispatchAttempt{Consent: c, AttemptID: attemptID, Digest: p.Digest(), Maximum: d.Maximum}
	if err := d.Store.BeginDispatch(ctx, lease, a); err != nil {
		if c.Purpose == "investigation" && c.Scope.AgentPin != "" && errors.Is(err, contract.ErrBudgetExceeded) {
			return contract.Usage{}, errBudgetAdmission
		}
		return contract.Usage{}, dispatchError(err)
	}
	outcome := "denied"
	defer func() {
		final, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stop()
		settled := actual
		if outcome == "denied" {
			settled = contract.Usage{BytesKnown: true, InputKnown: true, OutputKnown: true, CostKnown: a.Maximum.CostKnown, Currency: a.Maximum.Currency}
		}
		if e := d.Store.EndDispatch(final, lease, a, settled, outcome); e != nil {
			actual, err = contract.Usage{}, dispatchError(e)
		}
	}()
	recheck := func(checkCtx context.Context) error {
		fresh, liveStrict, end, e := prepare(checkCtx)
		if e != nil {
			return e
		}
		if !contract.SameScope(c.Scope, q.Scope) || liveStrict != strict || fresh.Digest() != a.Digest || p.Digest() != a.Digest || end.Before(deadline) {
			return contract.ErrConsentRequired
		}
		if e = d.Store.CheckDispatch(checkCtx, lease, a); e != nil {
			return dispatchError(e)
		}
		return checkCtx.Err()
	}
	if err := recheck(ctx); err != nil {
		return contract.Usage{}, err
	}
	// The transport may run TLS verification on a goroutine that outlives
	// Stream. Keep the check tied to this attempt even if the transport
	// detaches its own dial context.
	streamCtx, stopStream := context.WithCancel(ctx)
	defer stopStream()
	var gate sync.Once
	var authorized atomic.Bool
	var blocked error
	checked := context.WithValue(streamCtx, transferCheckKey{}, func(checkCtx context.Context) error {
		result := contract.ErrDispatchDenied
		gate.Do(func() {
			blocked = checkCtx.Err()
			if blocked == nil {
				blocked = recheck(streamCtx)
			}
			if blocked == nil && c.Purpose == "monitor" {
				// Eligibility and route resolution can block after the first
				// owner/delegation snapshot. Refresh those pins at the one-shot
				// transport gate, then fence the revision and lease again.
				user, end, err := d.Authorize(streamCtx, q)
				switch {
				case err != nil:
					blocked = dispatchError(err)
				case user == nil || user.ID != c.Scope.ActorID || user.SessionID != c.Scope.SessionID || end.Before(deadline):
					blocked = contract.ErrDispatchDenied
				default:
					blocked = d.Store.CheckDispatch(streamCtx, lease, a)
					if blocked != nil {
						blocked = dispatchError(blocked)
					}
				}
			}
			if blocked == nil {
				blocked = checkCtx.Err()
			}
			authorized.Store(blocked == nil)
			result = blocked
		})
		return result
	})
	done := make(chan struct{})
	go d.watchDispatch(ctx, cancel, lease, a, done)
	defer func() { cancel(); <-done }()
	// Once Stream starts, assume bytes may have left unless the final check
	// explicitly denied the transfer. Keep all holds after ambiguous failures.
	outcome = "uncertain"
	result, streamErr := p.Stream(checked, func(delta contract.Delta) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !authorized.Load() {
			return contract.ErrDispatchDenied
		}
		// Proposals are data only. Only declared schemas can reach the caller.
		if delta.Kind == "proposal" || delta.Proposal != nil {
			if delta.Kind != "proposal" || delta.Proposal == nil || !slices.ContainsFunc(q.Tools, func(t contract.ToolSchema) bool {
				return t.Name == delta.Proposal.Name && slices.Contains(c.Scope.Tools, t.Name)
			}) {
				return contract.ErrDispatchDenied
			}
		}
		if delta.Kind == "proposal" || delta.Kind == "finish" || delta.Kind == "usage" {
			if e := d.Store.CheckDispatch(ctx, lease, a); e != nil {
				return dispatchError(e)
			}
		}
		if c.Purpose == "investigation" {
			if _, _, e := d.Service.Agents.checkRunFence(ctx, c.Scope); e != nil {
				return e
			}
		}
		return emit(delta)
	})
	stopStream()
	// Prevent a late check or wait for the in-flight callback before reading
	// its result and settling this attempt.
	gate.Do(func() {})
	if blocked != nil {
		outcome = "denied"
		return contract.Usage{}, blocked
	}
	if ctx.Err() != nil {
		return contract.Usage{}, ctx.Err()
	}
	if streamErr != nil || !authorized.Load() {
		return contract.Usage{}, ErrProviderAttempt
	}
	if !result.Fits(a.Maximum) || !result.BytesKnown || result.Bytes <= 0 {
		return contract.Usage{}, contract.ErrInvalidUsage
	}
	outcome = "success"
	return result, nil
}
