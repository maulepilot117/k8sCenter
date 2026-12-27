package ai

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"k8s.io/apimachinery/pkg/util/validation"
)

type AgentRevision = contract.AgentRevision

func validAgentIdentity(id string) bool {
	return validIdentity(id) && len(id) <= 1024 && id != "*" && utf8.ValidString(id) && strings.IndexFunc(id, func(r rune) bool { return !unicode.IsPrint(r) }) < 0
}

func allowedField(profile, field string) bool {
	switch field {
	case "metadata", "status", "event", "metrics", "check", "graph", "prompt", "paste", "instructions", "tool", "error", "output", "attachment", "memory":
		return true
	case "logs", "workload", "diff":
		return profile != "restricted"
	}
	key, ok := strings.CutPrefix(field, "configMap.data.")
	return ok && profile == "extended" && len(validation.IsConfigMapKey(key)) == 0 && safeFieldName(key)
}

// ValidateConfig checks the launch vocabulary. Publication also requires the
// caller's current policy, registration and model capability checks.
func (r *Registry) ValidateConfig(c contract.AgentConfig) error {
	if r == nil || !validAgentIdentity(c.Name) || len(c.Name) > 128 || !validAgentIdentity(c.Description) || len(c.Description) > 1024 ||
		!validIdentity(c.Instructions) || len(c.Instructions) > 8192 || !safeText([]byte(c.Name)) || !safeText([]byte(c.Description)) || !safeText([]byte(c.Instructions)) ||
		!validAgentIdentity(c.ClusterID) || !validAgentIdentity(c.BindingID) || !validAgentIdentity(c.RouteID) || c.RouteRev < 1 || !validAgentIdentity(c.Model) || !knownProfile(c.Profile) ||
		len(c.ActorIDs)+len(c.Groups) == 0 || len(c.Namespaces) == 0 || len(c.Fields) == 0 || len(c.MemorySources) != 0 ||
		c.MaxLevel < 1 || c.MaxLevel > 3 || c.MaxCalls < 1 || c.MaxCalls > 64 || c.MaxSeconds < 0 || c.MaxSeconds > 900 || c.MaxBytes < 1 || c.MaxBytes > 1<<20 ||
		c.MaxOutputTokens < 0 || c.MaxOutputTokens > maxInvestigationOutput || len(c.Tools) > 64 {
		return contract.ErrInvalidAgent
	}
	for _, values := range [][]string{c.ActorIDs, c.Groups, c.Namespaces, c.Fields} {
		if len(values) > 64 {
			return contract.ErrInvalidAgent
		}
		for i, v := range values {
			if !validAgentIdentity(v) || slices.Contains(values[:i], v) {
				return contract.ErrInvalidAgent
			}
		}
	}
	for _, ns := range c.Namespaces {
		if len(validation.IsDNS1123Label(ns)) != 0 {
			return contract.ErrInvalidAgent
		}
	}
	for _, field := range c.Fields {
		if !allowedField(c.Profile, field) {
			return contract.ErrInvalidAgent
		}
	}
	seen := map[string]bool{}
	for _, ref := range c.Tools {
		t, ok := r.catalogTool(ref)
		if !ok || ref.ID == "dependency-graph" && ref.Version != 1 || seen[t.ID] || !slices.Contains(c.Fields, t.Field) {
			return contract.ErrInvalidAgent
		}
		seen[t.ID] = true
	}
	return nil
}

// readAgentConfig selects the reviewed tool versions for a validated read
// scope without changing the stored seed or any existing grant.
func readAgentConfig(s contract.Scope, c contract.AgentConfig) contract.AgentConfig {
	if s.AccessID == "" {
		return c
	}
	c.Tools = nil
	for _, id := range s.Tools {
		version := int64(1)
		if id == "events" || id == "dependency-graph" {
			version = 2
		}
		c.Tools = append(c.Tools, ToolRef{ID: id, Version: version})
	}
	return c
}

// Constrain only narrows an independently authorized decision. It cannot
// establish eligibility or supply an audience from a caller-provided scope.
func (r *Registry) Constrain(ctx context.Context, d contract.Decision) (contract.Decision, error) {
	d, _, err := r.constrainAgent(ctx, d, nil)
	return d, err
}

