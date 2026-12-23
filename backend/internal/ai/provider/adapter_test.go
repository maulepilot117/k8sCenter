package provider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

type recordingProtocol struct {
	calls     int
	body      string
	response  string
	deadline  time.Time
	padding   int
	usage     contract.Usage
	deltas    []contract.Delta
	openErr   error
	afterOpen func(context.Context)
	parsed    int64
}

func (p *recordingProtocol) encode(q wireRequest) ([]byte, error) {
	body, err := json.Marshal(q)
	return append(body, make([]byte, p.padding)...), err
}

func (p *recordingProtocol) open(ctx context.Context, _ ai.Route, body []byte) (io.ReadCloser, error) {
	p.calls++
	p.body = string(body)
	p.deadline, _ = ctx.Deadline()
	if p.afterOpen != nil {
		p.afterOpen(ctx)
	}
	if p.openErr != nil {
		return nil, p.openErr
	}
	return io.NopCloser(strings.NewReader(p.response)), nil
}

func (p *recordingProtocol) models(r io.Reader) ([]ai.Model, error) {
	// Simulate a protocol that stops parsing before the end of the body.
	_, err := io.CopyN(io.Discard, r, 1)
	return []ai.Model{{ID: "model"}}, err
}

func (p *recordingProtocol) stream(r io.Reader, emit func(contract.Delta) error) (contract.Usage, error) {
	n, err := io.Copy(io.Discard, r)
	p.parsed = n
	for _, d := range p.deltas {
		_ = emit(d) // A faulty decoder must not be able to swallow rejection.
	}
	return p.usage, err
}

func providerFixture() (*recordingProtocol, ai.Route, ai.Model, contract.Decision, contract.Request, contract.Usage) {
	p := &recordingProtocol{response: "ok", deltas: []contract.Delta{{Kind: "text", Text: "ok"}}}
	r := ai.Route{ID: "route", Revision: 1, Model: "model", Origin: "https://example.com", Kind: "custom"}
	m := ai.Model{ID: "model", ContextLimit: new(int64(128)), Streaming: new(true), Tools: new(true)}
	s := contract.Scope{ActorID: "private-actor", SessionID: "private-session", ClusterID: "private-cluster",
		Generation: "g", BindingID: "binding", AgentID: "agent", AgentRev: 1, PolicyRev: 1, Profile: "restricted",
		Namespaces: []string{"dev"}, Targets: []string{"core/v1/pods/dev/api/uid"}, Fields: []string{"prompt"},
		RouteID: r.ID, RouteRev: r.Revision, Model: r.Model, Tools: []string{"inspect"}, MaxBytes: 2 << 20, ExpiresAt: time.Now().Add(time.Hour)}
	q := contract.Request{Scope: s, EvidenceIDs: []string{"evidence-1"}, Messages: []contract.Message{{Role: "user", Content: "sanitized"}}, MaxOutputTokens: 28,
		Tools: []contract.ToolSchema{{Name: "inspect", Schema: json.RawMessage(`{"type":"object"}`)}}}
	max := contract.Usage{Bytes: 2 << 20, BytesKnown: true, InputTokens: 100, InputKnown: true, OutputTokens: 28, OutputKnown: true}
	return p, r, m, contract.Decision{Allowed: true, Scope: s}, q, max
}

func TestAIProviderLimits(t *testing.T) {
	for _, tc := range []string{
		"denied", "expired", "actor", "route", "revision", "model", "tool", "tool capability", "stream capability",
		"context missing", "context small", "overflow", "missing input", "output", "scope bytes", "reservation bytes", "serialized bytes", "canceled",
	} {
		t.Run(tc, func(t *testing.T) {
			p, r, m, d, q, max := providerFixture()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch tc {
			case "denied":
				d.Allowed = false
			case "expired":
				d.Scope.ExpiresAt = time.Now().Add(-time.Second)
				q.Scope = d.Scope
			case "revision":
				r.Revision++
			case "model":
				m.ID = "fallback"
			case "tool":
				q.Tools[0].Name = "exec"
			case "tool capability":
				m.Tools = nil
			case "stream capability":
				m.Streaming = nil
			case "context missing":
				m.ContextLimit = nil
			case "context small":
				*m.ContextLimit--
			case "overflow":
				max.InputTokens = math.MaxInt64
			case "missing input":
				max.InputTokens = 0
				max.InputKnown = false
			case "output":
				q.MaxOutputTokens++
			case "scope bytes":
				d.Scope.MaxBytes = 128
				q.Scope = d.Scope
				p.padding = 128
			case "reservation bytes":
				max.Bytes = 128
				p.padding = 128
			case "serialized bytes":
				d.Scope.MaxBytes = 0
				q.Scope = d.Scope
				p.padding = 1 << 20
			case "canceled":
				cancel()
			}
			a := newBoundedAdapter(p, r, m, d, max)
			switch tc {
			case "actor":
				q.Scope.ActorID = "other"
			case "route":
				r.Origin = "https://elsewhere.example"
			}
			_, err := a.Stream(ctx, r, q, func(contract.Delta) error { t.Fatal("unexpected delta"); return nil })
			if err == nil || p.calls != 0 {
				t.Fatalf("err=%v calls=%d", err, p.calls)
			}
		})
	}
}

