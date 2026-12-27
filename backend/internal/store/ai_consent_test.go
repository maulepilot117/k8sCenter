package store

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

func readAdmissionFixture(t *testing.T) (*AIStore, contract.ModelAccess, contract.Job, contract.DispatchAttempt) {
	t.Helper()
	ctx := t.Context()
	s := aiQueueFixture(t)
	if err := NewClusterStore(s.db.Pool, "").EnsureLocal(ctx, "local", "in-cluster"); err != nil {
		t.Fatal(err)
	}
	admin := &auth.User{ID: "admin", Roles: []string{"admin"}}
	c, err := s.SaveConnection(ctx, admin.ID, contract.Connection{
		Shared: true, Kind: "litellm", Endpoint: "https://gateway.example",
	}, []byte("synthetic"))
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.SaveModelAccess(ctx, admin, "local", contract.ModelAccess{
		RouteID: c.ID, RouteRev: c.Revision, Model: "synthetic", Billing: contract.SharedCredential,
		DataScope: contract.ModelChat, Audience: []string{"reader"},
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	end := now.Add(5 * time.Minute)
	q := contract.Scope{ActorID: "reader", SessionID: uuid.NewString(), ReadPrincipal: "test-reader",
		ClusterID: a.ClusterID, BindingID: a.BindingID, Generation: a.Generation, PolicyRev: a.PolicyRev,
		AccessID: a.ID, AccessRev: a.Revision, RouteID: a.RouteID, RouteRev: a.RouteRev, Model: a.Model,
		Intent: "chat", Profile: "restricted", Fields: []string{"prompt", "instructions", "output"},
		InvestigationID: uuid.NewString(), AgentPin: uuid.NewString(), AgentID: "general", AgentRev: 1,
		Since: now.Add(-time.Hour), Until: end, ExpiresAt: end, MaxBytes: 1 << 20}
	j := contract.Job{ID: uuid.NewString(), Pool: "interactive", InputRef: q.InvestigationID, Deadline: end, Scope: q}
	consent := contract.Consent{ID: uuid.NewString(), JobID: j.ID, Scope: q, Purpose: "investigation",
		Automatic: true, Strict: true, Digest: [32]byte{1}, ExpiresAt: end}
	if err := s.SetAgentRun(ctx, q, "", end, 1); err != nil {
		t.Fatal(err)
	}
	max := contract.Usage{Bytes: 512, BytesKnown: true, InputTokens: 100, InputKnown: true, OutputTokens: 100, OutputKnown: true}
	return s, a, j, contract.DispatchAttempt{Consent: consent, AttemptID: uuid.NewString(), Digest: consent.Digest, Maximum: max}
}

func TestReadAdmission(t *testing.T) {
	for _, stage := range []string{"fresh", "revoked before claim", "revoked before save", "revoked before dispatch", "revoked in flight", "expired run", "policy failure", "stopped"} {
		t.Run(stage, func(t *testing.T) {
			ctx := t.Context()
			s, access, j, a := readAdmissionFixture(t)
			revoke := func() {
				t.Helper()
				access.Audience = nil
				if _, err := s.SaveModelAccess(ctx, &auth.User{ID: access.OwnerID, Roles: []string{"admin"}}, j.Scope.ClusterID, access); err != nil {
					t.Fatal(err)
				}
			}
			thread := contract.Thread{ID: j.Scope.InvestigationID, ClusterID: j.Scope.ClusterID, OwnerID: j.Scope.ActorID, Data: []byte("{}")}
			if err := s.AdmitThread(ctx, j, &thread, "", 0); err != nil {
				t.Fatal(err)
			}
			if stage == "revoked before claim" {
				revoke()
				if l, err := s.Claim(ctx, "worker", "shared"); !errors.Is(err, contract.ErrDispatchDenied) || l.JobID != "" {
					t.Fatalf("claimed revoked job: %+v, %v", l, err)
				}
				if _, err := s.Claim(ctx, "worker", "shared"); !errors.Is(err, contract.ErrNoJob) {
					t.Fatalf("revoked job blocked queue: %v", err)
				}
				return
			}
			l, err := s.Claim(ctx, "worker", "shared")
			if err != nil {
				t.Fatal(err)
			}
			if stage == "revoked before save" {
				revoke()
				thread.Revision = 1
				if err := s.SaveThread(ctx, thread, l, ""); !errors.Is(err, contract.ErrDispatchDenied) {
					t.Errorf("saved worker state after revocation: %v", err)
				}
				if err := s.SaveConsent(ctx, a.Consent); !errors.Is(err, contract.ErrDispatchDenied) {
					t.Fatalf("saved revoked selection: %v", err)
				}
				return
			}
			if err := s.SaveConsent(ctx, a.Consent); err != nil {
				t.Fatal(err)
			}
			c, err := s.LoadConsent(ctx, j.Scope.ActorID, a.Consent.ID)
			if err != nil || !matchConsent(c, a.Consent) {
				t.Fatalf("read consent round trip: %v", err)
			}
			switch stage {
			case "revoked before dispatch", "expired run":
				if stage == "expired run" {
					if err := s.ExpireAgentRun(ctx, j.Scope); err != nil {
						t.Fatal(err)
					}
				} else {
					revoke()
				}
				if err := s.BeginDispatch(ctx, l, a); !errors.Is(err, contract.ErrDispatchDenied) {
					t.Fatalf("stale authority: %v", err)
				}
				return
			case "policy failure":
				if _, err := s.db.Pool.Exec(ctx, "ALTER TABLE ai_policies RENAME TO unavailable_policy"); err != nil {
					t.Fatal(err)
				}
				if err := s.BeginDispatch(ctx, l, a); err == nil || errors.Is(err, contract.ErrBudgetExceeded) {
					t.Fatalf("policy lookup failure: %v", err)
				}
				return
			}
			bad := a
			bad.Digest[0]++
			if err := s.BeginDispatch(ctx, l, bad); !errors.Is(err, contract.ErrConsentRequired) {
				t.Fatalf("changed digest: %v", err)
			}
			if err := s.BeginDispatch(ctx, l, a); err != nil {
				t.Fatal(err)
			}
			if err := s.CheckDispatch(ctx, l, a); err != nil {
				t.Fatal(err)
			}
			if stage == "revoked in flight" || stage == "stopped" {
				if stage == "stopped" {
					q := j.Scope
					if err := s.StopConsent(ctx, q.ActorID, q.SessionID, q.ClusterID, q.InvestigationID, uuid.NewString()); err != nil {
						t.Fatal(err)
					}
				} else {
					revoke()
				}
				if err := s.CheckDispatch(ctx, l, a); err == nil {
					t.Fatal("live gate accepted revoked request")
				}
				if err := s.EndDispatch(ctx, l, a, contract.Usage{}, "uncertain"); err != nil {
					t.Fatal(err)
				}
				return
			}
			if err := s.EndDispatch(ctx, l, a, contract.Usage{Bytes: 80, BytesKnown: true}, "success"); err != nil {
				t.Fatal(err)
			}
			a.AttemptID = uuid.NewString()
			if err := s.BeginDispatch(ctx, l, a); !errors.Is(err, contract.ErrConsentRequired) {
				t.Fatalf("used consent admitted again: %v", err)
			}
			var accounted bool
			err = s.db.Pool.QueryRow(ctx, `SELECT NOT EXISTS(SELECT FROM ai_budgets)
				AND NOT EXISTS(SELECT FROM ai_export_grants)
				AND (SELECT count(*) FROM ai_reservations)=1
				AND (SELECT count(*) FROM ai_audit_events WHERE action='dispatch' AND phase='outcome')=1
				AND EXISTS(SELECT FROM ai_reservations r JOIN ai_dispatches d USING(attempt_id)
				WHERE d.outcome='success' AND r.settled_at IS NOT NULL AND r.actual_bytes=80
				AND r.actual_input_tokens IS NULL AND r.max_input_tokens=100
				AND r.actual_output_tokens IS NULL AND r.max_output_tokens=100)`).Scan(&accounted)
			if err != nil || !accounted {
				t.Fatalf("read accounting incomplete: %v", err)
			}
		})
	}
}

func TestInteractiveOnly(t *testing.T) {
	s, _, j, a := readAdmissionFixture(t)
	ctx := t.Context()
	j.Pool = "background"
	if _, err := s.Enqueue(ctx, j); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatalf("background read: %v", err)
	}
	j.Pool = "interactive"
	for name, mutate := range map[string]func(*contract.Scope){
		"session":    func(q *contract.Scope) { q.SessionID = "" },
		"policy":     func(q *contract.Scope) { q.PolicyRev++ },
		"assignment": func(q *contract.Scope) { q.AssignmentID = uuid.NewString() },
	} {
		q := j.Scope
		q.InvestigationID, q.AgentPin = uuid.NewString(), uuid.NewString()
		mutate(&q)
		if err := s.SetAgentRun(ctx, q, "", j.Deadline, 1); !errors.Is(err, contract.ErrDispatchDenied) {
			t.Errorf("inconsistent %s pin: %v", name, err)
		}
	}
	for name, mutate := range map[string]func(*contract.Consent){
		"probe":    func(c *contract.Consent) { c.Purpose = "probe" },
		"monitor":  func(c *contract.Consent) { c.Purpose = "monitor" },
		"write":    func(c *contract.Consent) { c.Scope.Intent = "write" },
		"remote":   func(c *contract.Consent) { c.Scope.Tools = []string{"remote"} },
		"reusable": func(c *contract.Consent) { c.Strict = false },
		"dual":     func(c *contract.Consent) { c.GrantID = uuid.NewString() },
	} {
		c := a.Consent
		mutate(&c)
		if err := new(AIStore).SaveConsent(ctx, c); !errors.Is(err, contract.ErrDispatchDenied) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if err := s.AdmitThread(ctx, j, nil, "", 0); err != nil {
		t.Fatal(err)
	}
	l, err := s.Claim(ctx, "worker", "shared")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Reserve(ctx, a.AttemptID, j.Scope, a.Maximum); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Errorf("standalone reservation: %v", err)
	}
	if err := s.BeginTransfer(ctx, l, a.AttemptID); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Errorf("standalone transfer: %v", err)
	}
	if err := s.MarkSubmitted(ctx, l, uuid.NewString()); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatalf("write via read lease: %v", err)
	}
	if err := s.Finish(ctx, l, "waiting"); err != nil {
		t.Fatal(err)
	}
	next := j
	next.ID, next.Scope.AgentPin = uuid.NewString(), uuid.NewString()
	next.Scope.AccessID, next.Scope.AccessRev, next.Scope.ReadPrincipal = "", 0, ""
	if err := s.AdmitHandoff(ctx, next, nil, j.ID, l.Epoch, j.Scope.AgentPin, 1); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatalf("handoff via read lease: %v", err)
	}
}

