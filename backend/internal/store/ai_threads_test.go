package store

import (
	"bytes"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestAIThreadsMigration(t *testing.T) {
	ctx := t.Context()
	m, pool := migrationScratchDB(t)
	url := withDatabase(t, migrationTestBaseURL(t), pool.Config().ConnConfig.Database)
	if err := m.Migrate(52); err != nil {
		t.Fatal(err)
	}
	if err := m.Migrate(53); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIThreadsMigration(ctx, url); err != nil {
		t.Fatal(err)
	}
	if v, dirty, err := m.Version(); err != nil || dirty || v != 52 || columnExists(t, pool, "ai_threads", "id") {
		t.Fatalf("rollback version %d dirty %t: %v", v, dirty, err)
	}
	if err := m.Migrate(53); err != nil {
		t.Fatal(err)
	}
	s := NewAIStore(&DB{Pool: pool}, "local", testAIKey)
	row := contract.Thread{ID: uuid.NewString(), OwnerID: "actor", ClusterID: "local", Data: []byte("{}")}
	if err := s.SaveThread(ctx, row, contract.Lease{}, ""); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIThreadsMigration(ctx, url); !isPgError(err, "P0001") {
		t.Fatalf("retained history guard: %v", err)
	}
	if v, dirty, err := m.Version(); err != nil || dirty || v != 53 {
		t.Fatalf("refused rollback version %d dirty %t: %v", v, dirty, err)
	}
	// Version 53 predates the quota marker read by LoadThread.
	var c []byte
	var version int
	if err := pool.QueryRow(ctx, "SELECT revision,expires_at,ciphertext,key_version FROM ai_threads WHERE id=$1", row.ID).Scan(&row.Revision, &row.ExpiresAt, &c, &version); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Open(threadBinding(row), c, version); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteThread(ctx, row.OwnerID, row.ClusterID, row.ID, 1); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"investigation.create", "investigation.message", "investigation.handoff", "investigation.delete"} {
		if _, err := pool.Exec(ctx, `INSERT INTO ai_audit_events(actor_id,attempt_id,operation_id,action,phase) VALUES('actor',gen_random_uuid(),gen_random_uuid(),$1,'attempt')`, action); err != nil {
			t.Fatal(err)
		}
	}
	if err := RollbackAIThreadsMigration(ctx, url); !isPgError(err, "P0001") {
		t.Fatalf("retained actions guard: %v", err)
	}
}