func TestAIProviderStream(t *testing.T) {
	for _, tc := range []string{
		"exact", "decoded overflow", "smaller response cap", "callback failure", "timeout", "late success", "transport error",
		"overreported", "unauthorized proposal", "unknown citation", "changed grant", "changed proposal", "wrong currency",
	} {
		t.Run(tc, func(t *testing.T) {
			p, r, m, d, q, max := providerFixture()
			a := newBoundedAdapter(p, r, m, d, max)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			secret := errors.New("private-response")
			wantCalls := 1
			wantEmitted := 0
			switch tc {
			case "exact":
				p.response = strings.Repeat("a", 4<<20)
			case "decoded overflow":
				p.response = strings.Repeat("a", 4<<20+1)
			case "smaller response cap":
				a.responseBytes = 1
			case "callback failure":
				wantEmitted = 1
				p.deltas = append(p.deltas, p.deltas[0])
			case "timeout":
				a.timeout = 100 * time.Millisecond
				p.afterOpen = func(ctx context.Context) { <-ctx.Done() }
			case "late success":
				p.afterOpen = func(context.Context) { cancel() }
			case "transport error":
				p.openErr = secret
			case "overreported":
				wantEmitted = 1
				p.usage = contract.Usage{OutputKnown: true, OutputTokens: 29}
			case "wrong currency":
				wantEmitted = 1
				a.max.CostKnown, a.max.Currency, a.max.CostMicros = true, "USD", 100
				p.usage = contract.Usage{CostKnown: true, Currency: "EUR", CostMicros: 1}
			case "changed proposal":
				wantEmitted = 1
				p.deltas = append(p.deltas, contract.Delta{Kind: "proposal", Proposal: &contract.ToolProposal{Name: "exec", ID: "id", Arguments: json.RawMessage("{}")}})
			case "unauthorized proposal":
				p.deltas = []contract.Delta{{Kind: "proposal", Proposal: &contract.ToolProposal{Name: "exec", ID: "id", Arguments: json.RawMessage("{}")}}}
			case "unknown citation":
				p.deltas = []contract.Delta{{Kind: "citation", EvidenceID: "private-id"}}
			case "changed grant":
				q.Scope.Tools[0] = "exec"
				q.Tools[0].Name = "exec"
				wantCalls = 0
			}
			emitted := 0
			start := time.Now()
			u, err := a.Stream(ctx, r, q, func(d contract.Delta) error {
				emitted++
				if tc == "changed proposal" {
					q.Tools[0].Name = "exec"
				}
				if tc == "callback failure" {
					return secret
				}
				return nil
			})
			if p.calls != wantCalls || p.parsed > 4<<20 {
				t.Fatalf("calls=%d parsed=%d", p.calls, p.parsed)
			}
			if tc == "exact" {
				if err != nil || !u.BytesKnown || u.Bytes != int64(len(p.body)) || u.CostKnown || u.InputKnown || !strings.Contains(p.body, "sanitized") || strings.Contains(p.body, "private-") || emitted != 2 || p.parsed != 4<<20 {
					t.Fatalf("usage=%+v err=%v emitted=%d parsed=%d", u, err, emitted, p.parsed)
				}
				if p.deadline.Before(start.Add(119*time.Second)) || p.deadline.After(time.Now().Add(2*time.Minute)) {
					t.Fatalf("deadline=%v", p.deadline)
				}
				return
			}
			if err == nil || strings.Contains(err.Error(), "private-") || u != (contract.Usage{}) {
				t.Fatalf("usage=%+v err=%v", u, err)
			}
			if emitted != wantEmitted {
				t.Fatalf("emitted=%d want=%d", emitted, wantEmitted)
			}
			if tc == "timeout" && !errors.Is(err, context.DeadlineExceeded) || tc == "late success" && !errors.Is(err, context.Canceled) {
				t.Fatalf("err=%v", err)
			}
		})
	}
	t.Run("unspecified scope bytes and earlier expiry", func(t *testing.T) {
		p, r, m, d, q, max := providerFixture()
		d.Scope.MaxBytes = 0
		d.Scope.ExpiresAt = time.Now().Add(time.Minute)
		q.Scope = d.Scope
		a := newBoundedAdapter(p, r, m, d, max)
		body, err := p.encode(wireRequest{r.Model, q.Messages, q.EvidenceIDs, q.Tools, q.MaxOutputTokens, nil})
		if err != nil {
			t.Fatal(err)
		}
		p.padding = (1 << 20) - len(body)
		u, err := a.Stream(t.Context(), r, q, func(contract.Delta) error { return nil })
		if err != nil || u.Bytes != 1<<20 || p.calls != 1 || !p.deadline.Equal(d.Scope.ExpiresAt) {
			t.Fatalf("err=%v usage=%+v calls=%d deadline=%v", err, u, p.calls, p.deadline)
		}
	})
	t.Run("model discovery checks trailing bytes", func(t *testing.T) {
		p, r, m, d, _, max := providerFixture()
		a := newBoundedAdapter(p, r, m, d, max)
		a.responseBytes = 1
		models, err := a.Models(t.Context(), r)
		if err == nil || len(models) != 0 || p.calls != 1 {
			t.Fatalf("err=%v models=%v calls=%d", err, models, p.calls)
		}
	})
}