func consentFixture(t *testing.T) (*AIStore, contract.Lease, contract.DispatchAttempt) {
	t.Helper()
	ctx := t.Context()
	s := aiQueueFixture(t)
	if err := NewClusterStore(s.db.Pool, "").EnsureLocal(ctx, "local", "in-cluster"); err != nil {
		t.Fatal(err)
	}
	policy, err := s.Policies(ctx, "local")
	if err != nil {
		t.Fatal(err)
	}
	job := aiQueueJob("interactive")
	job.Scope.BindingID = policy.BindingID
	job.Scope.RouteID = grantTestRoute(t, s)
	job.Scope.RouteRev = 1
	job.Scope.PolicyRev = 1
	job.Scope.Groups = []string{"old-group"}
	grant := contract.ExportGrant{ID: uuid.NewString(), RouteID: job.Scope.RouteID, RouteRev: 1, Model: job.Scope.Model, AgentID: job.Scope.AgentID, AgentRev: job.Scope.AgentRev, Rules: []contract.Policy{{Effect: "allow", ExpiresAt: job.Scope.ExpiresAt}}}
	policy.Grants = []contract.ExportGrant{grant}
	if err = s.PutPolicies(ctx, "admin", policy); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Enqueue(ctx, job); err != nil {
		t.Fatal(err)
	}
	l, err := s.Claim(ctx, "worker", "shared")
	if err != nil {
		t.Fatal(err)
	}
	c := contract.Consent{ID: uuid.NewString(), JobID: job.ID, GrantID: grant.ID, Purpose: "investigation", Scope: job.Scope, Digest: [32]byte{1}, ExpiresAt: time.Now().UTC().Add(2 * time.Minute)}
	max := contract.Usage{Bytes: 512, BytesKnown: true, InputTokens: 100, InputKnown: true, OutputTokens: 100, OutputKnown: true}
	return s, l, contract.DispatchAttempt{Consent: c, AttemptID: uuid.NewString(), Digest: c.Digest, Maximum: max}
}

