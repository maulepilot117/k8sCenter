package provider

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

// TransferAction is an immutable backend snapshot, never a worker message.
// The action ID stays fixed across redelivery. Only a new, explicitly
// scheduled step can receive a new attempt ID.
type TransferAction struct {
	Preview              contract.TransferPreview
	ConsentID, AttemptID string
	Dependencies         Dependencies
	// Refresh identity, agent revision and access to every contributing source.
	Authorize func(context.Context, contract.Request) (*auth.User, time.Time, error)
	// The sink must check the live lease and attempt in the same transaction
	// that appends a visible event. A previous poll cannot fence a late write.
	Emit func(context.Context, contract.Lease, string, contract.Delta) error
}

// Coordinator connects the authenticated approval handlers and leased worker
// operations. Resolve is supplied only by the backend agent registry. Without
// it no agent, including a synthetic one, can be selected by a caller.
type Coordinator struct {
	Store   ai.DispatchStore
	Service *ai.Service
	Resolve func(ctx context.Context, jobID string) (TransferAction, error)
}

var _ ai.Transfers = (*Coordinator)(nil)

func (c *Coordinator) action(ctx context.Context, jobID string) (TransferAction, error) {
	if c.Resolve == nil {
		return TransferAction{}, contract.ErrDispatchDenied
	}
	a, err := c.Resolve(ctx, jobID)
	if err != nil {
		return TransferAction{}, err
	}
	if a.Preview.JobID != jobID || a.Authorize == nil {
		return TransferAction{}, contract.ErrDispatchDenied
	}
	return a, nil
}

func (c *Coordinator) Preview(ctx context.Context, u *auth.User, cluster, jobID string) (contract.TransferPreview, error) {
	a, err := c.action(ctx, jobID)
	if err != nil {
		return contract.TransferPreview{}, err
	}
	s := a.Preview.Request.Scope
	if u == nil || u.ID == "" || u.SessionID == "" || s.ActorID != u.ID || s.SessionID != u.SessionID || s.ClusterID != cluster {
		return contract.TransferPreview{}, contract.ErrNoJob
	}
	return a.Preview, nil
}

func (c *Coordinator) dispatcher(a TransferAction) *ai.Dispatcher {
	return &ai.Dispatcher{Store: c.Store, Service: c.Service, Authorize: a.Authorize, Maximum: a.Preview.Maximum, PreviewedAt: a.Preview.PreviewedAt,
		ConsentID: a.ConsentID, AttemptID: a.AttemptID, Purpose: a.Preview.Purpose,
		Prepare: func(r ai.Route, d contract.Decision, q contract.Request, max contract.Usage) (ai.PreparedTransfer, error) {
			dep := a.Dependencies
			dep.Route, dep.Decision, dep.Maximum = r, d, max
			return PrepareTransfer(dep, q, a.Preview.Purpose)
		}}
}

func (c *Coordinator) Approve(ctx context.Context, u *auth.User, p contract.TransferPreview, op string, digest [32]byte) (contract.Consent, error) {
	a, err := c.action(ctx, p.JobID)
	if err != nil {
		return contract.Consent{}, err
	}
	live := a.Preview
	s := live.Request.Scope
	if u == nil || u.ID != s.ActorID || u.SessionID != s.SessionID || !p.PreviewedAt.Equal(live.PreviewedAt) || p.Purpose != live.Purpose || p.GrantID != live.GrantID || p.Maximum != live.Maximum || !contract.SameScope(p.Request.Scope, s) {
		return contract.Consent{}, contract.ErrConsentRequired
	}
	return c.dispatcher(a).Approve(ctx, op, live.JobID, live.GrantID, live.Request, digest)
}

func (c *Coordinator) Stop(ctx context.Context, u *auth.User, cluster, investigation, operationID string) error {
	if u == nil {
		return contract.ErrDispatchDenied
	}
	return (&ai.Dispatcher{Store: c.Store}).Stop(ctx, u.ID, u.SessionID, cluster, investigation, operationID)
}

func (c *Coordinator) approved(ctx context.Context, l contract.Lease) (TransferAction, error) {
	a, err := c.action(ctx, l.JobID)
	if err != nil {
		return TransferAction{}, err
	}
	id, err := uuid.Parse(a.AttemptID)
	if err != nil || id == uuid.Nil || id.String() != a.AttemptID || a.Emit == nil || a.ConsentID == "" {
		return TransferAction{}, contract.ErrConsentRequired
	}
	if c.Store == nil {
		return TransferAction{}, contract.ErrDispatchUnavailable
	}
	consent, err := c.Store.LoadConsent(ctx, a.Preview.Request.Scope.ActorID, a.ConsentID)
	if err != nil {
		return TransferAction{}, err
	}
	if consent.JobID != l.JobID || consent.GrantID != a.Preview.GrantID || consent.Purpose != a.Preview.Purpose || !contract.SameScope(consent.Scope, a.Preview.Request.Scope) {
		return TransferAction{}, contract.ErrConsentRequired
	}
	return a, nil
}

func (c *Coordinator) Ready(ctx context.Context, l contract.Lease) (bool, error) {
	if c.Resolve == nil {
		return false, nil
	}
	_, err := c.approved(ctx, l)
	if errors.Is(err, contract.ErrConsentRequired) || errors.Is(err, contract.ErrNoJob) {
		return false, nil
	}
	return err == nil, err
}

// Dispatch re-resolves the action even when a worker skips or replays next.
// Send fences duplicate attempts and checks the live lease in the transaction.
func (c *Coordinator) Dispatch(ctx context.Context, l contract.Lease) error {
	a, err := c.approved(ctx, l)
	if err != nil {
		return err
	}
	_, err = c.dispatcher(a).Send(ctx, l, a.Preview.Request, func(delta contract.Delta) error {
		return a.Emit(ctx, l, a.AttemptID, delta)
	})
	return err
}