func (r *Registry) constrainAgent(ctx context.Context, d contract.Decision, schemas []contract.ToolSchema) (contract.Decision, contract.AgentConfig, error) {
	s := d.Scope
	reject := func() (contract.Decision, contract.AgentConfig, error) {
		return denied(), contract.AgentConfig{}, contract.ErrDispatchDenied
	}
	if err := ctx.Err(); err != nil {
		return denied(), contract.AgentConfig{}, err
	}
	if r == nil || !d.Allowed || d.Level < 1 || d.Level > 3 || s.AccessID != "" && d.Level != 1 || !validScope(s, time.Now()) {
		return reject()
	}
	a, err := r.Pinned(ctx, s.AgentID, s.AgentRev)
	if err != nil && !errors.Is(err, contract.ErrAgentNotFound) {
		return denied(), contract.AgentConfig{}, dispatchError(err)
	}
	if err != nil || a.ID != s.AgentID || a.Revision != s.AgentRev || a.State != "published" {
		return reject()
	}
	c := a.Config
	if builtin, ok := contract.BuiltinAgent(a.ID); ok {
		// Only fixed seed revisions can inherit authorized selectors.
		c = readAgentConfig(s, builtin.Config)
	} else if r.ValidateConfig(c) != nil || c.ClusterID != s.ClusterID || c.BindingID != s.BindingID || c.RouteID != s.RouteID || c.RouteRev != s.RouteRev || c.Model != s.Model ||
		c.Profile != s.Profile || !matchesSubject(contract.Policy{ActorIDs: c.ActorIDs, Groups: c.Groups}, s) || !subset(s.Namespaces, c.Namespaces) || !subset(s.Fields, c.Fields) {
		return reject()
	}
	if _, builtin := contract.BuiltinAgent(a.ID); !builtin {
		if reader, ok := r.Store.(AgentModelReader); ok {
			compatible, err := reader.AgentModel(ctx, c.RouteID, c.RouteRev, c.Model, len(c.Tools) > 0)
			if err != nil {
				return denied(), contract.AgentConfig{}, dispatchError(err)
			}
			if !compatible {
				return reject()
			}
		}
	}
	if s.MaxBytes > c.MaxBytes {
		return reject()
	}
	for _, field := range s.Fields {
		if !allowedField(s.Profile, field) {
			return reject()
		}
	}
	allowed := make(map[string]Tool)
	for _, id := range s.Tools {
		idx := slices.IndexFunc(c.Tools, func(ref ToolRef) bool { return ref.ID == id })
		if idx < 0 {
			return reject()
		}
		tool, ok := r.catalogTool(c.Tools[idx])
		if _, duplicate := allowed[id]; !ok || duplicate || !slices.Contains(s.Fields, tool.Field) {
			return reject()
		}
		allowed[id] = tool
	}
	for _, schema := range schemas {
		tool, ok := allowed[schema.Name]
		if !ok || tool.Collect == nil || !bytes.Equal(tool.InputSchema, schema.Schema) {
			// A malformed request is not evidence that authorization changed.
			return denied(), contract.AgentConfig{}, contract.ErrInvalidAgent
		}
		delete(allowed, schema.Name)
	}
	d.Level = min(c.MaxLevel, d.Level)
	d.Scope = cloneScope(s)
	return d, c, nil
}

// AgentRunStore reserves a single durable generation for each investigation.
// The local runtime owns cumulative counters. A lost runtime cannot be
// recreated with a fresh budget by calling Pin again.
type AgentRunStore interface {
	SetAgentRun(context.Context, contract.Scope, string, time.Time, int) error
	CheckAgentRun(context.Context, contract.Scope) (time.Time, int, error)
	ExpireAgentRun(context.Context, contract.Scope) error
}

// An observed denial invalidates all approvals for this generation, including
// those held on other replicas, even if the requesting client disconnects.
func (r *Registry) expireRun(ctx context.Context, q contract.Scope) error {
	if r == nil || !validUUID(q.AgentPin) {
		return contract.ErrDispatchDenied
	}
	store, ok := r.Store.(AgentRunStore)
	if !ok {
		return contract.ErrDispatchDenied
	}
	final, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := store.ExpireAgentRun(final, q); err != nil {
		return contract.ErrDispatchUnavailable
	}
	return contract.ErrDispatchDenied
}

func (r *Registry) checkRunFence(ctx context.Context, q contract.Scope) (time.Time, int, error) {
	if r == nil || !validUUID(q.AgentPin) {
		return time.Time{}, 0, contract.ErrDispatchDenied
	}
	store, ok := r.Store.(AgentRunStore)
	if !ok {
		return time.Time{}, 0, contract.ErrDispatchDenied
	}
	end, level, err := store.CheckAgentRun(ctx, q)
	if err != nil {
		return time.Time{}, 0, dispatchError(err)
	}
	if level < 1 || level > 3 || !end.After(time.Now()) {
		return time.Time{}, 0, contract.ErrDispatchDenied
	}
	return end, level, nil
}

// An AgentRun belongs to the authenticated backend, never a worker or model.
// Only the active handle can spend the shared budget. No per-agent worker,
// provider session, or goroutine is created.
type AgentRun struct {
	registry      *Registry
	scope         contract.Scope
	check         func(context.Context, contract.Scope) (contract.Decision, error)
	limit         *runLimit
	approvals     []string
	privateMemory []string
	evidenceIDs   []string
}