func TestAIConsent(t *testing.T) {
	ctx := t.Context()
	s, l, a := consentFixture(t)
	actor := a.Consent.Scope.ActorID
	for _, mutate := range []func(*contract.Consent){
		func(c *contract.Consent) { c.ExpiresAt = time.Now().Add(16 * time.Minute) },
		func(c *contract.Consent) { c.Scope.SessionID = uuid.NewString() },
		func(c *contract.Consent) { c.Scope.ActorID = "another" },
		func(c *contract.Consent) { c.Scope.Fields = []string{"logs"} },
		func(c *contract.Consent) { c.GrantID = uuid.NewString() },
	} {
		bad := a.Consent
		mutate(&bad)
		if err := s.SaveConsent(ctx, bad); err == nil {
			t.Fatal("saved invalid approval")
		}
	}
	if err := s.SaveConsent(ctx, a.Consent); err != nil {
		t.Fatal(err)
	}
	replay := a.Consent
	replay.ExpiresAt = replay.ExpiresAt.Add(time.Minute)
	if err := s.SaveConsent(ctx, replay); err != nil {
		t.Fatal(err)
	}
	replay.Digest[0]++
	if err := s.SaveConsent(ctx, replay); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("changed replay: %v", err)
	}
	c, err := s.LoadConsent(ctx, actor, a.Consent.ID)
	if err != nil || !c.ExpiresAt.Equal(a.Consent.ExpiresAt.Truncate(time.Microsecond)) || len(c.Scope.Groups) != 0 || !contract.SameScope(c.Scope, a.Consent.Scope) {
		t.Fatalf("replayed approval extended or scope changed: %v", err)
	}
	if _, err = s.LoadConsent(ctx, "other", c.ID); err == nil {
		t.Fatal("cross-owner read")
	}
	if err = s.BeginDispatch(ctx, l, a); !errors.Is(err, contract.ErrBudgetExceeded) {
		t.Fatalf("missing budget: %v", err)
	}
	var clean bool
	if err = s.db.Pool.QueryRow(ctx, "SELECT NOT EXISTS(SELECT FROM ai_dispatches) AND NOT EXISTS(SELECT FROM ai_audit_events) AND NOT EXISTS(SELECT FROM ai_reservations) AND NOT EXISTS(SELECT FROM ai_jobs WHERE attempt_id IS NOT NULL)").Scan(&clean); err != nil || !clean {
		t.Fatalf("partial commit: %v", err)
	}
	if err = s.CreateBudget(ctx, contract.Budget{ID: uuid.NewString(), ActorID: actor, StartsAt: time.Now().Add(-time.Hour), EndsAt: time.Now().Add(time.Hour), Calls: 10, Bytes: 9999, Tokens: 9999}); err != nil {
		t.Fatal(err)
	}
	bad := a
	bad.Digest[0]++
	if err = s.BeginDispatch(ctx, l, bad); !errors.Is(err, contract.ErrConsentRequired) {
		t.Fatalf("first payload changed: %v", err)
	}
	for i := range 2 {
		a.AttemptID = uuid.NewString()
		a.Digest[0] = byte(i + 1)
		if err = s.BeginDispatch(ctx, l, a); err != nil {
			t.Fatal(err)
		}
		if err = s.CheckDispatch(ctx, l, a); err != nil {
			t.Fatal(err)
		}
		bad = a
		bad.Digest[0]++
		if err = s.CheckDispatch(ctx, l, bad); err == nil {
			t.Fatal("attempt digest changed")
		}
		if err = s.EndDispatch(ctx, l, bad, a.Maximum, "success"); err == nil {
			t.Fatal("forged outcome")
		}
		if err = s.EndDispatch(ctx, l, a, a.Maximum, "success"); err != nil {
			t.Fatal(err)
		}
		if err = s.EndDispatch(ctx, l, a, a.Maximum, "success"); err == nil {
			t.Fatal("second settlement")
		}
	}
	a.AttemptID = uuid.NewString()
	if err = s.BeginDispatch(ctx, l, a); !errors.Is(err, contract.ErrConsentRequired) {
		t.Fatalf("cumulative bytes exceeded: %v", err)
	}
	events, err := s.ListAudit(ctx, contract.AuditFilter{OperationID: c.ID})
	if err != nil || len(events) != 4 {
		t.Fatalf("audit pairing count %d: %v", len(events), err)
	}
	path := filepath.Join(t.TempDir(), "keys.json")
	replaceAIRing(t, path, ringBoth)
	rotated, err := NewAIStoreWithKeyFile(s.db, "local", path)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := rotated.RewrapJobs(ctx, 2); err != nil || n != 1 {
		t.Fatalf("rotation: %d %v", n, err)
	}
	replaceAIRing(t, path, ringTwo)
	if _, err = rotated.LoadConsent(ctx, actor, c.ID); err != nil {
		t.Fatalf("consent after rotation: %v", err)
	}
}

