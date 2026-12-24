package ai

import (
	"context"
	"errors"
	"testing"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

type auditProbe struct {
	events []contract.AuditEntry
	failAt int
}

func (p *auditProbe) Record(ctx context.Context, e contract.AuditEntry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(p.events)+1 == p.failAt {
		return errors.New("sensitive database detail")
	}
	if err := e.Validate(); err != nil {
		return err
	}
	p.events = append(p.events, e)
	return nil
}

func TestAuditedGate(t *testing.T) {
	entry := contract.AuditEntry{Action: "dispatch", ActorID: "alice", Verdict: "allow"}
	for _, tt := range []struct{ failAt, wantCalls, wantEvents int }{{1, 0, 0}, {2, 1, 1}, {0, 1, 2}} {
		ctx, cancel := context.WithCancel(t.Context())
		p := &auditProbe{failAt: tt.failAt}
		calls := 0
		err := RunAudited(ctx, p, entry, func(out *contract.AuditEntry) error {
			calls++
			if len(p.events) != 1 || p.events[0].Phase != "attempt" {
				t.Fatal("action preceded durable attempt")
			}
			cancel()
			out.ActorID = "other"
			out.InputTokens = 3
			return nil
		})
		cancel()
		if (tt.failAt != 0 && err != ErrAuditUnavailable) || (tt.failAt == 0 && err != nil) || calls != tt.wantCalls || len(p.events) != tt.wantEvents {
			t.Fatalf("failAt %d: calls=%d events=%d err=%v", tt.failAt, calls, len(p.events), err)
		}
		if tt.failAt == 0 {
			a, b := p.events[0], p.events[1]
			if b.ActorID != "alice" || a.AttemptID != b.AttemptID || a.OperationID != b.OperationID || b.Outcome != "success" || b.InputTokens != 3 {
				t.Fatal("incorrect outcome metadata")
			}
		}
	}
	entry.Verdict = "deny"
	if RunAudited(t.Context(), &auditProbe{}, entry, func(*contract.AuditEntry) error { t.Fatal("dispatched despite denial"); return nil }) == nil {
		t.Fatal("deny succeeded")
	}
}
