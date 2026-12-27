package store

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestReadAdmissionBudget(t *testing.T) {
	t.Run("legacy", func(t *testing.T) {
		ctx := t.Context()
		s, l, a := consentFixture(t)
		if err := s.SaveConsent(ctx, a.Consent); err != nil {
			t.Fatal(err)
		}
		if err := s.BeginDispatch(ctx, l, a); !errors.Is(err, contract.ErrBudgetExceeded) {
			t.Fatalf("missing legacy budget: %v", err)
		}
		now := time.Now()
		if err := s.CreateBudget(ctx, contract.Budget{ID: uuid.NewString(), StartsAt: now.Add(-2 * time.Hour),
			EndsAt: now.Add(-time.Hour), Calls: 1, Bytes: 4096, Tokens: 4096}); err != nil {
			t.Fatal(err)
		}
		if err := s.BeginDispatch(ctx, l, a); !errors.Is(err, contract.ErrBudgetExceeded) {
			t.Fatalf("expired legacy budget: %v", err)
		}
	})
	for _, stage := range []string{"expired", "race"} {
		t.Run(stage, func(t *testing.T) {
			ctx := t.Context()
			s, _, j, a := readAdmissionFixture(t)
			if err := s.ConfigurePools(ctx, 2, 0, 0); err != nil {
				t.Fatal(err)
			}
			var leases [2]contract.Lease
			var attempts [2]contract.DispatchAttempt
			for i := range 2 {
				if i == 1 {
					j.ID, j.Scope.InvestigationID, j.Scope.AgentPin = uuid.NewString(), uuid.NewString(), uuid.NewString()
					j.InputRef = j.Scope.InvestigationID
					if err := s.SetAgentRun(ctx, j.Scope, "", j.Deadline, 1); err != nil {
						t.Fatal(err)
					}
					a.Consent.Scope, a.Consent.JobID, a.Consent.ID, a.AttemptID = j.Scope, j.ID, uuid.NewString(), uuid.NewString()
				}
				if err := s.AdmitThread(ctx, j, nil, "", 0); err != nil {
					t.Fatal(err)
				}
				l, err := s.Claim(ctx, uuid.NewString(), "shared")
				if err != nil {
					t.Fatal(err)
				}
				if err := s.SaveConsent(ctx, a.Consent); err != nil {
					t.Fatal(err)
				}
				leases[i], attempts[i] = l, a
			}
			// Add the restriction after saving both consents. A cached
			// optional decision cannot survive the reservation boundary.
			now := time.Now()
			b := contract.Budget{ID: uuid.NewString(), RouteID: j.Scope.RouteID, StartsAt: now.Add(-2 * time.Hour),
				EndsAt: now.Add(time.Hour), Calls: 1, Bytes: 4096, Tokens: 4096}
			if stage == "expired" {
				b.EndsAt = now.Add(-time.Hour)
				if err := s.CreateBudget(ctx, b); err != nil {
					t.Fatal(err)
				}
				if err := s.BeginDispatch(ctx, leases[0], attempts[0]); !errors.Is(err, contract.ErrBudgetExceeded) {
					t.Fatalf("expired window: %v", err)
				}
				return
			}
			if err := s.CreateBudget(ctx, b); err != nil {
				t.Fatal(err)
			}
			b.ID, b.RouteID, b.Calls = uuid.NewString(), "", 10
			if err := s.CreateBudget(ctx, b); err != nil {
				t.Fatal(err)
			}
			other, err := pgxpool.NewWithConfig(ctx, s.db.Pool.Config())
			if err != nil {
				t.Fatal(err)
			}
			defer other.Close()
			start := make(chan struct{})
			results := make(chan error, 2)
			for i, st := range []*AIStore{s, NewAIStore(&DB{Pool: other}, "local", testAIKey)} {
				go func() { <-start; results <- st.BeginDispatch(ctx, leases[i], attempts[i]) }()
			}
			close(start)
			successfulReservations := 0
			for range 2 {
				if err := <-results; err == nil {
					successfulReservations++
				} else if !errors.Is(err, contract.ErrBudgetExceeded) {
					t.Errorf("unexpected admission error: %v", err)
				}
			}
			var rows int
			err = s.db.Pool.QueryRow(ctx, "SELECT count(*) FROM ai_reservations").Scan(&rows)
			if err != nil || successfulReservations != 1 || rows != 1 {
				t.Fatalf("successful reservations=%d, rows=%d, err=%v", successfulReservations, rows, err)
			}
		})
	}
}