func TestAIConsentStop(t *testing.T) {
	ctx := t.Context()
	s, l, a := consentFixture(t)
	q := a.Consent.Scope
	op := uuid.NewString()
	queued := aiQueueJob("interactive")
	queued.Scope = q
	other := aiQueueJob("interactive")
	other.Scope = q
	other.Scope.SessionID = uuid.NewString()
	for _, job := range []contract.Job{queued, other} {
		if _, err := s.Enqueue(ctx, job); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.StopConsent(ctx, q.ActorID, "other", q.ClusterID, q.InvestigationID, op); err == nil {
		t.Fatal("stopped another session")
	}
	if err := s.StopConsent(ctx, q.ActorID, q.SessionID, q.ClusterID, q.InvestigationID, op); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveConsent(ctx, a.Consent); err == nil {
		t.Fatal("approval revived stopped job")
	}
	if err := s.BeginDispatch(ctx, l, a); err == nil {
		t.Fatal("sent after stop")
	}
	if err := s.StopConsent(ctx, q.ActorID, q.SessionID, q.ClusterID, q.InvestigationID, uuid.NewString()); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("stop operation alias: %v", err)
	}
	if err := s.Finish(ctx, l, "waiting"); !errors.Is(err, contract.ErrLeaseLost) {
		t.Fatalf("stopped lease could pause again: %v", err)
	}
	if next, err := s.Claim(ctx, "next", "shared"); err != nil || next.JobID != other.ID {
		t.Fatalf("expected only the other session to survive: %+v %v", next, err)
	}
	if id, err := s.Enqueue(ctx, queued); err != nil || id != queued.ID {
		t.Fatalf("original request lost idempotency: %s %v", id, err)
	}
	queued.ID = uuid.NewString()
	if _, err := s.Enqueue(ctx, queued); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatalf("admitted new job for stopped target: %v", err)
	}
	if err := s.StopConsent(ctx, q.ActorID, q.SessionID, q.ClusterID, q.InvestigationID, op); err != nil {
		t.Fatalf("retry after terminal state: %v", err)
	}
	if err := s.StopConsent(ctx, q.ActorID, q.SessionID, q.ClusterID, uuid.NewString(), op); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("operation reused for different target: %v", err)
	}
}

