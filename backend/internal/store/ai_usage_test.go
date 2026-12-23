package store

import (
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestAIUsageSummary(t *testing.T) {
	ctx := t.Context()
	st := NewAIStore(&DB{Pool: testDB(t)}, "local", "")
	scope := contract.Scope{ActorID: testOwnerID(t), SessionID: uuid.NewString(), ClusterID: "local", BindingID: uuid.NewString(),
		Generation: "local", AgentID: "general", AgentRev: 1, RouteID: uuid.NewString(), RouteRev: 1, PolicyRev: 1, Model: "m", ExpiresAt: time.Now().Add(time.Hour)}
	check := func(want contract.UsageSummary) {
		t.Helper()
		got, err := st.UsageSummary(ctx, scope.ActorID)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("summary = %+v, %v, want %+v", got, err, want)
		}
	}
	if err := st.CreateBudget(ctx, contract.Budget{ID: uuid.NewString(), BindingID: scope.BindingID, StartsAt: time.Now().Add(-time.Hour), EndsAt: scope.ExpiresAt, Calls: 10, Bytes: 1000, Tokens: 1000}); err != nil {
		t.Fatal(err)
	}
	add := func(actor, currency string, actual *contract.Usage) {
		t.Helper()
		s := scope
		s.ActorID = actor
		id := uuid.NewString()
		if err := st.Record(ctx, contract.AuditEntry{AttemptID: id, OperationID: uuid.NewString(), ActorID: actor,
			ClusterID: s.ClusterID, BindingID: s.BindingID, AgentID: s.AgentID, AgentRev: s.AgentRev, RouteID: s.RouteID, RouteRev: s.RouteRev, PolicyRev: s.PolicyRev, Model: s.Model, Phase: "attempt", Action: "dispatch", Verdict: "allow"}); err != nil {
			t.Fatal(err)
		}
		max := contract.Usage{Bytes: 100, BytesKnown: true, InputTokens: 10, InputKnown: true, OutputTokens: 20, OutputKnown: true}
		if currency != "" {
			max.CostKnown, max.Currency, max.CostMicros = true, currency, 25
		}
		if err := st.Reserve(ctx, id, s, max); err != nil {
			t.Fatal(err)
		}
		if actual != nil {
			if err := st.Settle(ctx, id, *actual); err != nil {
				t.Fatal(err)
			}
		}
	}
	add(testOwnerID(t), "CAD", nil)
	zero := contract.UsageCount{Known: "0", Reserved: "0"}
	check(contract.UsageSummary{Bytes: zero, InputTokens: zero, OutputTokens: zero, Costs: []contract.CurrencyUsage{}})
	add(scope.ActorID, "USD", nil)
	add(scope.ActorID, "", &contract.Usage{Bytes: 8, BytesKnown: true})
	add(scope.ActorID, "USD", &contract.Usage{})
	add(scope.ActorID, "EUR", &contract.Usage{Bytes: 12, BytesKnown: true, InputTokens: 4, InputKnown: true, OutputTokens: 5, OutputKnown: true, CostMicros: 3, CostKnown: true, Currency: "EUR"})
	check(contract.UsageSummary{Attempts: 4, Pending: 1, Uncertain: 2, Settled: 1,
		Bytes:        contract.UsageCount{Known: "20", Reserved: "200", UnknownAttempts: 2},
		InputTokens:  contract.UsageCount{Known: "4", Reserved: "30", UnknownAttempts: 3},
		OutputTokens: contract.UsageCount{Known: "5", Reserved: "60", UnknownAttempts: 3},
		Costs: []contract.CurrencyUsage{
			{Currency: "EUR", Micros: contract.UsageCount{Known: "3", Reserved: "0"}},
			{Currency: "USD", Micros: contract.UsageCount{Known: "0", Reserved: "50", UnknownAttempts: 2}},
		}, UnknownCostAttempts: 3})

	// Costs can become known after admission without a currency cap.
	for _, cost := range []int64{math.MaxInt64, 1} {
		add(scope.ActorID, "", &contract.Usage{CostKnown: true, CostMicros: cost, Currency: "CAD"})
	}
	got, err := st.UsageSummary(ctx, scope.ActorID)
	if err != nil || len(got.Costs) != 3 || got.Costs[0].Currency != "CAD" || got.Costs[0].Micros.Known != "9223372036854775808" {
		t.Fatalf("lost exact lifetime total: %+v, %v", got, err)
	}
}
