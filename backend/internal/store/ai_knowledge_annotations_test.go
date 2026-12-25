package store

import (
	"bytes"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/knowledge"
)

func TestAIKnowledgeAnnotations(t *testing.T) {
	s, ctx := aiQueueFixture(t), t.Context()
	m := knowledgeFixture(t, s)
	m.Kind = "share"
	thread := contract.Thread{ID: uuid.NewString(), OwnerID: m.OwnerID, ClusterID: m.ClusterID, Data: []byte("{}")}
	m.SourceIDs = []string{thread.ID}
	if err := s.SaveThread(ctx, thread, contract.Lease{}, ""); err != nil {
		t.Fatal(err)
	}
	m, err := s.PutKnowledge(ctx, m)
	if err != nil {
		t.Fatal(err)
	}
	note := knowledge.Annotation{Content: "annotation canary", AuthorID: "reader", CreatedAt: time.Now().UTC()}
	m.Annotations = []knowledge.Annotation{note}
	e := contract.AuditEntry{ActorID: "reader", ClusterID: m.ClusterID, AttemptID: uuid.NewString(), OperationID: uuid.NewString(), Phase: "attempt", Action: "knowledge.write"}
	if err := s.Record(ctx, e); err != nil {
		t.Fatal(err)
	}
	e.Verdict, e.Outcome, e.Phase, e.Target = "allow", "success", "outcome", m.ID+"/2"
	for _, forge := range []func(*knowledge.Memory){
		func(m *knowledge.Memory) { m.Audience.Users = []string{"other"} },
		func(m *knowledge.Memory) { m.Content = "replaced by commenter" },
		func(m *knowledge.Memory) { m.Annotations = []knowledge.Annotation{note, note} },
	} {
		forged := m
		forge(&forged)
		if _, err := s.PublishKnowledge(ctx, forged, e, s); err == nil {
			t.Fatal("commenter could edit the share")
		}
	}
	shared, err := s.PublishKnowledge(ctx, m, e, s)
	if err != nil || shared.Revision != 2 {
		t.Fatal(err)
	}
	if _, err = s.PublishKnowledge(ctx, m, e, s); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("stale append: %v", err)
	}
	var meta, body []byte
	if err = s.db.Pool.QueryRow(ctx, `SELECT k.ciphertext,b.ciphertext FROM ai_knowledge k JOIN ai_knowledge_content b USING(id) WHERE b.annotated`).Scan(&meta, &body); err != nil || bytes.Contains(body, []byte(note.Content)) || bytes.Contains(meta, []byte(note.Content)) {
		t.Fatal("annotation encryption", err)
	}
	scope, _ := encodeKnowledgeScope(shared)
	if _, err := s.Open(knowledgeBinding(shared, scope), body, shared.KeyVersion); err == nil {
		t.Fatal("ordinary memory binding opened comments")
	}
	path := filepath.Join(t.TempDir(), "keys.json")
	replaceAIRing(t, path, ringBoth)
	rotated, err := NewAIStoreWithKeyFile(s.db, "local", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rotated.RewrapJobs(ctx, 50); err != nil {
		t.Fatal(err)
	}
	replaceAIRing(t, path, ringTwo)
	current, err := rotated.KnowledgeMeta(ctx, "local", m.ID)
	if err != nil || len(current.Annotations) != 0 || current.KeyVersion != 2 {
		t.Fatal("metadata", err)
	}
	if got, err := rotated.LoadKnowledge(ctx, current); err != nil || got.Content != m.Content || len(got.Annotations) != 1 || got.Annotations[0] != note {
		t.Fatal("rotation", err)
	}
	e.AttemptID, e.OperationID, e.Verdict, e.Outcome, e.Target, e.Phase = uuid.NewString(), uuid.NewString(), "", "", "", "attempt"
	if err := rotated.Record(ctx, e); err != nil {
		t.Fatal(err)
	}
	e.Verdict, e.Outcome, e.Phase, e.Target = "allow", "success", "outcome", m.ID+"/3"
	second := knowledge.Annotation{Content: "follow-up", AuthorID: "reader", CreatedAt: time.Now().UTC()}
	shared.Annotations = []knowledge.Annotation{second, second}
	if _, err := rotated.PublishKnowledge(ctx, shared, e, rotated); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("replaced old comment: %v", err)
	}
	shared.Annotations = []knowledge.Annotation{note, second}
	if _, err := rotated.PublishKnowledge(ctx, shared, e, rotated); err != nil {
		t.Fatal("second append", err)
	}
	current, err = rotated.KnowledgeMeta(ctx, "local", m.ID)
	if err != nil {
		t.Fatal(err)
	}
	current.Content = "corrected"
	current.Audience.Users = []string{"other"}
	corrected, err := rotated.PutKnowledge(ctx, current)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := rotated.LoadKnowledge(ctx, corrected); err != nil || len(got.Annotations) != 0 || got.Content != current.Content {
		t.Fatal("correction carried comments forward", err)
	}
}