func TestAIPrivateThreads(t *testing.T) {
	s, ctx := aiQueueFixture(t), t.Context()
	row := contract.Thread{ID: uuid.NewString(), OwnerID: "actor", ClusterID: "local", Data: []byte(`{"prompt":"private diagnostic"}`), ExpiresAt: time.Now().AddDate(1, 0, 0)}
	var lease contract.Lease
	if err := s.SaveThread(ctx, row, lease, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveThread(ctx, row, lease, ""); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("duplicate: %v", err)
	}
	var ciphertext []byte
	var fixed bool
	if err := s.db.Pool.QueryRow(ctx, `SELECT ciphertext,expires_at-created_at=interval '720 hours' FROM ai_threads`).Scan(&ciphertext, &fixed); err != nil || !fixed || bytes.Contains(ciphertext, []byte("private diagnostic")) {
		t.Fatalf("retention or plaintext: %v", err)
	}
	for _, wrong := range [][2]string{{"other", "local"}, {"actor", "remote"}} {
		owner, cluster := wrong[0], wrong[1]
		if _, err := s.LoadThread(ctx, owner, cluster, row.ID); !errors.Is(err, contract.ErrNoJob) {
			t.Fatalf("cross-scope load: %v", err)
		}
		if ids, err := s.ListThreadIDs(ctx, owner, cluster); err != nil || len(ids) != 0 {
			t.Fatalf("cross-scope list: %v", err)
		}
		if err := s.DeleteThread(ctx, owner, cluster, row.ID, 1); !errors.Is(err, contract.ErrConflict) {
			t.Fatalf("cross-scope delete: %v", err)
		}
		other := row
		other.OwnerID, other.ClusterID, other.Revision = owner, cluster, 1
		if err := s.SaveThread(ctx, other, lease, ""); !errors.Is(err, contract.ErrConflict) {
			t.Fatalf("cross-scope write: %v", err)
		}
	}
	loaded, err := s.LoadThread(ctx, row.OwnerID, row.ClusterID, row.ID)
	if err != nil || loaded.Revision != 1 || !bytes.Equal(loaded.Data, row.Data) {
		t.Fatalf("first load: %v", err)
	}
	loaded.Data = []byte(`{"message":"updated"}`)
	if err := s.SaveThread(ctx, loaded, lease, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveThread(ctx, loaded, lease, ""); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("stale update: %v", err)
	}
	if err := s.DeleteThread(ctx, row.OwnerID, row.ClusterID, row.ID, 1); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("stale delete: %v", err)
	}
	updated, err := s.LoadThread(ctx, row.OwnerID, row.ClusterID, row.ID)
	if err != nil || updated.Revision != 2 || !bytes.Equal(updated.Data, loaded.Data) || !updated.ExpiresAt.Equal(loaded.ExpiresAt) {
		t.Fatalf("second load: %v", err)
	}
	if _, err := s.db.Pool.Exec(ctx, "UPDATE ai_threads SET ciphertext=$1", ciphertext); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadThread(ctx, row.OwnerID, row.ClusterID, row.ID); !errors.Is(err, errAIRecord) {
		t.Fatalf("replayed revision: %v", err)
	}
	if err := s.DeleteThread(ctx, row.OwnerID, row.ClusterID, row.ID, 2); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveThread(ctx, updated, lease, ""); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("recreated deleted thread: %v", err)
	}
	row.ID = uuid.NewString()
	if err := s.SaveThread(ctx, row, lease, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Pool.Exec(ctx, `UPDATE ai_threads SET created_at=created_at-interval '744 hours', expires_at=expires_at-interval '744 hours'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadThread(ctx, row.OwnerID, row.ClusterID, row.ID); !errors.Is(err, contract.ErrNoJob) {
		t.Fatalf("expired load: %v", err)
	}
	if ids, err := s.ListThreadIDs(ctx, row.OwnerID, row.ClusterID); err != nil || len(ids) != 0 {
		t.Fatalf("expired list: %v", err)
	}
	row.Revision = 1
	if err := s.SaveThread(ctx, row, lease, ""); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("revived expired thread: %v", err)
	}
	if err := s.PurgeThreads(ctx); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.db.Pool.QueryRow(ctx, "SELECT count(*) FROM ai_threads").Scan(&n); err != nil || n != 0 {
		t.Fatalf("retained %d: %v", n, err)
	}
}

func TestAIThreadLease(t *testing.T) {
	s, ctx := aiQueueFixture(t), t.Context()
	job := aiQueueJob("interactive")
	a := job.Scope
	row := contract.Thread{ID: a.InvestigationID, OwnerID: a.ActorID, ClusterID: a.ClusterID, Data: []byte("{}")}
	if err := s.SaveThread(ctx, row, contract.Lease{}, ""); err != nil {
		t.Fatal(err)
	}
	row.Revision = 1
	if _, err := s.Enqueue(ctx, job); err != nil {
		t.Fatal(err)
	}
	lease, err := s.Claim(ctx, "worker", "shared")
	if err != nil {
		t.Fatal(err)
	}
	other := row
	other.ID, other.Revision = uuid.NewString(), 0
	if err := s.SaveThread(ctx, other, contract.Lease{}, ""); err != nil {
		t.Fatal(err)
	}
	other.Revision = 1
	if err := s.SaveThread(ctx, other, lease, ""); !errors.Is(err, contract.ErrLeaseLost) {
		t.Fatalf("unrelated lease: %v", err)
	}
	if err := s.SaveThread(ctx, row, lease, ""); err != nil {
		t.Fatal(err)
	}
	row.Revision++
	id := uuid.NewString()
	if _, err := s.db.Pool.Exec(ctx, `INSERT INTO ai_reservations(attempt_id,actor_id,cluster_id,binding_id,route_id,route_revision,agent_id,agent_revision,model,policy_revision,max_bytes,max_input_tokens,max_output_tokens)
        VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,100,100,100)`, id, a.ActorID, a.ClusterID, a.BindingID, a.RouteID, a.RouteRev, a.AgentID, a.AgentRev, a.Model, a.PolicyRev); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginTransfer(ctx, lease, id); err != nil {
		t.Fatal(err)
	}
	for _, attempt := range []string{"", uuid.NewString()} {
		if err := s.SaveThread(ctx, row, lease, attempt); !errors.Is(err, contract.ErrLeaseLost) {
			t.Fatalf("wrong attempt: %v", err)
		}
	}
	if err := s.SaveThread(ctx, row, lease, id); err != nil {
		t.Fatal(err)
	}
	row.Revision++
	if _, err := s.db.Pool.Exec(ctx, "UPDATE ai_jobs SET lease_until=clock_timestamp()-interval '1 second'"); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveThread(ctx, row, lease, id); !errors.Is(err, contract.ErrLeaseLost) {
		t.Fatalf("expired lease: %v", err)
	}
}

func TestAIThreadRotation(t *testing.T) {
	old, ctx := aiQueueFixture(t), t.Context()
	row := contract.Thread{ID: uuid.NewString(), OwnerID: "actor", ClusterID: "local", Data: []byte("{}")}
	if err := old.SaveThread(ctx, row, contract.Lease{}, ""); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "keys.json")
	replaceAIRing(t, path, ringBoth)
	s, err := NewAIStoreWithKeyFile(old.db, "local", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Pool.Exec(ctx, "UPDATE ai_threads SET cluster_id='other'"); err != nil {
		t.Fatal(err)
	}
	if n, err := s.RewrapJobs(ctx, 1); n != 0 || !errors.Is(err, errAIRecord) {
		t.Fatalf("misbound rewrap: %d, %v", n, err)
	}
	if _, err := s.db.Pool.Exec(ctx, "UPDATE ai_threads SET cluster_id='local'"); err != nil {
		t.Fatal(err)
	}
	if n, err := s.RewrapJobs(ctx, 1); n != 1 || err != nil {
		t.Fatalf("rotation: %d, %v", n, err)
	}
	replaceAIRing(t, path, ringTwo)
	loaded, err := s.LoadThread(ctx, row.OwnerID, row.ClusterID, row.ID)
	if err != nil || loaded.Revision != 1 || !bytes.Equal(loaded.Data, row.Data) {
		t.Fatalf("rotated thread: %v", err)
	}
	if err := old.SaveThread(ctx, loaded, contract.Lease{}, ""); err == nil {
		t.Fatal("stale key accepted")
	}
}

func TestAIThreadCapacity(t *testing.T) {
	s, ctx := aiQueueFixture(t), t.Context()
	row := contract.Thread{ID: uuid.NewString(), OwnerID: "actor", ClusterID: "local", Data: bytes.Repeat([]byte(" "), 1<<20)}
	row.Data[0] = '0'
	row.Data = append(row.Data, ' ')
	if err := s.SaveThread(ctx, row, contract.Lease{}, ""); !errors.Is(err, contract.ErrInvalidJob) {
		t.Fatalf("oversized: %v", err)
	}
	row.Data = row.Data[:1<<20]
	if err := s.SaveThread(ctx, row, contract.Lease{}, ""); err != nil {
		t.Fatal(err)
	}
	row.Data = []byte("{}")
	for i := 1; i < maxPrivateThreads; i++ {
		row.ID = uuid.NewString()
		if err := s.SaveThread(ctx, row, contract.Lease{}, ""); err != nil {
			t.Fatal(err)
		}
	}
	if ids, err := s.ListThreadIDs(ctx, row.OwnerID, row.ClusterID); err != nil || len(ids) != maxPrivateThreads || ids[0] != row.ID {
		t.Fatalf("list: %d, %v", len(ids), err)
	}
	row.ID = uuid.NewString()
	if err := s.SaveThread(ctx, row, contract.Lease{}, ""); !errors.Is(err, contract.ErrQueueFull) {
		t.Fatalf("capacity: %v", err)
	}
}

func TestAIInvestigationModel(t *testing.T) {
	s, ctx := aiQueueFixture(t), t.Context()
	route := grantTestRoute(t, s)
	if err := ImportAIModel(ctx, s.db.Pool, AIModelReport{ConnectionID: route, ConnectionRevision: 1, Kind: "litellm", Model: "model", Streaming: new(true), ObservedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	got, err := s.InvestigationModel(ctx, route, 1, "model")
	if err != nil || got.Model != "model" || got.RouteID != route || got.RouteRev != 1 || got.Streaming == nil || !*got.Streaming || got.Tools != nil {
		t.Fatalf("lookup: %v", err)
	}
	if _, err := s.InvestigationModel(ctx, route, 2, "model"); err == nil {
		t.Fatal("wrong revision")
	}
	if _, err := s.InvestigationModel(ctx, route, 1, "other"); err == nil {
		t.Fatal("wrong model")
	}
	if _, err := s.db.Pool.Exec(ctx, "DELETE FROM ai_credentials WHERE connection_id=$1", route); err != nil {
		t.Fatal(err)
	}
	if _, err := s.InvestigationModel(ctx, route, 1, "model"); err == nil {
		t.Fatal("missing credential")
	}
}
