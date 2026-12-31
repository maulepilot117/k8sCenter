package ai

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

// A durable thread is a history snapshot, never a capability to recreate a
// lost run. The single backend holds live agent counters and pending actions.
type ThreadStore interface {
	DispatchStore
	InvestigationModel(context.Context, string, int64, string) (contract.ModelSnapshot, error)
	SaveThread(context.Context, contract.Thread, contract.Lease, string) error
	LoadThread(context.Context, string, string, string) (contract.Thread, error)
	ListThreadIDs(context.Context, string, string) ([]string, error)
	DeleteThread(context.Context, string, string, string, int64) error
	PurgeThreads(context.Context) error
	AdmitThread(context.Context, contract.Job, *contract.Thread, string, int64) error
	AdmitHandoff(context.Context, contract.Job, *contract.Thread, string, int64, string, int) error
	CheckLease(context.Context, contract.Lease) error
	Finish(context.Context, contract.Lease, string) error
}

type InvestigationInput struct {
	AccessID        string                     `json:"accessId,omitempty"`
	AccessRev       int64                      `json:"accessRev,omitempty"`
	DefaultRevision int64                      `json:"defaultRevision,omitempty"`
	PolicyRev       int64                      `json:"policyRev,omitempty"`
	MemoryID        string                     `json:"memoryId,omitempty"`
	JobID           string                     `json:"jobId,omitempty"`
	Resume          bool                       `json:"resume,omitempty"`
	OperationID     contract.PolicyOperationID `json:"operationId"`
	GrantID         string                     `json:"grantId,omitempty"`
	AssignmentID    string                     `json:"assignmentId,omitempty"`
	Message         string                     `json:"message"`
	Temporary       bool                       `json:"temporary,omitempty"`
	Tool            string                     `json:"tool,omitempty"`
	Target          string                     `json:"target,omitempty"`
	Intent          string                     `json:"intent,omitempty"`
	Generation      string                     `json:"generation,omitempty"`
	Since           string                     `json:"since,omitempty"`
	Until           string                     `json:"until,omitempty"`
}

type InvestigationView struct {
	WorkloadGrantID      string `json:"workloadGrantId,omitempty"`
	WorkloadAssignmentID string `json:"workloadAssignmentId,omitempty"`

	ScalePreview      int64               `json:"scalePreview,omitempty"`
	scaleSource       sourceGrant         // server-only, never sent to the browser
	DiagnosticCode    DiagnosticCode      `json:"diagnosticCode,omitempty"`
	RequestID         string              `json:"requestId,omitempty"`
	ContextOmitted    bool                `json:"contextOmitted,omitempty"`
	OutputTokenLimit  int64               `json:"outputTokenLimit,omitempty"`
	IdleExpiresAt     *time.Time          `json:"idleExpiresAt,omitempty"`
	TimingV2          bool                `json:"timingV2,omitempty"`
	ActiveDeadline    *time.Time          `json:"activeDeadline,omitempty"`
	ApprovalExpiresAt *time.Time          `json:"approvalExpiresAt,omitempty"`
	PausedSeconds     *int                `json:"pausedSeconds,omitempty"`
	Reason            string              `json:"reason,omitempty"`
	Intent            string              `json:"intent,omitempty"`
	Target            string              `json:"target,omitempty"`
	ID                string              `json:"id"`
	JobID             string              `json:"jobId"`
	State             string              `json:"state"`
	Temporary         bool                `json:"temporary"`
	AgentID           string              `json:"agentId"`
	AgentRev          int64               `json:"agentRev"`
	Messages          []contract.Message  `json:"messages,omitempty"`
	Evidence          []Observation       `json:"evidence,omitempty"`
	Digest            string              `json:"digest,omitempty"`
	Preview           *contract.Request   `json:"preview,omitempty"`
	Scope             *InvestigationScope `json:"scope,omitempty"`
	Level             int                 `json:"level,omitempty"`
	CanFollowUp       *bool               `json:"canFollowUp,omitempty"`
	Strict            bool                `json:"strict,omitempty"`
}

