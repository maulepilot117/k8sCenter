package monitor

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

// The definition previews the template. For timed runs, the owner can
// inspect the exact numeric observations in the held request before approval.
func Prompt(m contract.Monitor) string {
	c := m.Config
	switch c.Source {
	case "alert", "rollout", "diagnostic":
	case "scheduled":
		return "Compare the observed Deployment replica counts. Suggest one read-only check. Do not infer a cause or recommend changes."
	case "continuous":
		return "Review the sampled Pod log counts. A sample cannot establish health. Suggest one read-only check. Do not infer a cause or recommend changes."
	default:
		return ""
	}
	switch c.Severity {
	case "info", "warning", "critical":
	default:
		return ""
	}
	return "A Kubernetes monitor reported an event. Source: " + c.Source + ". Severity: " + c.Severity +
		". Suggest one read-only check. State what is unknown. Do not infer a cause or recommend changes."
}

func summaryPrompt(m contract.Monitor, c *contract.CollectionResult) string {
	base := Prompt(m)
	rule := m.Config.Collection
	if rule == nil && c == nil && ValidCollection(m.Config) {
		return base
	}
	if rule == nil || c == nil || !ValidCollection(m.Config) {
		return ""
	}
	if rule.Mode == "scheduled" && c.Logs == nil && c.Replicas != nil && *c.Replicas >= 0 && c.Ready != nil && *c.Ready >= 0 {
		return fmt.Sprintf("%s Replicas %d, ready %d.", base, *c.Replicas, *c.Ready)
	}
	if l := c.Logs; rule.Mode == "continuous" && l != nil && c.Replicas == nil && c.Ready == nil && l.Lines > 0 && l.Lines <= rule.MaxLines &&
		l.Errors >= 0 && l.Errors <= l.Lines && l.Bytes > 0 && l.Bytes <= rule.MaxBytes {
		return fmt.Sprintf("%s Sampled lines %d, error matches %d, truncated %t.", base, l.Lines, l.Errors, l.Truncated)
	}
	return ""
}

type dispatchStore interface {
	ai.DispatchStore
	InvestigationModel(context.Context, string, int64, string) (contract.ModelSnapshot, error)
}

