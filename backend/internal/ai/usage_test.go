package ai

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

type attemptLedger struct {
	steps                 []string
	id                    string
	actual                contract.Usage
	reserveErr, settleErr error
}

func (l *attemptLedger) Record(_ context.Context, e contract.AuditEntry) error {
	l.steps = append(l.steps, e.Phase)
	if e.Phase == "attempt" {
		l.id = e.AttemptID
	}
	if l.id != e.AttemptID {
		return errors.New("wrong attempt")
	}
	return nil
}
func (l *attemptLedger) Reserve(_ context.Context, id string, _ contract.Scope, _ contract.Usage) error {
	l.steps = append(l.steps, "reserve")
	if id != l.id {
		return errors.New("wrong attempt")
	}
	return l.reserveErr
}
func (l *attemptLedger) Settle(ctx context.Context, id string, u contract.Usage) error {
	l.steps = append(l.steps, "settle")
	if _, ok := ctx.Deadline(); !ok || ctx.Err() != nil || id != l.id {
		return errors.New("bad finalizer")
	}
	l.actual = u
	return l.settleErr
}

func TestRunBudgeted(t *testing.T) {
	scope := contract.Scope{ActorID: "alice", ClusterID: "c", BindingID: "b", SessionID: "s", Generation: "g", AgentID: "a", AgentRev: 1, RouteID: "r", RouteRev: 2, PolicyRev: 3, Model: "m", ExpiresAt: time.Now().Add(time.Hour)}
	max := contract.Usage{BytesKnown: true, Bytes: 80, InputKnown: true, InputTokens: 10, OutputKnown: true, OutputTokens: 5}
	for _, tc := range []struct {
		name string
		want error
	}{
		{"success", nil}, {"denied", contract.ErrBudgetExceeded}, {"timeout", context.DeadlineExceeded}, {"cancel", context.Canceled}, {"failure", ErrProviderAttempt}, {"overspend", contract.ErrInvalidUsage}, {"lost settlement", ErrUsageUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			l := &attemptLedger{}
			if tc.name == "denied" {
				l.reserveErr = contract.ErrBudgetExceeded
			}
			if tc.name == "lost settlement" {
				l.settleErr = errors.New("private database details")
			}
			e := contract.AuditEntry{Action: "dispatch", ActorID: scope.ActorID, Verdict: "allow"}
			err := RunAudited(ctx, l, e, func(a *contract.AuditEntry) error {
				_, err := RunBudgeted(ctx, l, a.AttemptID, scope, max, func(call context.Context) (contract.Usage, error) {
					l.steps = append(l.steps, "send")
					if deadline, ok := call.Deadline(); !ok || time.Until(deadline) > 2*time.Minute {
						t.Fatal("missing timeout")
					}
					switch tc.name {
					case "timeout":
						return max, context.DeadlineExceeded
					case "cancel":
						cancel()
					case "failure":
						return max, errors.New("secret provider error")
					case "overspend":
						u := max
						u.Bytes++
						return u, nil
					}
					return max, nil
				})
				return err
			})
			if err != tc.want {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			steps := []string{"attempt", "reserve", "send", "settle", "outcome"}
			if tc.name == "denied" {
				steps = []string{"attempt", "reserve", "outcome"}
			}
			want := contract.Usage{}
			if tc.name == "success" || tc.name == "lost settlement" {
				want = max
			}
			if !reflect.DeepEqual(l.steps, steps) || l.actual != want {
				t.Fatalf("ledger=%+v", l)
			}
		})
	}
}
