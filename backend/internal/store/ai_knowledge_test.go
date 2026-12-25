package store

import (
	"bytes"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/knowledge"
)

func knowledgeFixture(t *testing.T, s *AIStore) knowledge.Memory {
	t.Helper()
	if err := NewClusterStore(s.db.Pool, "").EnsureLocal(t.Context(), "local", "in-cluster"); err != nil {
		t.Fatal(err)
	}
	p, err := s.Policies(t.Context(), "local")
	if err != nil {
		t.Fatal(err)
	}
	return knowledge.Memory{
		ID: uuid.NewString(), Kind: "runbook", OwnerID: "owner",
		ClusterID: p.ClusterID, Generation: p.Generation, BindingID: p.BindingID,
		Audience: knowledge.Audience{Users: []string{"reader"}, Groups: []string{"ops"}},
		Content:  "secret runbook", ObservedAt: time.Now(),
	}
}

func remoteKnowledgeFixture(t *testing.T, s *AIStore) knowledge.Memory {
	t.Helper()
	m := knowledgeFixture(t, s)
	if _, err := s.db.Pool.Exec(t.Context(), `INSERT INTO clusters(id,name,api_server_url,auth_data)
		VALUES ('remote','remote','https://cluster.invalid','{}')`); err != nil {
		t.Fatal(err)
	}
	p, err := s.Policies(t.Context(), "remote")
	if err != nil {
		t.Fatal(err)
	}
	m.ClusterID, m.Generation, m.BindingID = p.ClusterID, p.Generation, p.BindingID
	return m
}