// InvestigationScope is display-only. Keep session, actor, grant and agent
// pin data in the internal scope even when a consent preview is visible.
type InvestigationScope struct {
	Simple     bool      `json:"simple,omitempty"`
	ClusterID  string    `json:"clusterId"`
	Generation string    `json:"generation"`
	RouteID    string    `json:"routeId"`
	RouteRev   int64     `json:"routeRev"`
	Model      string    `json:"model"`
	Profile    string    `json:"profile"`
	Namespaces []string  `json:"namespaces"`
	Targets    []string  `json:"targets"`
	Tools      []string  `json:"tools"`
	Fields     []string  `json:"fields"`
	Since      time.Time `json:"since"`
	Until      time.Time `json:"until"`
	ExpiresAt  time.Time `json:"expiresAt"`
	MaxBytes   int64     `json:"maxBytes"`
}

type Observation struct {
	ID         string    `json:"id"`
	Kind       string    `json:"kind"`
	Target     string    `json:"target"`
	ObservedAt time.Time `json:"observedAt"`
	Text       string    `json:"text"`
	Incomplete bool      `json:"incomplete"`
	Truncated  bool      `json:"truncated"`
}

type Investigations struct {
	svc           *Service
	store         ThreadStore
	Session       func(context.Context, string, string) (*auth.User, time.Time, error)
	Model         func(context.Context, string, int64, string) (contract.ModelSnapshot, error)
	CheckBinding  func(Route, contract.Scope, []byte) bool
	CheckProvider func(context.Context, Route, []byte, MetadataBinder) (*Model, error)
	Prepare       func(Route, contract.Decision, contract.Request, contract.Usage, Model) (PreparedTransfer, error)
	mu            sync.Mutex // protects membership only; never held across IO
	active        map[string]*investigation
	jobs          map[string]*investigation
}

type sourceGrant struct {
	Grant string
	Scope contract.Scope
}
type history struct {
	DiagnosticCode     DiagnosticCode `json:",omitempty"`
	RequestID          string         `json:",omitempty"`
	ContextOmitted     bool           `json:",omitempty"`
	OutputTokenLimit   int64          `json:",omitempty"`
	TimingV2           bool
	memory             *memoryPin // RAM only, never part of a persisted thread
	Reason             string     `json:",omitempty"`
	ID, JobID, State   string
	KubernetesUsername string
	Temporary          bool
	Level              int
	Deadline           time.Time
	Sources            []sourceGrant
	Messages           []contract.Message
	Evidence           []contract.Evidence
	Answers            answerLog
}

// A dispatch holds the run lock until the provider and accounting finish.
// Readers may inspect only this last committed, immutable snapshot.
type runningSnapshot struct {
	h              history
	rev            int64
	activeDeadline *time.Time
	deadline       time.Time
}

type investigation struct {
	progressMu                          sync.Mutex
	progress                            chan struct{}     // shared wake hint, never carries output
	terminalOnly                        atomic.Bool       // failed job detached, only a temporary result remains
	collected                           map[toolRead]bool // successful native reads for this user turn only
	providerUnavailable                 bool              // authorized local collection only, never prepare a transfer
	finalAnswer                         bool
	running                             atomic.Pointer[runningSnapshot]
	memory                              *memoryPin // immutable while registered, even after history is cleared
	lifetime                            context.Context
	cancel                              context.CancelFunc
	mu                                  sync.Mutex
	owner, session, cluster, id         string
	run                                 *AgentRun
	h                                   history
	rev, epoch, sequence                int64
	parked                              bool
	firstMessage, firstEvidence, rounds int
	pending                             []contract.ToolProposal
	preview                             contract.TransferPreview
	model                               Model
	launchContext                       *int64
	launchPlanning                      int64
	attempt                             string
	consent                             contract.Consent
	digest                              [32]byte
	strict                              bool
	deadline                            time.Time
}

func NewInvestigations(s *Service, db ThreadStore) *Investigations {
	return &Investigations{svc: s, store: db, Model: db.InvestigationModel, active: make(map[string]*investigation), jobs: make(map[string]*investigation)}
}