// NewDispatch shares the installation's pinned provider encoder and transport
// with investigations. Monitor consent, scope and review are independent.
func NewDispatch(service *ai.Service, db dispatchStore, prepare func(ai.Route, contract.Decision, contract.Request, contract.Usage, ai.Model) (ai.PreparedTransfer, error)) DispatchFunc {
	return func(ctx context.Context, l contract.Lease, m contract.Monitor, r contract.MonitorRun, recheck func(context.Context) (*auth.User, contract.Decision, error)) (string, error) {
		if service == nil || service.Store == nil || db == nil || prepare == nil || recheck == nil {
			return "", contract.ErrDispatchUnavailable
		}
		c, s := m.Config, r.Scope
		if l.JobID != r.JobID || m.ID != r.MonitorID || m.Revision != r.Revision || m.State != "active" ||
			m.OwnerID != s.ActorID || m.ClusterID != s.ClusterID || c.Source != r.Source ||
			r.Prompt == "" || r.Prompt != summaryPrompt(m, r.Collection) ||
			!slices.Equal(s.Fields, c.Fields) || !slices.Equal(s.Targets, []string{c.Target}) || !r.ExpiresAt.After(time.Now()) {
			return "", contract.ErrDispatchDenied
		}
		if (m.Strict || r.Held || !c.Unattended) && !r.Approved {
			return "", contract.ErrConsentRequired
		}
		model, err := db.InvestigationModel(ctx, s.RouteID, s.RouteRev, s.Model)
		if err != nil || model.RouteID != s.RouteID || model.RouteRev != s.RouteRev || model.Model != s.Model ||
			model.Streaming == nil || !*model.Streaming || model.ContextLimit == nil || !c.Budget.ValidMaximum() || c.Budget.Tokens() > *model.ContextLimit {
			return "", contract.ErrDispatchDenied
		}
		capabilities := ai.Model{ID: model.Model, Streaming: model.Streaming, Tools: model.Tools, ContextLimit: model.ContextLimit,
			UsageSupport: model.UsageSupport, StructuredOutput: model.StructuredOutput}
		q := contract.Request{Scope: s, Messages: []contract.Message{{Role: "user", Content: r.Prompt}},
			EvidenceIDs: []string{"monitor-event"}, MaxOutputTokens: c.Budget.OutputTokens}
		// The dispatcher's independent eligibility check must also read
		// only this target, even when the underlying grant is wider.
		scoped := *service
		scoped.Store = monitorPolicyStore{service.Store, monitorApproval{
			ClusterID: s.ClusterID, Generation: s.Generation, BindingID: s.BindingID, GrantID: c.GrantID,
			RouteID: s.RouteID, RouteRev: s.RouteRev, Target: c.Target, Source: c.Source,
		}}
		d := ai.Dispatcher{Store: db, Service: &scoped, Purpose: "monitor", ConsentID: r.JobID, Maximum: c.Budget, PreviewedAt: time.Now(),
			Authorize: func(ctx context.Context, request contract.Request) (*auth.User, time.Time, error) {
				fresh, err := db.InvestigationModel(ctx, s.RouteID, s.RouteRev, s.Model)
				if err != nil || !reflect.DeepEqual(fresh, model) {
					return nil, time.Time{}, contract.ErrDispatchDenied
				}
				u, live, err := recheck(ctx)
				if err != nil {
					return nil, time.Time{}, err
				}
				pin := live.Scope
				pin.InvestigationID, pin.Since, pin.Until = s.InvestigationID, r.ObservedAt, r.ExpiresAt
				pin.ExpiresAt, pin.MaxBytes = r.ExpiresAt, c.Budget.Bytes
				if !live.Allowed || live.Scope.ExpiresAt.Before(r.ExpiresAt) || live.Scope.MaxBytes < c.Budget.Bytes ||
					!contract.SameScope(request.Scope, pin) || !slices.Equal(request.Messages, q.Messages) {
					return nil, time.Time{}, contract.ErrDispatchDenied
				}
				if live.Strict && !r.Approved {
					return nil, time.Time{}, contract.ErrConsentRequired
				}
				return u, r.ExpiresAt, nil
			},
			Prepare: func(route ai.Route, decision contract.Decision, req contract.Request, max contract.Usage) (ai.PreparedTransfer, error) {
				if decision.Strict && !r.Approved {
					return nil, contract.ErrConsentRequired
				}
				return prepare(route, decision, req, max, capabilities)
			},
		}
		if err := d.ApproveMonitor(ctx, r.JobID, c.GrantID, q); err != nil {
			return "", err
		}
		return monitorFinding(ctx, &d, l, q)
	}
}

// Keep the response private until settlement succeeds. Reject partial output,
// unexpected terminal reasons and proposals. Project the complete text once
// so splitting sensitive strings over several deltas cannot bypass screening.
func monitorFinding(ctx context.Context, d *ai.Dispatcher, l contract.Lease, q contract.Request) (string, error) {
	var chunks [][]byte
	size, finished := 0, false
	_, err := d.Send(ctx, l, q, func(delta contract.Delta) error {
		switch delta.Kind {
		case "text":
			if finished || len(delta.Text) > (8<<10)-size || len(chunks) >= 1024 {
				return contract.ErrDispatchDenied
			}
			size += len(delta.Text)
			chunks = append(chunks, []byte(delta.Text))
		case "finish":
			if finished || delta.Text != "stop" {
				return contract.ErrDispatchDenied
			}
			finished = true
		case "usage", "citation":
		default:
			return contract.ErrDispatchDenied
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	decision := contract.Decision{Allowed: true, Level: 1, Scope: q.Scope}
	output, err := ai.ProjectStream(decision, ai.Source{Kind: "output", Scope: q.Scope, Verb: "read", ObservedAt: time.Now().UTC(), Complete: finished}, chunks)
	if err != nil {
		return "", contract.ErrDispatchDenied
	}
	return string(output.Sanitized), nil
}