func TestAIKnowledgeRegistrationDeletion(t *testing.T) {
	s, ctx := aiQueueFixture(t), t.Context()
	local, err := s.PutKnowledge(ctx, knowledgeFixture(t, s))
	if err != nil {
		t.Fatal(err)
	}
	baseline, _, err := s.AIContentUsage(ctx)
	if err != nil || baseline == 0 {
		t.Fatal("missing local quota charge", err)
	}
	remote, err := s.PutKnowledge(ctx, remoteKnowledgeFixture(t, s))
	if err != nil {
		t.Fatal(err)
	}
	if err := NewClusterStore(s.db.Pool, "").Delete(ctx, remote.ClusterID); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := s.db.Pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM ai_knowledge WHERE id=$1)
		+ (SELECT count(*) FROM ai_knowledge_content WHERE id=$1)`, remote.ID).Scan(&rows); err != nil || rows != 0 {
		t.Fatal("orphaned records", rows, err)
	}
	if used, _, err := s.AIContentUsage(ctx); err != nil || used != baseline {
		t.Fatal("orphaned quota", used, baseline, err)
	}
	if _, err := s.LoadKnowledge(ctx, local); err != nil {
		t.Fatal("lost local record", err)
	}
	replacement := remoteKnowledgeFixture(t, s)
	remote.Revision, remote.ID = 0, uuid.NewString()
	if _, err := s.PutKnowledge(ctx, remote); !errors.Is(err, contract.ErrConflict) {
		t.Fatal("deleted registration", err)
	}
	remote.BindingID = local.BindingID
	if _, err := s.PutKnowledge(ctx, remote); !errors.Is(err, contract.ErrConflict) {
		t.Fatal("wrong cluster binding", err)
	}
	if _, err := s.db.Pool.Exec(ctx, "UPDATE ai_knowledge SET binding_id=$1 WHERE id=$2", replacement.BindingID, local.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.KnowledgeMeta(ctx, local.ClusterID, local.ID); !errors.Is(err, errAIRecord) {
		t.Fatal("accepted tampered registration", err)
	}
	if _, err := s.LoadKnowledge(ctx, local); !errors.Is(err, contract.ErrNoJob) {
		t.Fatal("loaded body after binding changed", err)
	}
}

func TestAIKnowledgePublication(t *testing.T) {
	s, ctx := aiQueueFixture(t), t.Context()
	m := knowledgeFixture(t, s)
	e := contract.AuditEntry{AttemptID: uuid.NewString(), OperationID: m.ID, ActorID: m.OwnerID, ClusterID: m.ClusterID, Action: "knowledge.write", Phase: "attempt"}
	if err := s.Record(ctx, e); err != nil {
		t.Fatal(err)
	}
	e.Phase, e.Verdict, e.Outcome, e.Target = "outcome", "allow", "success", m.ID+"/1"
	// The missing parent forces PostgreSQL to reject the outcome, after
	// insert of both encrypted rows. Neither row may survive the rollback.
	bad := e
	bad.AttemptID = uuid.NewString()
	if _, err := s.PublishKnowledge(ctx, m, bad, s); !isPgError(err, "23503") {
		t.Fatalf("wanted the audit foreign key violation, got %v", err)
	}
	if _, err := s.KnowledgeMeta(ctx, m.ClusterID, m.ID); !errors.Is(err, contract.ErrNoJob) {
		t.Fatalf("publication without an outcome: %v", err)
	}
	if _, err := s.PublishKnowledge(ctx, m, e, s); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteKnowledge(ctx, m.ClusterID, m.OwnerID, m.ID, 1); err != nil {
		t.Fatal(err)
	}
	if err := s.PurgeKnowledge(ctx); err != nil {
		t.Fatal(err)
	}
	e.AttemptID, e.Phase, e.Outcome, e.Target = uuid.NewString(), "attempt", "", ""
	if err := s.Record(ctx, e); err != nil {
		t.Fatal(err)
	}
	e.Phase, e.Outcome, e.Target = "outcome", "success", m.ID+"/1"
	if _, err := s.PublishKnowledge(ctx, m, e, s); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("replay after purge: %v", err)
	}
}

func TestAIKnowledgeMigration(t *testing.T) {
	m, pool := migrationScratchDB(t)
	ctx := t.Context()
	url := withDatabase(t, migrationTestBaseURL(t), pool.Config().ConnConfig.Database)
	for _, v := range []uint{59, 60} {
		if err := m.Migrate(v); err != nil {
			t.Fatal(err)
		}
	}
	if err := RollbackAIKnowledgeMigration(ctx, url); err != nil {
		t.Fatal(err)
	}
	if v, dirty, err := m.Version(); v != 59 || dirty || err != nil || columnExists(t, pool, "ai_knowledge", "id") {
		t.Fatal(v, dirty, err)
	}
	if err := m.Migrate(61); err != nil {
		t.Fatal(err)
	}
	s := NewAIStore(&DB{Pool: pool}, "local", testAIKey)
	item, err := s.PutKnowledge(ctx, knowledgeFixture(t, s))
	if err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIAnalysisMigration(ctx, url); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIKnowledgeMigration(ctx, url); !isPgError(err, "P0001") {
		t.Fatal("discarded saved knowledge", err)
	}
	if err := s.DeleteKnowledge(ctx, "local", "owner", item.ID, 1); err != nil {
		t.Fatal(err)
	}
	if err := s.PurgeKnowledge(ctx); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"knowledge.read", "knowledge.write"} {
		if _, err := pool.Exec(ctx, `INSERT INTO ai_audit_events(actor_id,attempt_id,operation_id,action,phase) VALUES('owner',gen_random_uuid(),gen_random_uuid(),$1,'attempt')`, action); err != nil {
			t.Fatal(err)
		}
	}
	if err := RollbackAIKnowledgeMigration(ctx, url); !isPgError(err, "P0001") {
		t.Fatal("discarded audit history", err)
	}
	if v, dirty, err := m.Version(); v != 60 || dirty || err != nil {
		t.Fatal(v, dirty, err)
	}
}

func TestAIKnowledgeStorage(t *testing.T) {
	s, ctx := aiQueueFixture(t), t.Context()
	m := knowledgeFixture(t, s)
	if err := s.ConfigureAIContentQuota(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutKnowledge(ctx, m); !IsAIContentQuota(err) {
		t.Fatal("quota bypass", err)
	}
	if err := s.ConfigureAIContentQuota(ctx, 0); err != nil {
		t.Fatal(err)
	}
	saved, err := s.PutKnowledge(ctx, m)
	if err != nil || saved.Revision != 1 || time.Until(saved.ExpiresAt) < 89*24*time.Hour || time.Until(saved.ExpiresAt) > 90*24*time.Hour {
		t.Fatal("save", err)
	}
	var metadata, body []byte
	if err := s.db.Pool.QueryRow(ctx, `SELECT k.ciphertext,b.ciphertext FROM ai_knowledge k JOIN ai_knowledge_content b USING(id)`).Scan(&metadata, &body); err != nil || bytes.Contains(body, []byte(m.Content)) || bytes.Contains(metadata, []byte(m.BindingID)) {
		t.Fatal("encryption", err)
	}
	if used, _, err := s.AIContentUsage(ctx); err != nil || used != int64(len(metadata)+len(body)+18) {
		t.Fatal("quota", used, err)
	}
	for _, who := range []struct {
		actor, cluster, group string
		want                  int
	}{{"owner", "local", "", 1}, {"reader", "local", "", 1}, {"other", "local", "ops", 1}, {"other", "local", "", 0}, {"owner", "remote", "", 0}} {
		ids, err := s.KnowledgeIDs(ctx, who.cluster, who.actor, []string{who.group}, 0)
		if err != nil || len(ids) != who.want {
			t.Fatal(who, ids, err)
		}
	}
	old, err := s.KnowledgeMeta(ctx, "local", m.ID)
	if err != nil || old.Content != "" || old.BindingID != m.BindingID {
		t.Fatal("metadata", err)
	}
	wrong := old
	wrong.Audience.Users = []string{"intruder"}
	if _, err := s.LoadKnowledge(ctx, wrong); err == nil {
		t.Fatal("forged metadata")
	}
	saved.Content = "corrected"
	saved, err = s.PutKnowledge(ctx, saved)
	if err != nil || saved.Revision != 2 {
		t.Fatal(err)
	}
	if _, err := s.LoadKnowledge(ctx, old); err == nil {
		t.Fatal("stale authorization")
	}
	if _, err := s.PutKnowledge(ctx, m); err == nil {
		t.Fatal("duplicate")
	}
	if err := s.DeleteKnowledge(ctx, "local", "owner", m.ID, 1); err == nil {
		t.Fatal("stale delete")
	}
	path := filepath.Join(t.TempDir(), "keys.json")
	replaceAIRing(t, path, ringBoth)
	rotated, err := NewAIStoreWithKeyFile(s.db, "local", path)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := rotated.RewrapJobs(ctx, 1); n != 1 || err != nil {
		t.Fatal("rotation", n, err)
	}
	replaceAIRing(t, path, ringTwo)
	meta, err := rotated.KnowledgeMeta(ctx, "local", m.ID)
	if err != nil || meta.KeyVersion != 2 {
		t.Fatal(err)
	}
	if got, err := rotated.LoadKnowledge(ctx, meta); err != nil || got.Content != "corrected" {
		t.Fatal(err)
	}
	if _, err := s.db.Pool.Exec(ctx, `UPDATE ai_knowledge SET audience_users=ARRAY['intruder']`); err != nil {
		t.Fatal(err)
	}
	if _, err := rotated.KnowledgeMeta(ctx, "local", m.ID); err == nil {
		t.Fatal("tampered audience")
	}
	if _, err := s.db.Pool.Exec(ctx, `UPDATE ai_knowledge SET expires_at=now()-interval '1 hour'`); err != nil {
		t.Fatal(err)
	}
	if err := rotated.PurgeKnowledge(ctx); err != nil {
		t.Fatal(err)
	}
	if used, _, err := s.AIContentUsage(ctx); err != nil || used != 0 {
		t.Fatal("leaked quota", used, err)
	}
}

func TestAIKnowledgeDeletionRace(t *testing.T) {
	s, ctx := aiQueueFixture(t), t.Context()
	other, err := pgxpool.NewWithConfig(ctx, s.db.Pool.Config())
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	writer := NewAIStore(&DB{Pool: other}, "local", testAIKey)
	m, err := s.PutKnowledge(ctx, knowledgeFixture(t, s))
	if err != nil {
		t.Fatal(err)
	}
	// Pause the reader between provenance authorization and content retrieval.
	ready, resume, result := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		meta, err := s.KnowledgeMeta(ctx, "local", m.ID)
		close(ready)
		<-resume
		if err == nil {
			_, err = s.LoadKnowledge(ctx, meta)
		} else {
			err = errors.New("metadata unavailable before deletion")
		}
		result <- err
	}()
	<-ready
	err = writer.DeleteKnowledge(ctx, "local", "owner", m.ID, m.Revision)
	close(resume)
	if err != nil || !errors.Is(<-result, contract.ErrNoJob) {
		t.Fatal("lost deletion race", err)
	}
	if ids, err := s.KnowledgeIDs(ctx, "local", "reader", nil, 0); err != nil || len(ids) != 0 {
		t.Fatal(ids, err)
	}
	if _, err := s.PutKnowledge(ctx, m); err == nil {
		t.Fatal("resurrected")
	}
	if err := s.PurgeKnowledge(ctx); err != nil {
		t.Fatal(err)
	}
	if used, _, err := s.AIContentUsage(ctx); err != nil || used != 0 {
		t.Fatal(used, err)
	}
}

func TestAIKnowledgeSourceDeletion(t *testing.T) {
	s, ctx := aiQueueFixture(t), t.Context()
	m := knowledgeFixture(t, s)
	m.Kind = "share"
	thread := contract.Thread{ID: uuid.NewString(), OwnerID: m.OwnerID, ClusterID: m.ClusterID, Data: []byte("{}")}
	m.SourceIDs = []string{thread.ID}
	m.Sources = []knowledge.Source{{Grant: "evidence", Scope: contract.Scope{InvestigationID: thread.ID, ClusterID: m.ClusterID}}}
	if err := s.SaveThread(ctx, thread, contract.Lease{}, ""); err != nil {
		t.Fatal(err)
	}
	saved, err := s.PutKnowledge(ctx, m)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteThread(ctx, "owner", "local", thread.ID, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadKnowledge(ctx, saved); err == nil {
		t.Fatal("deleted source visible")
	}
	m.ID = uuid.NewString()
	if _, err := s.PutKnowledge(ctx, m); err == nil {
		t.Fatal("created from deleted source")
	}
	if err := s.SaveThread(ctx, thread, contract.Lease{}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutKnowledge(ctx, m); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Pool.Exec(ctx, `UPDATE ai_threads SET created_at=created_at-interval '31 days',expires_at=expires_at-interval '31 days'`); err != nil {
		t.Fatal(err)
	}
	if err := s.PurgeThreads(ctx); err != nil {
		t.Fatal(err)
	}
	if meta, err := s.KnowledgeMeta(ctx, "local", m.ID); err != nil || len(meta.Sources) != 1 {
		t.Fatal("natural expiry revoked saved scope", err)
	}
}

func TestAIKnowledgeCandidateBound(t *testing.T) {
	s, ctx := aiQueueFixture(t), t.Context()
	m := knowledgeFixture(t, s)
	for range 51 {
		m.ID = uuid.NewString()
		if _, err := s.PutKnowledge(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	if ids, err := s.KnowledgeIDs(ctx, "local", "reader", nil, 0); err != nil || len(ids) != 50 {
		t.Fatal(len(ids), err)
	}
	if ids, err := s.KnowledgeIDs(ctx, "local", "reader", nil, 1); err != nil || len(ids) != 1 {
		t.Fatal("second page", len(ids), err)
	}
	seen := make(map[string]bool)
	for page := range uint16(7) {
		ids, err := s.KnowledgeIDs(ctx, "local", "ldap:corp:cn=reader", []string{"ops"}, page)
		if err != nil || len(ids) > 8 {
			t.Fatal("unbounded directory lookups", len(ids), err)
		}
		for _, id := range ids {
			seen[id] = true
		}
	}
	if len(seen) != 51 {
		t.Fatal("directory pages omitted a candidate", len(seen))
	}
	first, err := s.OwnedKnowledgeIDs(ctx, "local", "owner", "")
	if err != nil || len(first) != 50 {
		t.Fatal("first owner page", len(first), err)
	}
	last, err := s.OwnedKnowledgeIDs(ctx, "local", "owner", first[49])
	if err != nil || len(last) != 1 || last[0] <= first[49] {
		t.Fatal("last owner page", len(last), err)
	}
	if ids, err := s.OwnedKnowledgeIDs(ctx, "local", "reader", ""); err != nil || len(ids) != 0 {
		t.Fatal("a share confers no ownership", ids, err)
	}
	if _, err := s.db.Pool.Exec(ctx, "UPDATE ai_knowledge SET expires_at=now()-interval '1 second'"); err != nil {
		t.Fatal(err)
	}
	if ids, err := s.KnowledgeIDs(ctx, "local", "reader", nil, 0); err != nil || len(ids) != 0 {
		t.Fatal("expired candidates", len(ids), err)
	}
}

func TestAIKnowledgeSourceRace(t *testing.T) {
	s, ctx := aiQueueFixture(t), t.Context()
	other, err := pgxpool.NewWithConfig(ctx, s.db.Pool.Config())
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	deleter := NewAIStore(&DB{Pool: other}, "local", testAIKey)
	m := knowledgeFixture(t, s)
	for range 20 {
		m.ID = uuid.NewString()
		thread := contract.Thread{ID: uuid.NewString(), OwnerID: m.OwnerID, ClusterID: m.ClusterID, Data: []byte("{}")}
		if err := s.SaveThread(ctx, thread, contract.Lease{}, ""); err != nil {
			t.Fatal(err)
		}
		m.Kind = "share"
		m.SourceIDs = []string{thread.ID}
		m.Sources = []knowledge.Source{{Grant: "evidence", Scope: contract.Scope{InvestigationID: thread.ID, ClusterID: m.ClusterID}}}
		start := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			<-start
			done <- deleter.DeleteThread(ctx, m.OwnerID, m.ClusterID, thread.ID, 1)
		}()
		close(start)
		_, putErr := s.PutKnowledge(ctx, m)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if putErr != nil && !errors.Is(putErr, contract.ErrConflict) {
			t.Fatal(putErr)
		}
		if ids, err := s.KnowledgeIDs(ctx, "local", "reader", nil, 0); err != nil || len(ids) != 0 {
			t.Fatal("deleted source survived race", ids, err)
		}
	}
}

func TestAIKnowledgeCurrent(t *testing.T) {
	s, ctx := aiQueueFixture(t), t.Context()
	var requested []string
	var corrected knowledge.Memory
	for _, cluster := range []string{"local", "local", "local", "remote", "local"} {
		var m knowledge.Memory
		if cluster == "remote" {
			m = remoteKnowledgeFixture(t, s)
		} else {
			m = knowledgeFixture(t, s)
		}
		saved, err := s.PutKnowledge(ctx, m)
		if err != nil {
			t.Fatal(err)
		}
		requested = append(requested, m.ID)
		corrected = saved
	}
	// Leave the first item out of the request. Delete and expire the next
	// two, include a foreign cluster, and advance the final item's revision.
	requested = requested[1:]
	if err := s.DeleteKnowledge(ctx, "local", "owner", requested[0], 1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Pool.Exec(ctx, "UPDATE ai_knowledge SET expires_at=now()-interval '1 second' WHERE id=$1", requested[1]); err != nil {
		t.Fatal(err)
	}
	corrected.Content = "revised"
	if _, err := s.PutKnowledge(ctx, corrected); err != nil {
		t.Fatal(err)
	}
	got, err := s.CurrentKnowledge(ctx, "local", requested)
	if err != nil || len(got) != 1 || got[corrected.ID] != 2 {
		t.Fatal("current revisions", got, err)
	}
	if _, err := s.CurrentKnowledge(ctx, "local", make([]string, 51)); !errors.Is(err, contract.ErrInvalidJob) {
		t.Fatal("oversized batch", err)
	}
}
