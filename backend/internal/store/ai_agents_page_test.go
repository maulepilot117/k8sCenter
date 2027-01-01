package store

import (
	"testing"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestAgentHistoryPage(t *testing.T) {
	ctx := t.Context()
	s := aiQueueFixture(t)
	a := contract.AgentRevision{ID: uuid.NewString(), OwnerID: "admin", PublisherID: "admin", State: "draft", Action: "draft", Config: contract.AgentConfig{Name: "history"}}
	appendRevision := func(rev int64) error {
		a.Revision = rev
		a.OperationID = uuid.NewString()
		_, err := s.SaveAgent(ctx, a, rev-1, contract.Scope{})
		return err
	}
	for i := int64(1); i <= 30; i++ {
		if err := appendRevision(i); err != nil {
			t.Fatal(err)
		}
	}
	id := a.ID
	check := func(offset, head int64) {
		rows, err := s.Agents(ctx, id, 5, offset)
		if err != nil || int64(len(rows)) != max(0, min(5, head-offset)) {
			t.Fatalf("offset %d rows %d %v", offset, len(rows), err)
		}
		for i, row := range rows {
			if row.ID != id || row.Revision != head-offset-int64(i) {
				t.Fatalf("offset %d index %d revision %d", offset, i, row.Revision)
			}
		}
	}
	for _, off := range []int64{0, 1, 5, 24, 26, 30, 1000000} {
		check(off, 30)
	}
	done := make(chan error, 1)
	go func() { done <- appendRevision(31) }()
	rows, err := s.Agents(ctx, id, 5, 20)
	if writeErr := <-done; writeErr != nil {
		t.Fatal(writeErr)
	}
	if err != nil || len(rows) != 5 || (rows[0].Revision != 10 && rows[0].Revision != 11) {
		t.Fatalf("concurrent page rows %d %v", len(rows), err)
	}
	for i, row := range rows {
		if row.ID != id || row.Revision != rows[0].Revision-int64(i) {
			t.Fatal("mixed history snapshots")
		}
	}
	check(20, 31)
}