type runLimit struct {
	mu                sync.Mutex
	active            *AgentRun
	started, deadline time.Time
	// Interactive jobs reserve their hard authority window in storage. Only
	// the owning investigation can suspend the shorter active-time clock.
	interactive            bool
	pausedAt               time.Time
	duration               time.Duration
	calls, maxCalls, level int
	bytes, maxBytes        int64
}

// Pin requires a backend authorizer that reloads identity, policy and target
// permissions for the exact scope and supplies fresh groups on every check.
func (r *Registry) Pin(ctx context.Context, s contract.Scope, check func(context.Context, contract.Scope) (contract.Decision, error)) (*AgentRun, error) {
	return r.pin(ctx, s, check, false)
}

func (r *Registry) pin(ctx context.Context, s contract.Scope, check func(context.Context, contract.Scope) (contract.Decision, error), interactive bool) (*AgentRun, error) {
	run, err := r.newAgentRun(ctx, s, check, interactive)
	if err != nil {
		return nil, err
	}
	if err = r.Store.(AgentRunStore).SetAgentRun(ctx, run.scope, "", run.limit.deadline, run.limit.level); err != nil {
		return nil, err
	}
	return run, nil
}

// Scope returns an independent snapshot for an encrypted backend job.
func (run *AgentRun) Scope() contract.Scope { return cloneScope(run.scope) }

func (r *Registry) newAgentRun(ctx context.Context, s contract.Scope, check func(context.Context, contract.Scope) (contract.Decision, error), interactive bool) (*AgentRun, error) {
	now := time.Now()
	if r == nil || check == nil || !validIdentity(s.InvestigationID) || s.MaxBytes < 1 || s.AccessID != "" && !interactive || !validScope(s, now) {
		return nil, contract.ErrDispatchDenied
	}
	if _, ok := r.Store.(AgentRunStore); !ok || s.AgentPin != "" {
		return nil, contract.ErrDispatchDenied
	}
	s.Groups = nil
	run := &AgentRun{registry: r, scope: cloneScope(s), check: check}
	d, c, err := run.checkedDecision(ctx)
	if err != nil {
		return nil, err
	}
	run.scope.AgentPin = uuid.NewString()
	run.limit = &runLimit{active: run, interactive: interactive, started: now, duration: time.Duration(c.MaxSeconds) * time.Second, deadline: now.Add(time.Duration(c.MaxSeconds) * time.Second), maxCalls: c.MaxCalls, maxBytes: s.MaxBytes, level: d.Level}
	if interactive || c.MaxSeconds == 0 || s.ExpiresAt.Before(run.limit.deadline) {
		run.limit.deadline = s.ExpiresAt
	}
	run.limit.deadline = run.limit.deadline.UTC().Truncate(time.Microsecond)
	if !run.limit.deadline.After(time.Now()) {
		return nil, context.DeadlineExceeded
	}
	return run, nil
}

func (run *AgentRun) checkedDecision(ctx context.Context) (contract.Decision, contract.AgentConfig, error) {
	d, err := run.check(ctx, cloneScope(run.scope))
	if err != nil {
		return denied(), contract.AgentConfig{}, dispatchError(err)
	}
	if !d.Allowed || !contract.SameScope(d.Scope, run.scope) {
		return denied(), contract.AgentConfig{}, contract.ErrDispatchDenied
	}
	if run.scope.AgentPin != "" {
		_, level, err := run.registry.checkRunFence(ctx, run.scope)
		if err != nil {
			return denied(), contract.AgentConfig{}, err
		}
		d.Level = min(d.Level, level)
	}
	return run.registry.constrainAgent(ctx, d, nil)
}

// Handoff requires the user who started this investigation. Rebuild the new
// context from scratch. Prior evidence references, memory and approvals are
// intentionally absent. A stale handle cannot switch or spend again.
func (run *AgentRun) Handoff(ctx context.Context, user *auth.User, next contract.Scope) (*AgentRun, error) {
	return run.handoff(ctx, user, next, run.check, run.registry.Store.(AgentRunStore).SetAgentRun)
}

