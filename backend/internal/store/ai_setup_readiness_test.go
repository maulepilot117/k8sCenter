package store

import (
	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"testing"
	"time"
)

func TestAISetupCapacity(t *testing.T) {
	ctx := t.Context()
	db := NewAIStore(&DB{Pool: testDB(t)}, "local", "")
	scope := contract.Scope{ActorID: testOwnerID(t), BindingID: uuid.NewString(), RouteID: uuid.NewString(), AgentID: "sre", Model: "test"}
	check := func(tokens, bytes int64, ok bool) {
		t.Helper()
		c, err := db.SetupCapacity(ctx, scope)
		if err != nil || c.Allows(tokens, bytes) != ok {
			t.Fatalf("capacity %+v err %v", c, err)
		}
	}
	check(1, 1, false)
	now := time.Now().UTC()
	b := contract.Budget{ID: uuid.NewString(), BindingID: scope.BindingID, StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour), Calls: 2, Tokens: 200, Bytes: 300}
	add := func() {
		t.Helper()
		b.ID = uuid.NewString()
		if err := db.CreateBudget(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	add()
	check(200, 300, true)
	b.ActorID = scope.ActorID
	b.Tokens = 99
	add()
	check(100, 10, false)
	check(99, 300, true)
	b.CostMicros = new(int64(100))
	b.Currency = "USD"
	b.RouteID = uuid.NewString()
	add()
	check(99, 300, true)
	b.RouteID = scope.RouteID
	add()
	check(1, 1, false)
}