func (i *Investigations) lookup(id string) *investigation {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.active[id]
}
func (i *Investigations) runs() []*investigation {
	i.mu.Lock()
	defer i.mu.Unlock()
	var out []*investigation
	for _, r := range i.active {
		out = append(out, r)
	}
	return out
}
func (i *Investigations) retire(r *investigation) {
	r.cancel()
	i.mu.Lock()
	delete(i.active, r.id)
	delete(i.jobs, r.h.JobID)
	i.mu.Unlock()
	r.clearPreview()
	r.h = history{}
	r.run = nil
}

func (r *investigation) clearPreview() {
	r.pending = nil
	r.preview = contract.TransferPreview{}
	r.attempt = ""
	r.digest = [32]byte{}
}

func (i *Investigations) save(ctx context.Context, r *investigation, l contract.Lease) error {
	return i.saveAttempt(ctx, r, l, "")
}

func (i *Investigations) saveAttempt(ctx context.Context, r *investigation, l contract.Lease, attempt string) error {
	h := r.h
	h.recordAnswer(false, r.consent.ID == "")
	b, err := json.Marshal(h)
	if err != nil || len(b) > 1<<20 {
		return contract.ErrBudgetExceeded
	}
	defer clear(b)
	if r.h.Temporary {
		if l.JobID != "" {
			if err := i.store.CheckLease(ctx, l); err != nil {
				return err
			}
		}
		r.h.Answers = h.Answers
		return nil
	}
	t := contract.Thread{ID: r.id, OwnerID: r.owner, ClusterID: r.cluster, Revision: r.rev, Data: b}
	if err = i.store.SaveThread(ctx, t, l, attempt); err == nil {
		r.rev++
		r.h.Answers = h.Answers
	} else if errors.Is(err, contract.ErrThreadQuota) {
		// The store fenced the lease and kept only the previous snapshot.
		// Discard any unsaved data before another reader acquires the run.
		i.retire(r)
		return contract.ErrLeaseLost
	}
	return err
}

func (i *Investigations) live(ctx context.Context, owner, session string) (*auth.User, time.Time, error) {
	if i.Session == nil {
		return nil, time.Time{}, contract.ErrDispatchUnavailable
	}
	u, end, err := i.Session(ctx, owner, session)
	if err != nil {
		return nil, time.Time{}, err
	}
	if u == nil || u.Scope != "" || u.ID != owner || u.SessionID != session || !end.After(time.Now()) {
		return nil, time.Time{}, contract.ErrDispatchDenied
	}
	return u, end, nil
}