func TestAIAttemptBudget(t *testing.T) {
	ctx := t.Context()
	pool := testDB(t)
	other, err := pgxpool.NewWithConfig(ctx, pool.Config())
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	store := NewAIStore(&DB{Pool: pool}, "local", "")
	peer := NewAIStore(&DB{Pool: other}, "local", "")
	now := time.Now().UTC()
	maximum := contract.Usage{Bytes: 10, InputTokens: 3, OutputTokens: 2, CostMicros: 4,
		BytesKnown: true, InputKnown: true, OutputKnown: true, CostKnown: true, Currency: "USD"}
	unpriced := maximum
	unpriced.CostKnown, unpriced.CostMicros, unpriced.Currency = false, 0, ""
	fixture := func(t *testing.T) (contract.Scope, contract.Budget) {
		s := contract.Scope{ActorID: testOwnerID(t), ClusterID: "local", BindingID: uuid.NewString(),
			Generation: "local", SessionID: uuid.NewString(), InvestigationID: uuid.NewString(),
			AgentID: "general", AgentRev: 1, RouteID: uuid.NewString(), RouteRev: 2, PolicyRev: 3,
			Model: "synthetic", ExpiresAt: now.Add(time.Hour), MaxBytes: 100}
		return s, contract.Budget{ID: uuid.NewString(), ActorID: s.ActorID, StartsAt: now.Add(-time.Hour),
			EndsAt: now.Add(time.Hour), Calls: 5, Bytes: 100, Tokens: 100}
	}
	attempt := func(t *testing.T, s contract.Scope, verdict string) contract.AuditEntry {
		t.Helper()
		e := contract.AuditEntry{AttemptID: uuid.NewString(), OperationID: uuid.NewString(), ActorID: s.ActorID,
			ClusterID: s.ClusterID, BindingID: s.BindingID, AgentID: s.AgentID, AgentRev: s.AgentRev,
			RouteID: s.RouteID, RouteRev: s.RouteRev, Model: s.Model, PolicyRev: s.PolicyRev,
			Action: "dispatch", Phase: "attempt", Verdict: verdict}
		if err := store.Record(ctx, e); err != nil {
			t.Fatal(err)
		}
		return e
	}
	want := func(t *testing.T, got, expected error) {
		t.Helper()
		if !errors.Is(got, expected) {
			t.Fatalf("got %v, want %v", got, expected)
		}
	}
	// Independent pools prevent a single session from serializing the contenders.
	race := func(t *testing.T, f func(*AIStore, int) error, loser error) int {
		t.Helper()
		start := make(chan struct{})
		var results [2]error
		done := make(chan int, 2)
		for i, st := range []*AIStore{store, peer} {
			go func() { <-start; results[i] = f(st, i); done <- i }()
		}
		close(start)
		<-done
		<-done
		a, b := results[0], results[1]
		if a != nil {
			a, b = b, a
			want(t, a, nil)
			want(t, b, loser)
			return 1
		}
		want(t, b, loser)
		return 0
	}
	t.Run("last call and concurrent settlement", func(t *testing.T) {
		s, b := fixture(t)
		b.Calls = 1
		want(t, store.CreateBudget(ctx, b), nil)
		ids := []string{attempt(t, s, "allow").AttemptID, attempt(t, s, "allow").AttemptID}
		i := race(t, func(st *AIStore, i int) error { return st.Reserve(ctx, ids[i], s, maximum) }, contract.ErrBudgetExceeded)
		want(t, store.Reserve(ctx, ids[i], s, maximum), contract.ErrConflict)
		race(t, func(st *AIStore, _ int) error { return st.Settle(ctx, ids[i], maximum) }, contract.ErrConflict)
		want(t, store.Reserve(ctx, ids[1-i], s, maximum), contract.ErrBudgetExceeded)
		var n int
		want(t, pool.QueryRow(ctx, "SELECT count(*) FROM ai_reservations WHERE actor_id=$1 AND settled_at IS NOT NULL", s.ActorID).Scan(&n), nil)
		if n != 1 {
			t.Fatalf("settlements = %d", n)
		}
	})
	t.Run("duplicate attempt", func(t *testing.T) {
		s, b := fixture(t)
		want(t, store.CreateBudget(ctx, b), nil)
		id := attempt(t, s, "allow").AttemptID
		race(t, func(st *AIStore, _ int) error { return st.Reserve(ctx, id, s, maximum) }, contract.ErrConflict)
		s.ActorID = testOwnerID(t)
		want(t, store.Reserve(ctx, id, s, maximum), contract.ErrConflict)
	})
	t.Run("audit binding and validity", func(t *testing.T) {
		s, b := fixture(t)
		e := attempt(t, s, "allow")
		want(t, store.Reserve(ctx, e.AttemptID, s, maximum), contract.ErrBudgetExceeded)
		want(t, store.CreateBudget(ctx, b), nil)
		want(t, store.CreateBudget(ctx, b), contract.ErrConflict)
		for _, change := range []func(*contract.Scope){
			func(s *contract.Scope) { s.ClusterID = "other" }, func(s *contract.Scope) { s.BindingID = uuid.NewString() },
			func(s *contract.Scope) { s.AgentID = "other" }, func(s *contract.Scope) { s.AgentRev++ },
			func(s *contract.Scope) { s.RouteID = uuid.NewString() }, func(s *contract.Scope) { s.RouteRev++ },
			func(s *contract.Scope) { s.Model = "other" }, func(s *contract.Scope) { s.PolicyRev++ },
			func(s *contract.Scope) { s.ActorID = testOwnerID(t) }, func(s *contract.Scope) { s.ExpiresAt = now },
		} {
			bad := s
			change(&bad)
			if err := store.Reserve(ctx, e.AttemptID, bad, maximum); err == nil {
				t.Fatal("accepted wrong scope")
			}
		}
		e.Phase, e.Outcome = "outcome", "success"
		want(t, store.Record(ctx, e), nil)
		for _, id := range []string{e.AttemptID, uuid.NewString(), attempt(t, s, "deny").AttemptID, "invalid"} {
			if err := store.Reserve(ctx, id, s, maximum); err == nil {
				t.Fatal("accepted missing, completed or denied attempt")
			}
		}
	})
	for _, metric := range []string{"bytes", "tokens", "cost"} {
		t.Run("timeout holds "+metric, func(t *testing.T) {
			s, b := fixture(t)
			want(t, store.CreateBudget(ctx, b), nil)
			// The tighter shared binding rule must also apply.
			b.ID, b.ActorID, b.BindingID = uuid.NewString(), "", s.BindingID
			switch metric {
			case "bytes":
				b.Bytes = maximum.Bytes
			case "tokens":
				b.Tokens = maximum.Tokens()
			case "cost":
				b.CostMicros, b.Currency = &maximum.CostMicros, "USD"
			}
			want(t, store.CreateBudget(ctx, b), nil)
			id := attempt(t, s, "allow").AttemptID
			if metric == "cost" {
				want(t, store.Reserve(ctx, id, s, unpriced), contract.ErrBudgetExceeded)
				wrong := maximum
				wrong.Currency = "EUR"
				want(t, store.Reserve(ctx, id, s, wrong), contract.ErrBudgetExceeded)
			}
			want(t, store.Reserve(ctx, id, s, maximum), nil)
			// Provider timed out after accepting bytes. No final counters arrived.
			want(t, store.Settle(ctx, id, contract.Usage{}), nil)
			want(t, store.Settle(ctx, id, maximum), contract.ErrConflict)
			want(t, store.Reserve(ctx, attempt(t, s, "allow").AttemptID, s, maximum), contract.ErrBudgetExceeded)
			var unknown bool
			want(t, pool.QueryRow(ctx, `SELECT settled_at IS NOT NULL AND actual_cost_micros IS NULL
                AND actual_bytes IS NULL AND actual_input_tokens IS NULL AND actual_output_tokens IS NULL
                AND max_cost_micros=4 FROM ai_reservations WHERE attempt_id=$1`, id).Scan(&unknown), nil)
			if !unknown {
				t.Fatal("unknown usage reported free")
			}
		})
	}
	t.Run("unpriced model and partial settlement", func(t *testing.T) {
		s, b := fixture(t)
		b.Bytes, b.Tokens = 11, 8
		want(t, store.CreateBudget(ctx, b), nil)
		id := attempt(t, s, "allow").AttemptID
		want(t, store.Reserve(ctx, id, s, unpriced), nil)
		var unknown bool
		want(t, pool.QueryRow(ctx, "SELECT max_cost_micros IS NULL FROM ai_reservations WHERE attempt_id=$1", id).Scan(&unknown), nil)
		if !unknown {
			t.Fatal("missing price reported free")
		}
		partial := contract.Usage{Bytes: 1, BytesKnown: true, InputTokens: 1, InputKnown: true}
		want(t, store.Settle(ctx, id, partial), nil)
		id2 := attempt(t, s, "allow").AttemptID
		more := unpriced
		more.OutputTokens++
		want(t, store.Reserve(ctx, id2, s, more), contract.ErrBudgetExceeded)
		want(t, store.Reserve(ctx, id2, s, unpriced), nil)
		want(t, store.Settle(ctx, id2, maximum), nil)
	})
	t.Run("invalid amounts retain the hold", func(t *testing.T) {
		s, b := fixture(t)
		b.Bytes = maximum.Bytes
		want(t, store.CreateBudget(ctx, b), nil)
		id := attempt(t, s, "allow").AttemptID
		invalid := maximum
		invalid.InputTokens = math.MaxInt64
		want(t, store.Reserve(ctx, id, s, invalid), contract.ErrInvalidUsage)
		want(t, store.Reserve(ctx, id, s, maximum), nil)
		for _, change := range []func(*contract.Usage){
			func(u *contract.Usage) { u.InputTokens = -1 }, func(u *contract.Usage) { u.OutputTokens++ },
			func(u *contract.Usage) { u.CostMicros++ }, func(u *contract.Usage) { u.Currency = "EUR" },
			func(u *contract.Usage) { u.Bytes++ }, func(u *contract.Usage) { u.BytesKnown = false },
		} {
			bad := maximum
			change(&bad)
			want(t, store.Settle(ctx, id, bad), contract.ErrInvalidUsage)
		}
		want(t, store.Reserve(ctx, attempt(t, s, "allow").AttemptID, s, maximum), contract.ErrBudgetExceeded)
		want(t, store.Settle(ctx, id, maximum), nil)
	})
	t.Run("backdated cost window requires priced history", func(t *testing.T) {
		s, b := fixture(t)
		want(t, store.CreateBudget(ctx, b), nil)
		id := attempt(t, s, "allow").AttemptID
		want(t, store.Reserve(ctx, id, s, unpriced), nil)
		capMicros := int64(2 * maximum.CostMicros)
		b.ID, b.CostMicros, b.Currency = uuid.NewString(), &capMicros, "USD"
		want(t, store.CreateBudget(ctx, b), nil)
		next := attempt(t, s, "allow").AttemptID
		want(t, store.Reserve(ctx, next, s, maximum), contract.ErrBudgetExceeded)
		want(t, store.Settle(ctx, id, maximum), nil)
		want(t, store.Reserve(ctx, next, s, maximum), nil)
		want(t, store.Reserve(ctx, attempt(t, s, "allow").AttemptID, s, maximum), contract.ErrBudgetExceeded)
	})
	t.Run("only matching active windows permit dispatch", func(t *testing.T) {
		s, b := fixture(t)
		for _, change := range []func(*contract.Budget){
			func(b *contract.Budget) { b.RouteID = uuid.NewString() },
			func(b *contract.Budget) { b.AgentID = "other" },
			func(b *contract.Budget) { b.Model = "other" },
			func(b *contract.Budget) { b.BindingID = uuid.NewString() },
			func(b *contract.Budget) { b.EndsAt = now.Add(-time.Second) },
			func(b *contract.Budget) { b.StartsAt = now.Add(time.Minute) },
		} {
			nonmatching := b
			nonmatching.ID = uuid.NewString()
			change(&nonmatching)
			want(t, store.CreateBudget(ctx, nonmatching), nil)
		}
		want(t, store.Reserve(ctx, attempt(t, s, "allow").AttemptID, s, maximum), contract.ErrBudgetExceeded)
	})
	t.Run("zero currency cap needs confirmed free pricing", func(t *testing.T) {
		s, b := fixture(t)
		zero := int64(0)
		b.CostMicros, b.Currency = &zero, "USD"
		want(t, store.CreateBudget(ctx, b), nil)
		id := attempt(t, s, "allow").AttemptID
		want(t, store.Reserve(ctx, id, s, unpriced), contract.ErrBudgetExceeded)
		want(t, store.Reserve(ctx, id, s, maximum), contract.ErrBudgetExceeded)
		free := maximum
		free.CostMicros = 0
		want(t, store.Reserve(ctx, id, s, free), nil)
	})
	t.Run("reject malformed budgets and overflow", func(t *testing.T) {
		s, b := fixture(t)
		negative := int64(-1)
		for _, change := range []func(*contract.Budget){
			func(b *contract.Budget) { b.ID = uuid.Nil.String() },
			func(b *contract.Budget) { b.Calls = 0 },
			func(b *contract.Budget) { b.Bytes = -1 },
			func(b *contract.Budget) { b.Tokens = 0 },
			func(b *contract.Budget) { b.StartsAt = b.EndsAt },
			func(b *contract.Budget) { b.Currency = "USD" },
			func(b *contract.Budget) { b.CostMicros = &negative; b.Currency = "USD" },
			func(b *contract.Budget) { b.CostMicros = &maximum.CostMicros; b.Currency = "usd" },
		} {
			bad := b
			change(&bad)
			want(t, store.CreateBudget(ctx, bad), contract.ErrInvalidUsage)
		}
		s.MaxBytes, b.Bytes = math.MaxInt64, math.MaxInt64
		want(t, store.CreateBudget(ctx, b), nil)
		huge := maximum
		huge.Bytes = math.MaxInt64
		want(t, store.Reserve(ctx, attempt(t, s, "allow").AttemptID, s, huge), nil)
		want(t, store.Reserve(ctx, attempt(t, s, "allow").AttemptID, s, maximum), contract.ErrBudgetExceeded)
	})
	t.Run("outcome committed while waiting invalidates attempt", func(t *testing.T) {
		s, b := fixture(t)
		want(t, store.CreateBudget(ctx, b), nil)
		e := attempt(t, s, "allow")
		tx, err := pool.Begin(ctx)
		want(t, err, nil)
		defer tx.Rollback(ctx)
		_, err = tx.Exec(ctx, `INSERT INTO ai_audit_events(attempt_id,operation_id,actor_id,action,phase,outcome)
            VALUES($1,$2,$3,'dispatch','outcome','failure')`, e.AttemptID, e.OperationID, s.ActorID)
		want(t, err, nil)
		done := make(chan error, 1)
		go func() { done <- peer.Reserve(ctx, e.AttemptID, s, maximum) }()
		// Verify the FK lock stalls the reservation before committing.
		until := time.Now().Add(5 * time.Second)
		for {
			var blocked bool
			want(t, tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_locks WHERE NOT granted
                AND pg_backend_pid()=ANY(pg_blocking_pids(pid)))`).Scan(&blocked), nil)
			if blocked {
				break
			}
			if time.Now().After(until) {
				t.Fatal("reservation did not wait for pending outcome")
			}
			time.Sleep(5 * time.Millisecond)
		}
		want(t, tx.Commit(ctx), nil)
		want(t, <-done, contract.ErrConflict)
	})
}