func TestAIConsentStopWrite(t *testing.T) {
	ctx := t.Context()
	s, l, a := consentFixture(t)
	q := a.Consent.Scope
	write := uuid.NewString()
	if err := s.MarkSubmitted(ctx, l, write); err != nil {
		t.Fatal(err)
	}
	if err := s.StopConsent(ctx, q.ActorID, q.SessionID, q.ClusterID, q.InvestigationID, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	var preserved bool
	if err := s.db.Pool.QueryRow(ctx, "SELECT status='running' AND operation_id=$2 FROM ai_jobs WHERE id=$1", l.JobID, write).Scan(&preserved); err != nil || !preserved {
		t.Fatalf("submitted write lost its marker or lease: %v", err)
	}
}

func TestAIConsentStopDuringDispatch(t *testing.T) {
	ctx := t.Context()
	s, l, a := consentFixture(t)
	q := a.Consent.Scope
	if err := s.CreateBudget(ctx, contract.Budget{ID: uuid.NewString(), ActorID: q.ActorID, StartsAt: time.Now().Add(-time.Hour), EndsAt: time.Now().Add(time.Hour), Calls: 10, Bytes: 9999, Tokens: 9999}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveConsent(ctx, a.Consent); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginDispatch(ctx, l, a); err != nil {
		t.Fatal(err)
	}
	if err := s.StopConsent(ctx, q.ActorID, q.SessionID, q.ClusterID, q.InvestigationID, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	if err := s.EndDispatch(ctx, l, a, contract.Usage{BytesKnown: true, InputKnown: true, OutputKnown: true}, "denied"); err != nil {
		t.Fatal(err)
	}
	var settled bool
	if err := s.db.Pool.QueryRow(ctx, `SELECT j.status='canceled' AND j.attempt_id IS NULL
		AND d.outcome='denied' AND r.settled_at IS NOT NULL AND r.actual_bytes=0
		FROM ai_jobs j JOIN ai_consents c ON j.id=c.job_id JOIN ai_dispatches d ON d.consent_id=c.id
		JOIN ai_reservations r ON r.attempt_id=d.attempt_id WHERE j.id=$1`, l.JobID).Scan(&settled); err != nil || !settled {
		t.Fatalf("stopped job not canceled and settled: %v", err)
	}
}

func TestAIConsentRace(t *testing.T) {
	ctx := t.Context()
	s, l, a := consentFixture(t)
	a.Consent.Strict = true
	if err := s.SaveConsent(ctx, a.Consent); err != nil {
		t.Fatal(err)
	}
	q := a.Consent.Scope
	if err := s.CreateBudget(ctx, contract.Budget{ID: uuid.NewString(), ActorID: q.ActorID, StartsAt: time.Now().Add(-time.Hour), EndsAt: time.Now().Add(time.Hour), Calls: 10, Bytes: 9999, Tokens: 9999}); err != nil {
		t.Fatal(err)
	}
	other, err := pgxpool.NewWithConfig(ctx, s.db.Pool.Config())
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	peer := NewAIStore(&DB{Pool: other}, "local", testAIKey)
	b := a
	b.AttemptID = uuid.NewString()
	ch := make(chan error, 1)
	go func() { ch <- peer.BeginDispatch(ctx, l, b) }()
	e1, e2 := s.BeginDispatch(ctx, l, a), <-ch
	if (e1 == nil) == (e2 == nil) {
		t.Fatalf("expected one admission: %v %v", e1, e2)
	}
	if e1 != nil {
		a = b
	}
	if err = s.StopConsent(ctx, q.ActorID, q.SessionID, q.ClusterID, q.InvestigationID, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	if err = s.CheckDispatch(ctx, l, a); err == nil {
		t.Fatal("stop ignored before I/O")
	}
	if err = s.EndDispatch(ctx, l, a, contract.Usage{}, "uncertain"); err != nil {
		t.Fatal(err)
	}
	summary, err := s.UsageSummary(ctx, q.ActorID)
	if err != nil || summary.Attempts != 1 || summary.Uncertain != 1 || summary.Bytes.Reserved != "512" {
		t.Fatalf("hold not retained: %+v %v", summary, err)
	}
	if err = s.Finish(ctx, l, "completed"); err == nil {
		t.Fatal("ambiguous job unfenced")
	}
	events, err := s.ListAudit(ctx, contract.AuditFilter{OperationID: a.Consent.ID})
	if err != nil || len(events) != 2 || events[0].Outcome != "uncertain" {
		t.Fatalf("missing uncertainty audit: %v", err)
	}
}

func TestAIConsentRevalidation(t *testing.T) {
	ctx := t.Context()
	s, l, a := consentFixture(t)
	q := a.Consent.Scope
	bg := aiQueueJob("background")
	bg.Scope = q
	if _, err := s.Enqueue(ctx, bg); err != nil {
		t.Fatal(err)
	}
	invalid := a.Consent
	invalid.JobID = bg.ID
	if err := s.SaveConsent(ctx, invalid); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatalf("background approval: %v", err)
	}
	if err := s.CreateBudget(ctx, contract.Budget{ID: uuid.NewString(), ActorID: q.ActorID, StartsAt: time.Now().Add(-time.Hour), EndsAt: time.Now().Add(time.Hour), Calls: 10, Bytes: 9999, Tokens: 9999}); err != nil {
		t.Fatal(err)
	}
	for _, purpose := range []string{"probe", "investigation"} {
		a.Consent.Purpose = purpose
		a.Consent.Strict = purpose == "investigation"
		a.Consent.ID = uuid.NewString()
		if err := s.SaveConsent(ctx, a.Consent); err != nil {
			t.Fatal(err)
		}
		if err := s.BeginDispatch(ctx, l, a); err != nil {
			t.Fatal(err)
		}
		for _, sql := range []string{`UPDATE ai_dispatches SET digest=decode(repeat('01',32),'hex')`, `UPDATE ai_consents SET policy_revision=policy_revision+1`} {
			if _, err := s.db.Pool.Exec(ctx, sql); !isPgError(err, "P0001") {
				t.Fatalf("immutable metadata: %v", err)
			}
		}
		if err := s.EndDispatch(ctx, l, a, contract.Usage{BytesKnown: true, InputKnown: true, OutputKnown: true}, "denied"); err != nil {
			t.Fatal(err)
		}
		a.AttemptID = uuid.NewString()
		if err := s.BeginDispatch(ctx, l, a); !errors.Is(err, contract.ErrConsentRequired) {
			t.Fatalf("%s replay after denial: %v", purpose, err)
		}
	}
	a.Consent.ID = uuid.NewString()
	if err := s.SaveConsent(ctx, a.Consent); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginDispatch(ctx, l, a); err != nil {
		t.Fatal(err)
	}
	policy, err := s.Policies(ctx, "local")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.PutPolicies(ctx, "admin", policy); err != nil {
		t.Fatal(err)
	}
	if err = s.CheckDispatch(ctx, l, a); !errors.Is(err, contract.ErrConsentRequired) {
		t.Fatalf("old policy accepted: %v", err)
	}
	if _, err = s.db.Pool.Exec(ctx, `DELETE FROM clusters WHERE id='local'`); err != nil {
		t.Fatal(err)
	}
	if err = NewClusterStore(s.db.Pool, "").EnsureLocal(ctx, "local", "in-cluster"); err != nil {
		t.Fatal(err)
	}
	if err = s.CheckDispatch(ctx, l, a); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatalf("replacement registration accepted: %v", err)
	}
}

func TestAIConsentLeaseLoss(t *testing.T) {
	ctx := t.Context()
	s, l, a := consentFixture(t)
	q := a.Consent.Scope
	if err := s.CreateBudget(ctx, contract.Budget{ID: uuid.NewString(), ActorID: q.ActorID, StartsAt: time.Now().Add(-time.Hour), EndsAt: time.Now().Add(time.Hour), Calls: 10, Bytes: 9999, Tokens: 9999}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveConsent(ctx, a.Consent); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginDispatch(ctx, l, a); err != nil {
		t.Fatal(err)
	}
	if err := s.Settle(ctx, a.AttemptID, a.Maximum); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("standalone settlement bypassed atomic dispatch: %v", err)
	}
	if _, err := s.db.Pool.Exec(ctx, `UPDATE ai_jobs SET lease_until=clock_timestamp()-interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckDispatch(ctx, l, a); !errors.Is(err, contract.ErrLeaseLost) {
		t.Fatalf("expired worker: %v", err)
	}
	if _, err := s.Claim(ctx, "replacement", "shared"); !errors.Is(err, contract.ErrNoJob) {
		t.Fatalf("unsafe retry: %v", err)
	}
	if err := s.EndDispatch(ctx, l, a, a.Maximum, "success"); !errors.Is(err, contract.ErrLeaseLost) {
		t.Fatalf("late success: %v", err)
	}
	var fenced bool
	if err := s.db.Pool.QueryRow(ctx, `SELECT j.status='uncertain' AND d.outcome='uncertain' AND r.actual_bytes IS NULL
	    FROM ai_jobs j JOIN ai_dispatches d USING(attempt_id) JOIN ai_reservations r USING(attempt_id) WHERE j.id=$1`, l.JobID).Scan(&fenced); err != nil || !fenced {
		t.Fatalf("uncertain result lost its hold: %t %v", fenced, err)
	}
}

// Changing a grant while admission waits for budget capacity must roll back
// the entire attempt, including strict approval consumption.
func TestAIConsentBudgetRace(t *testing.T) {
	ctx := t.Context()
	s, l, a := consentFixture(t)
	a.Consent.Strict = true
	if err := s.SaveConsent(ctx, a.Consent); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateBudget(ctx, contract.Budget{ID: uuid.NewString(), ActorID: a.Consent.Scope.ActorID, StartsAt: time.Now().Add(-time.Hour), EndsAt: time.Now().Add(time.Hour), Calls: 1, Bytes: 9999, Tokens: 9999}); err != nil {
		t.Fatal(err)
	}
	blocker, err := s.db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback(ctx)
	if _, err = blocker.Exec(ctx, "SELECT 1 FROM ai_budgets FOR UPDATE"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.BeginDispatch(ctx, l, a) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var blocked bool
		if err = blocker.QueryRow(ctx, `SELECT EXISTS(SELECT FROM pg_locks WHERE NOT granted
		    AND pg_backend_pid()=ANY(pg_blocking_pids(pid)))`).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("dispatch failed to reach the budget lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err = blocker.Exec(ctx, "UPDATE ai_policies SET revision=revision+1"); err != nil {
		t.Fatal(err)
	}
	if err = blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err = <-done; !errors.Is(err, contract.ErrConsentRequired) {
		t.Fatalf("accepted stale policy after budget lock: %v", err)
	}
	var clean bool
	if err = s.db.Pool.QueryRow(ctx, `SELECT NOT EXISTS(SELECT FROM ai_dispatches) AND NOT EXISTS(SELECT FROM ai_audit_events)
	    AND NOT EXISTS(SELECT FROM ai_reservations) AND NOT EXISTS(SELECT FROM ai_jobs WHERE attempt_id IS NOT NULL)`).Scan(&clean); err != nil || !clean {
		t.Fatalf("partial attempt after stale policy: %v", err)
	}
}

func TestAIConsentCrash(t *testing.T) {
	ctx := t.Context()
	s, l, a := consentFixture(t)
	a.Consent.Strict = true
	q := a.Consent.Scope
	if err := s.CreateBudget(ctx, contract.Budget{ID: uuid.NewString(), ActorID: q.ActorID, StartsAt: time.Now().Add(-time.Hour), EndsAt: time.Now().Add(time.Hour), Calls: 1, Bytes: 9999, Tokens: 9999}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveConsent(ctx, a.Consent); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginDispatch(ctx, l, a); err != nil {
		t.Fatal(err)
	}
	// Simulate downtime beyond audit retention. Maintenance may run before
	// the next claim, so pending dispatches must retain their audit parents.
	if _, err := s.db.Pool.Exec(ctx, `UPDATE ai_jobs SET lease_until=now()-interval '1 second';
	    UPDATE ai_audit_events SET occurred_at=now()-interval '100 days'`); err != nil {
		t.Fatal(err)
	}
	if n, err := s.PruneAudit(ctx, 10); err != nil || n != 0 {
		t.Fatalf("pruned pending dispatch: %d %v", n, err)
	}
	for range 2 {
		if _, err := s.Claim(ctx, "replacement", "shared"); !errors.Is(err, contract.ErrNoJob) {
			t.Fatalf("unsafe replay: %v", err)
		}
	}
	var closed bool
	if err := s.db.Pool.QueryRow(ctx, `SELECT j.status='uncertain' AND d.outcome='uncertain' AND d.completed_at IS NOT NULL
	    FROM ai_jobs j JOIN ai_dispatches d USING(attempt_id) WHERE j.id=$1`, l.JobID).Scan(&closed); err != nil || !closed {
		t.Fatalf("pending after recovery: %t %v", closed, err)
	}
	events, err := s.ListAudit(ctx, contract.AuditFilter{OperationID: a.Consent.ID})
	if err != nil || len(events) != 2 || events[0].Outcome != "uncertain" || events[0].AttemptID != a.AttemptID {
		t.Fatalf("missing paired outcome: %v", err)
	}
	summary, err := s.UsageSummary(ctx, q.ActorID)
	if err != nil || summary.Attempts != 1 || summary.Pending != 0 || summary.Uncertain != 1 || summary.Bytes.Reserved != "512" {
		t.Fatalf("unexpected crash hold: %+v %v", summary, err)
	}
}

func TestAIConsentWake(t *testing.T) {
	ctx := t.Context()
	s, l, a := consentFixture(t)
	for _, before := range []bool{true, false} {
		a.Consent.ID = uuid.NewString()
		if before {
			if err := s.SaveConsent(ctx, a.Consent); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.Finish(ctx, l, "waiting"); err != nil {
			t.Fatal(err)
		}
		if !before {
			if err := s.SaveConsent(ctx, a.Consent); err != nil {
				t.Fatal(err)
			}
		}
		next, err := s.Claim(ctx, "next", "shared")
		if err != nil || next.JobID != l.JobID || next.Epoch != l.Epoch+1 {
			t.Fatalf("approval before pause %t: %+v %v", before, next, err)
		}
		l = next
	}
	if err := s.SaveConsent(ctx, a.Consent); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, l, "waiting"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Claim(ctx, "duplicate", "shared"); !errors.Is(err, contract.ErrNoJob) {
		t.Fatalf("duplicate approval woke job: %v", err)
	}
	a.Consent.ID = uuid.NewString()
	if err := s.SaveConsent(ctx, a.Consent); err != nil {
		t.Fatal(err)
	}
	next, err := s.Claim(ctx, "worker", "shared")
	if err != nil {
		t.Fatal(err)
	}
	a.Consent.ID = uuid.NewString()
	if err := s.SaveConsent(ctx, a.Consent); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateBudget(ctx, contract.Budget{ID: uuid.NewString(), ActorID: a.Consent.Scope.ActorID, StartsAt: time.Now().Add(-time.Hour), EndsAt: time.Now().Add(time.Hour), Calls: 1, Bytes: 9999, Tokens: 9999}); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginDispatch(ctx, next, a); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveConsent(ctx, a.Consent); err != nil {
		t.Fatalf("exact replay during dispatch: %v", err)
	}
	fresh := a.Consent
	fresh.ID = uuid.NewString()
	if err := s.SaveConsent(ctx, fresh); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("new approval during dispatch: %v", err)
	}
	var persisted bool
	if err := s.db.Pool.QueryRow(ctx, "SELECT EXISTS(SELECT FROM ai_consents WHERE id=$1)", fresh.ID).Scan(&persisted); err != nil || persisted {
		t.Fatalf("conflicting approval persisted: %v %v", persisted, err)
	}
	if err := s.EndDispatch(ctx, next, a, a.Maximum, "success"); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, next, "waiting"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Claim(ctx, "duplicate", "shared"); !errors.Is(err, contract.ErrNoJob) {
		t.Fatalf("dispatch left stale wake: %v", err)
	}
	if err := s.SaveConsent(ctx, fresh); err != nil {
		t.Fatalf("retry after settlement: %v", err)
	}
	if resumed, err := s.Claim(ctx, "resumed", "shared"); err != nil || resumed.JobID != l.JobID {
		t.Fatalf("retry did not wake paused job: %+v %v", resumed, err)
	}
}

func TestAIConsentWakeCapacity(t *testing.T) {
	ctx := t.Context()
	s, l, a := consentFixture(t)
	for range 20 {
		if _, err := s.Enqueue(ctx, aiQueueJob("background")); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Finish(ctx, l, "waiting"); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveConsent(ctx, a.Consent); err != nil {
		t.Fatal(err)
	}
	var queued int
	if err := s.db.Pool.QueryRow(ctx, "SELECT count(*) FROM ai_jobs WHERE status='queued'").Scan(&queued); err != nil || queued != 20 {
		t.Fatalf("queued=%d: %v", queued, err)
	}
	next, err := s.Claim(ctx, "worker", "shared")
	if err != nil || next.JobID != l.JobID {
		t.Fatalf("lost wake under full queue: %+v %v", next, err)
	}
	if _, err := s.Claim(ctx, "second", "shared"); !errors.Is(err, contract.ErrNoJob) {
		t.Fatalf("exceeded one active job: %v", err)
	}
	if err := s.Finish(ctx, next, "waiting"); err != nil {
		t.Fatal(err)
	}
	// Free one of the 20 queued slots while keeping all 21 active slots full.
	bg, err := s.Claim(ctx, "background", "shared")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, bg, "waiting"); err != nil {
		t.Fatal(err)
	}
	a.Consent.ID = uuid.NewString()
	if err := s.SaveConsent(ctx, a.Consent); err != nil {
		t.Fatal(err)
	}
	q := a.Consent.Scope
	fresh := aiQueueJob("interactive")
	if _, err := s.Enqueue(ctx, fresh); !errors.Is(err, contract.ErrQueueFull) {
		t.Fatalf("expected full active queue before Stop: %v", err)
	}
	if err := s.StopConsent(ctx, q.ActorID, q.SessionID, q.ClusterID, q.InvestigationID, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimScheduled(ctx, "blocked", "shared", func() bool { return false }); !errors.Is(err, contract.ErrNoJob) {
		t.Fatalf("stopped approval woke job: %v", err)
	}
	if _, err := s.Enqueue(ctx, fresh); err != nil {
		t.Fatalf("Stop did not free queue capacity: %v", err)
	}
}

func TestAIAgentRunBytes(t *testing.T) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	s, l, base := consentFixture(t)
	must(s.Finish(ctx, l, "completed"))
	must(s.ConfigurePools(ctx, 2, 0, 0))
	q := base.Consent.Scope
	q.AgentPin = uuid.NewString()
	q.MaxBytes = 4096
	deadline := time.Now().UTC().Add(time.Minute).Truncate(time.Microsecond)
	must(s.SetAgentRun(ctx, q, "", deadline, 1))
	must(s.CreateBudget(ctx, contract.Budget{ID: uuid.NewString(), ActorID: q.ActorID, StartsAt: time.Now().Add(-time.Hour), EndsAt: time.Now().Add(time.Hour), Calls: 10, Bytes: 65536, Tokens: 9999}))
	job := func() (contract.Lease, contract.DispatchAttempt) {
		t.Helper()
		j := aiQueueJob("interactive")
		j.Scope = q
		_, err := s.Enqueue(ctx, j)
		must(err)
		lease, err := s.Claim(ctx, uuid.NewString(), "shared")
		must(err)
		a := base
		a.Consent.ID = uuid.NewString()
		a.Consent.Scope = q
		a.Consent.JobID = j.ID
		a.AttemptID = uuid.NewString()
		must(s.SaveConsent(ctx, a.Consent))
		return lease, a
	}
	first, a := job()
	a.Maximum.Bytes = 4096
	must(s.BeginDispatch(ctx, first, a))
	actual := a.Maximum
	actual.Bytes = 3072
	must(s.EndDispatch(ctx, first, a, actual, "success"))
	must(s.Finish(ctx, first, "completed"))
	previous := q.AgentPin
	q.AgentID = "sre"
	q.AgentPin = uuid.NewString()
	must(s.SetAgentRun(ctx, q, previous, deadline, 1))
	second, b := job()
	b.Maximum.Bytes = 2048
	if err := s.BeginDispatch(ctx, second, b); !errors.Is(err, contract.ErrBudgetExceeded) {
		t.Fatal("handoff reset spent bytes", err)
	}
	// The two new jobs race for the remaining KiB. The first reservation
	// must count even before settlement, regardless of consent ID.
	third, c := job()
	b.Maximum.Bytes, c.Maximum.Bytes = 1024, 1024
	results := make(chan error, 2)
	go func() { results <- s.BeginDispatch(ctx, second, b) }()
	go func() { results <- s.BeginDispatch(ctx, third, c) }()
	x, y := <-results, <-results
	if x != nil {
		x, y = y, x
	}
	if x != nil || !errors.Is(y, contract.ErrBudgetExceeded) {
		t.Fatal("concurrent jobs overspent run", x, y)
	}
}
