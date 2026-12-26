package store

import (
	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"testing"
)

func TestLegacyRolledBackBuiltinAgent(t *testing.T) {
	s := aiQueueFixture(t)
	a, _ := contract.BuiltinAgent("sre")
	a.Config.MaxSeconds = 120
	a.Revision = 2
	a.OperationID = uuid.NewString()
	a.Action = "rollback"
	a.PublisherID = "admin"
	if _, err := s.SaveAgent(t.Context(), a, 1, contract.Scope{}); err != nil {
		t.Fatal(err)
	}
	current, err := s.Agent(t.Context(), "sre", 2)
	if err != nil || current.Config.MaxSeconds != 0 {
		t.Fatal("legacy seed not upgraded", err)
	}
	a.Config.Instructions = "untrusted"
	a.Revision++
	a.OperationID = uuid.NewString()
	if _, err := s.SaveAgent(t.Context(), a, 2, contract.Scope{}); err != nil {
		t.Fatal(err)
	}
	changed, err := s.Agent(t.Context(), "sre", 3)
	if err != nil || changed.Config.MaxSeconds != 120 || changed.Config.Instructions != "untrusted" {
		t.Fatal("invalid revision hidden by normalization", err)
	}
}