func (i *Investigations) launch(ctx context.Context, u *auth.User, cluster, id string, in InvestigationInput) (contract.Scope, error) {
	if in.AccessID != "" || in.AccessRev != 0 {
		if in.GrantID != "" || in.AssignmentID != "" || !validUUID(in.AccessID) || in.AccessRev < 1 {
			return contract.Scope{}, contract.ErrDispatchDenied
		}
		d, err := i.svc.ResolveRead(ctx, u, cluster, in)
		if err != nil {
			return contract.Scope{}, err
		}
		if !d.Allowed {
			return contract.Scope{}, contract.ErrDispatchDenied
		}
		d.Scope.InvestigationID, d.Scope.Groups = id, nil
		return d.Scope, nil
	}
	if u == nil || u.Scope != "" || !validUUID(in.GrantID) || in.contextual() && in.Generation == "" {
		return contract.Scope{}, contract.ErrDispatchDenied
	}
	user, end, err := i.live(ctx, u.ID, u.SessionID)
	if err != nil {
		return contract.Scope{}, err
	}
	if user.KubernetesUsername == "" || user.KubernetesUsername != u.KubernetesUsername {
		return contract.Scope{}, contract.ErrDispatchDenied
	}
	d, err := i.svc.eligible(ctx, user, cluster, in.GrantID, in.AssignmentID, in.Generation)
	if err != nil || !d.Allowed {
		return contract.Scope{}, contract.ErrDispatchDenied
	}
	q := d.Scope
	// A replacement may reuse the same assignment ID while changing its
	// destination or approval settings. Require a current picker snapshot
	// before any workload shortcut can skip a transfer preview.
	if (in.PolicyRev != 0 || d.AutoReadWorkload && in.Intent == "investigate") && (in.PolicyRev <= 0 || in.PolicyRev != q.PolicyRev) {
		return contract.Scope{}, contract.ErrConflict
	}
	a, err := i.svc.Agents.Pinned(ctx, q.AgentID, q.AgentRev)
	if err != nil {
		return contract.Scope{}, err
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	q.InvestigationID = id
	q.MaxBytes = min(a.Config.MaxBytes, 1<<20)
	q.Since = now.Add(-time.Hour)
	// The job store accepts up to 24 hours. Session, grant and memory expiry always win.
	q.Until = now.Add(24 * time.Hour)
	for _, t := range []time.Time{end, q.ExpiresAt} {
		if t.Before(q.Until) {
			q.Until = t.UTC().Truncate(time.Microsecond)
		}
	}
	q.ExpiresAt = q.Until
	q.Groups = nil
	if !subset([]string{"prompt", "output", "instructions"}, q.Fields) || !q.Until.After(now) {
		return contract.Scope{}, contract.ErrDispatchDenied
	}
	if in.contextual() {
		return contextualScope(q, in, d.Level, now, d.DefaultFor...)
	}
	return q, nil
}

// checkedDecision is called again for every AgentRun.Call. Grant selection
// follows the new pinned agent after an explicit handoff.
func (i *Investigations) check(grant string) func(context.Context, contract.Scope) (contract.Decision, error) {
	return func(ctx context.Context, q contract.Scope) (contract.Decision, error) {
		u, _, err := i.live(ctx, q.ActorID, q.SessionID)
		if err != nil {
			return denied(), err
		}
		// Only a pinned run can collect. Its native tools impersonate the
		// context user, which may predate this call's membership refresh.
		if q.AgentPin != "" {
			caller, ok := auth.UserFromContext(ctx)
			if !ok || caller == nil || caller.ID != u.ID || caller.SessionID != u.SessionID || caller.SessionEpoch != u.SessionEpoch ||
				caller.KubernetesUsername != u.KubernetesUsername || !slices.Equal(caller.KubernetesGroups, u.KubernetesGroups) {
				return denied(), contract.ErrDispatchDenied
			}
		}
		if q.AccessID != "" || q.AccessRev != 0 || q.ReadPrincipal != "" {
			if grant != "" {
				return denied(), contract.ErrDispatchDenied
			}
			if err := i.svc.RecheckRead(ctx, u, q); err != nil {
				return denied(), err
			}
			q.Groups = slices.Clone(u.KubernetesGroups)
			return contract.Decision{Allowed: true, Scope: q, Level: 1}, nil
		}
		d, err := i.checkGrant(ctx, u, sourceGrant{grant, q})
		if err != nil {
			return denied(), err
		}
		// Collector calls retain the narrower pinned run scope.
		q.Groups = slices.Clone(u.KubernetesGroups)
		d.Scope = q
		return d, nil
	}
}

func (i *Investigations) Start(ctx context.Context, u *auth.User, cluster string, in InvestigationInput) (string, error) {
	if in.Resume || in.MemoryID != "" && (!in.Temporary || !validUUID(in.MemoryID)) {
		return "", contract.ErrInvalidJob
	}
	id := uuid.NewString()
	q, err := i.launch(ctx, u, cluster, id, in)
	if err != nil {
		return "", err
	}
	if err := validateQuestion(q, in); err != nil {
		return "", err
	}
	r := &investigation{id: id, owner: q.ActorID, session: q.SessionID, cluster: cluster,
		h: history{TimingV2: true, ID: id, Temporary: in.Temporary, KubernetesUsername: u.KubernetesUsername}}
	if q.AccessID != "" {
		m, err := i.svc.CheckModel(ctx, u, contract.ModelAccess{
			ID: q.AccessID, Revision: q.AccessRev, ClusterID: q.ClusterID,
			BindingID: q.BindingID, Generation: q.Generation, PolicyRev: q.PolicyRev,
			RouteID: q.RouteID, RouteRev: q.RouteRev, Model: q.Model,
		})
		// A failed metadata GET cannot authorize a send. Keep the normal
		// scoped admission and worker for the workload's local facts only.
		// Chat, identity, trust, access and credential errors still stop here.
		if err != nil {
			if q.Intent != "investigate" || !errors.Is(err, ErrModelMetadata) || ctx.Err() != nil {
				return "", err
			}
			r.providerUnavailable = true
		} else {
			r.launchContext, r.launchPlanning = m.ContextLimit, m.PlanningLimit
		}
	}
	if in.MemoryID != "" {
		m, err := i.modelMemory(ctx, u, q, memoryPin{id: in.MemoryID})
		if err != nil {
			return "", err
		}
		r.memory = &memoryPin{id: m.ID, revision: m.Revision, sources: slices.Clone(m.SourceIDs)}
		r.h.memory = r.memory
		if m.ValidUntil.Before(q.Until) {
			q.ExpiresAt, q.Until = m.ValidUntil, m.ValidUntil
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	i.mu.Lock()
	if len(i.active) >= 32 {
		i.mu.Unlock()
		return "", contract.ErrQueueFull
	}
	r.lifetime, r.cancel, err = i.svc.Pause.Work(context.Background())
	if err != nil {
		i.mu.Unlock()
		return "", err
	}
	i.active[id] = r
	i.mu.Unlock()
	r.run, err = i.svc.Agents.pin(ctx, q, i.check(in.GrantID), true)
	if err == nil {
		err = i.queue(ctx, r, in, r.run.Scope(), "", r.run.limit.deadline, r.run.limit.level)
	}
	if err != nil {
		i.retire(r)
		return "", err
	}
	return id, nil
}

func validateQuestion(q contract.Scope, in InvestigationInput) error {
	if len(in.Message) > 16<<10 || strings.TrimSpace(in.Message) == "" || !safeText([]byte(in.Message)) {
		return contract.ErrDispatchDenied
	}
	if q.AccessID != "" {
		if in.Tool != "" || in.Target != "" && in.Target != q.ContextTarget {
			return contract.ErrDispatchDenied
		}
		return nil
	}
	if in.Target != "" && q.ContextTarget != "" && in.Target != q.ContextTarget ||
		(in.Tool == "") != (in.Target == "") || in.Tool != "" && (!slices.Contains(q.Tools, in.Tool) || !slices.Contains(q.Targets, in.Target)) {
		return contract.ErrDispatchDenied
	}
	return nil
}

// Publish the new job in memory only after its history and agent pin commit.
// Pre-register the lookup while holding the run lock so a fast worker will
// wait for publication. Failed admission leaves the old handle untouched.
func (i *Investigations) queue(ctx context.Context, r *investigation, in InvestigationInput, q contract.Scope, previousPin string, end time.Time, level int) error {
	h := r.h
	previous := h.JobID
	newJob := previous == "" || previousPin != ""
	if newJob {
		h.JobID = uuid.NewString()
		h.Sources = append(slices.Clone(h.Sources), sourceGrant{in.GrantID, q})
		// A handoff can narrow both limits below the new agent's defaults.
		h.Level, h.Deadline = level, end
	}
	h.State = "queued"
	h.Reason, h.OutputTokenLimit = "", 0
	h.DiagnosticCode, h.RequestID, h.ContextOmitted = "", "", false
	if !in.Resume {
		h.Messages = append(slices.Clone(h.Messages), contract.Message{Role: "user", Content: in.Message})
	}
	h.recordAnswer(newJob, false)
	b, err := json.Marshal(h)
	if err != nil || len(b) > 1<<20 {
		return contract.ErrBudgetExceeded
	}
	defer clear(b)
	var t *contract.Thread
	if !h.Temporary {
		t = &contract.Thread{ID: r.id, OwnerID: r.owner, ClusterID: r.cluster, Revision: r.rev, Data: b}
	}
	job := contract.Job{ID: h.JobID, Pool: "interactive", Scope: q, Deadline: end, InputRef: r.id}
	if newJob {
		i.mu.Lock()
		i.jobs[h.JobID] = r
		i.mu.Unlock()
	}
	if previousPin != "" {
		err = i.store.AdmitHandoff(ctx, job, t, previous, r.epoch, previousPin, level)
	} else if previous == "" && in.DefaultRevision != 0 {
		db, ok := i.store.(interface {
			AdmitSelectedThread(context.Context, contract.Job, *contract.Thread, int64) error
		})
		if !ok {
			err = contract.ErrDispatchUnavailable
		} else {
			err = db.AdmitSelectedThread(ctx, job, t, in.DefaultRevision)
		}
	} else {
		err = i.store.AdmitThread(ctx, job, t, previous, r.epoch)
	}
	if err != nil {
		if newJob {
			i.mu.Lock()
			delete(i.jobs, h.JobID)
			i.mu.Unlock()
		}
		return err
	}
	if newJob {
		i.mu.Lock()
		delete(i.jobs, previous)
		i.mu.Unlock()
		r.deadline = end
		r.epoch = 0
		r.consent = contract.Consent{}
		r.firstMessage = len(r.h.Messages)
		r.firstEvidence = len(r.h.Evidence)
	}
	if !in.Resume {
		r.clearPreview()
		r.collected = nil
		r.finalAnswer = false
	}
	if previous == "" && q.AccessID != "" && q.Intent == "investigate" {
		// Collect the approved baseline even on models without tool support.
		args, _ := json.Marshal(map[string]string{"target": q.ContextTarget})
		for _, id := range q.Tools {
			r.pending = append(r.pending, contract.ToolProposal{Name: id, Arguments: args})
		}
	} else if in.Tool != "" {
		args, _ := json.Marshal(map[string]string{"target": in.Target})
		r.pending = []contract.ToolProposal{{Name: in.Tool, Arguments: args}}
		if previous == "" && q.Intent == "investigate" && slices.Contains(q.Tools, "deployment-status") {
			r.pending = append(r.pending, contract.ToolProposal{Name: "deployment-status", Arguments: args})
		}
	}
	if t != nil {
		r.rev++
	}
	r.h = h
	r.parked = false
	return nil
}

func (i *Investigations) Change(ctx context.Context, u *auth.User, cluster, id string, in InvestigationInput, handoff bool) error {
	if in.contextual() || in.MemoryID != "" || in.AccessID != "" || in.AccessRev != 0 {
		return contract.ErrDispatchDenied
	}
	r := i.lookup(id)
	if r == nil || u == nil || r.owner != u.ID || r.cluster != cluster || r.session != u.SessionID || u.Scope != "" {
		return contract.ErrNoJob
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.run == nil || r.lifetime.Err() != nil || !r.parked || r.h.Reason == selectionUnavailable || !r.available(time.Now()) || handoff && r.memory != nil {
		return contract.ErrConflict
	}
	// Changing a model-access destination requires a fresh conversation.
	if q := r.run.Scope(); q.AccessID != "" {
		if handoff || in.GrantID != "" || in.Target != "" || in.Tool != "" {
			return contract.ErrDispatchDenied
		}
		if err := i.svc.RecheckRead(ctx, u, q); err != nil {
			return err
		}
	}
	// A handoff keeps the thread ID but changes its destination and consent.
	// Match the reviewed job under the same lock used to queue the next turn.
	if !handoff && (in.JobID == "" || in.JobID != r.h.JobID) {
		return contract.ErrConflict
	}
	if in.Resume {
		if handoff || r.h.State != "paused" || in.Message != "" || in.Tool != "" || in.Target != "" {
			return contract.ErrConflict
		}
	} else if r.h.State != "complete" && !(handoff && r.h.State == "awaiting_consent") {
		return contract.ErrConflict
	}
	if _, _, err := i.authorize(ctx, r.h, r.session); err != nil {
		return err
	}
	if handoff {
		q, err := i.launch(ctx, u, cluster, id, in)
		if err != nil {
			return err
		}
		if err = validateQuestion(q, in); err != nil {
			return err
		}
		next, err := r.run.handoff(ctx, u, q, i.check(in.GrantID), func(ctx context.Context, q contract.Scope, previous string, end time.Time, level int) error {
			return i.queue(ctx, r, in, q, previous, end, level)
		})
		if err != nil {
			return err
		}
		r.run = next
		r.run.limit.resume(time.Now())
		return nil
	}
	if in.GrantID != "" || in.AssignmentID != "" || in.PolicyRev != 0 {
		return contract.ErrDispatchDenied
	}
	if !in.Resume {
		if err := validateQuestion(r.run.Scope(), in); err != nil {
			return err
		}
	}
	if err := i.queue(ctx, r, in, r.run.Scope(), "", r.deadline, r.run.limit.level); err != nil {
		return err
	}
	r.run.limit.resume(time.Now())
	return nil
}

func (i *Investigations) end(ctx context.Context, r *investigation, state string) {
	r.h.State = state
	if !r.h.Temporary {
		_ = i.save(ctx, r, contract.Lease{})
	}
	i.retire(r)
}

func (i *Investigations) Stop(ctx context.Context, u *auth.User, cluster, id, op string) error {
	if u == nil || u.Scope != "" {
		return contract.ErrDispatchDenied
	}
	// Do not wait behind an in-flight provider call. StopConsent fences its
	// final preflight, cancels its stream and prevents future reservations.
	err := (&Dispatcher{Store: i.store}).Stop(ctx, u.ID, u.SessionID, cluster, id, op)
	r := i.lookup(id)
	owned := r != nil && r.owner == u.ID && r.cluster == cluster && r.session == u.SessionID
	// StopConsent only fences live jobs. A failed job has no work left
	// to cancel, but its owner can still discard the session-only result.
	if err != nil && !(errors.Is(err, contract.ErrDispatchDenied) && validUUID(op) && owned && r.terminalOnly.Load()) {
		return err
	}
	if owned {
		r.cancel()
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.run != nil {
			i.end(ctx, r, "canceled")
		}
	}
	return nil
}

func (i *Investigations) SignOut(ctx context.Context, owner, session string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	for _, r := range i.runs() {
		if r.owner == owner && r.session == session {
			if err := i.Stop(ctx, &auth.User{ID: owner, SessionID: session}, r.cluster, r.id, uuid.NewString()); err != nil {
				r.cancel()
				r.mu.Lock()
				if r.run != nil {
					i.end(ctx, r, "canceled")
				}
				r.mu.Unlock()
			}
		}
	}
}

func (i *Investigations) Sweep(ctx context.Context, now time.Time) {
	for _, r := range i.runs() {
		if !r.mu.TryLock() {
			continue
		}
		if r.run != nil && (r.lifetime.Err() != nil || !r.available(now)) {
			state := "expired"
			if r.lifetime.Err() != nil {
				state = "canceled"
			}
			// Expiry cannot turn a potentially billed dispatch into a known failure.
			switch r.h.State {
			case "running", "uncertain":
				state = "uncertain"
			case "denied":
				state = "denied"
			case "complete":
				state = "complete"
			}
			// A shorter active or approval limit can expire before a worker
			// claims the job. Release its durable slot under the same scope
			// fence as Stop. Retry transient failures on the next sweep.
			if (r.h.State == "queued" || r.h.State == "awaiting_consent") && now.Before(r.deadline) {
				err := i.store.StopConsent(ctx, r.owner, r.session, r.cluster, r.id, uuid.NewString())
				if err != nil && !errors.Is(err, contract.ErrDispatchDenied) && !errors.Is(err, contract.ErrConflict) {
					r.mu.Unlock()
					continue
				}
			}
			if state == "expired" {
				if r.run.limit != nil && r.run.limit.pausedAt.IsZero() {
					r.h.Reason = r.timeoutReason(now)
				}
				r.h.diagnoseExpiry("wait", "not_sent")
			}
			i.end(ctx, r, state)
		}
		r.mu.Unlock()
	}
}

func (i *Investigations) TemporaryBytes() int {
	n := 0
	for _, r := range i.runs() {
		r.mu.Lock()
		if r.h.Temporary {
			b, _ := json.Marshal(r.h)
			n += len(b)
		}
		r.mu.Unlock()
	}
	return n
}