// Commit the next generation before retiring the live handle. Investigations
// use a transaction that also replaces the queue slot and history snapshot.
func (run *AgentRun) handoff(ctx context.Context, user *auth.User, next contract.Scope,
	check func(context.Context, contract.Scope) (contract.Decision, error),
	commit func(context.Context, contract.Scope, string, time.Time, int) error) (*AgentRun, error) {
	l := run.limit
	l.mu.Lock()
	defer l.mu.Unlock()
	s := run.scope
	if l.active != run || user == nil || user.ID != s.ActorID || user.SessionID != s.SessionID || next.ActorID != s.ActorID || next.SessionID != s.SessionID ||
		next.InvestigationID != s.InvestigationID || next.BindingID != s.BindingID || next.ClusterID != s.ClusterID || next.Generation != s.Generation ||
		next.AgentID == s.AgentID && next.AgentRev == s.AgentRev {
		return nil, contract.ErrDispatchDenied
	}
	// A handoff from a parked preview still has its unused execution time.
	end := l.executionEnd()
	if !l.pausedAt.IsZero() {
		end = l.deadline
	}
	ctx, cancel := context.WithDeadline(ctx, end)
	defer cancel()
	// The exact scope is authorized, persisted and later used for provider
	// admission. Narrow it before any of those steps, not just for tools.
	next.MaxBytes = min(next.MaxBytes, l.maxBytes)
	next.AgentPin = ""
	fresh, err := run.registry.newAgentRun(ctx, next, check, l.interactive)
	if err != nil {
		return nil, err
	}
	deadline := fresh.limit.deadline
	if l.deadline.Before(deadline) {
		deadline = l.deadline
	}
	duration := narrowerDuration(l.duration, fresh.limit.duration)
	if duration > 0 {
		cap := l.started.Add(duration)
		if !cap.After(l.clockNow(time.Now())) {
			return nil, context.DeadlineExceeded
		}
		if !l.interactive && cap.Before(deadline) {
			deadline = cap
		}
	}
	if !deadline.After(time.Now()) || ctx.Err() != nil {
		return nil, context.DeadlineExceeded
	}
	deadline = deadline.UTC().Truncate(time.Microsecond)
	level := min(l.level, fresh.limit.level)
	if err = commit(ctx, fresh.scope, s.AgentPin, deadline, level); err != nil {
		return nil, err
	}
	l.duration = duration
	l.deadline = deadline
	l.maxCalls = min(l.maxCalls, fresh.limit.maxCalls)
	l.maxBytes = min(l.maxBytes, fresh.limit.maxBytes)
	l.level = level
	run.retire()
	fresh.limit = l
	l.active = fresh
	return fresh, nil
}

// retire invalidates pending state while holding the run lock.
func (run *AgentRun) retire() {
	run.limit.active = nil
	run.approvals, run.privateMemory, run.evidenceIDs = nil, nil, nil
}

// Call accepts a reviewed tool version and an exact target, never raw model
// arguments. Serialize collection and handoff so an in-flight call cannot
// produce evidence for the next agent or overrun a shared byte limit.
func (run *AgentRun) Call(ctx context.Context, ref ToolRef, target string) (Evidence, error) {
	l := run.limit
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.active != run || len(target) > 1024 || !slices.Contains(run.scope.Targets, target) || !slices.Contains(run.scope.Tools, ref.ID) {
		return Evidence{}, contract.ErrDispatchDenied
	}
	if l.calls >= l.maxCalls || l.bytes >= l.maxBytes {
		return Evidence{}, contract.ErrBudgetExceeded
	}
	tool, ok := run.registry.catalogTool(ref)
	if !ok || tool.Collect == nil || IsAnalysisTool(ref.ID) && !AnalysisTarget(ref.ID, target) {
		return Evidence{}, contract.ErrDispatchDenied
	}
	ctx, stop := context.WithDeadline(ctx, l.executionEnd())
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, time.Duration(tool.MaxSeconds)*time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return Evidence{}, err
	}
	check := func() (contract.Decision, contract.AgentConfig, error) {
		d, c, err := run.checkedDecision(ctx)
		if errors.Is(err, contract.ErrDispatchDenied) {
			run.retire()
			err = run.registry.expireRun(ctx, run.scope)
		}
		return d, c, err
	}
	d, c, err := check()
	if err != nil {
		return Evidence{}, err
	}
	if !slices.Contains(c.Tools, ref) {
		return Evidence{}, contract.ErrDispatchDenied
	}
	if err := ctx.Err(); err != nil {
		return Evidence{}, err
	}
	d.Level = min(l.level, d.Level)
	l.calls++
	source, err := tool.Collect(ctx, cloneScope(d.Scope), target)
	if err != nil || source.Target != target || source.Kind != tool.Kind || int64(len(source.Raw)) > tool.MaxBytes {
		return Evidence{}, contract.ErrDispatchDenied
	}
	e, err := ProjectTool(d, tool, source, l.maxBytes-l.bytes)
	if err != nil {
		return Evidence{}, err
	}
	if err := ctx.Err(); err != nil {
		return Evidence{}, err
	}
	if _, _, err := check(); err != nil {
		return Evidence{}, err
	}
	if err := ctx.Err(); err != nil {
		return Evidence{}, err
	}
	l.bytes += int64(len(e.Sanitized))
	if e.Available {
		run.evidenceIDs = append(run.evidenceIDs, e.ID)
	}
	return e, nil
}
