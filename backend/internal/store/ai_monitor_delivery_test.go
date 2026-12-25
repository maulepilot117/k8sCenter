package store

import (
	"testing"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestAIMonitorDeliveryStore(t *testing.T) {
	ctx := t.Context()
	s := aiQueueFixture(t)
	m, r := monitorFixture(t, s)
	m.Revision++
	m.Config.Delivery = contract.DeliveryRule{Incident: true}
	m.Config.Audience = "owner"
	if err := s.PutMonitor(ctx, m); err != nil {
		t.Fatal(err)
	}
	r.Revision = m.Revision
	if _, err := s.AdmitMonitor(ctx, r, 0); err != nil {
		t.Fatal(err)
	}
	if id, _ := s.CreateMonitorIncident(ctx, m, r.JobID, 30); id != uuid.Nil {
		t.Fatal("created before completion")
	}
	l, err := s.Claim(ctx, "worker", "shared")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CompleteMonitor(ctx, l, "completed", "private finding"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetAIPaused(ctx, "admin", "local", true); err != nil {
		t.Fatal(err)
	}
	if id, err := s.CreateMonitorIncident(ctx, m, r.JobID, 30); err != contract.ErrDispatchDenied || id != uuid.Nil {
		t.Fatal("issued an incident while paused", id, err)
	}
	if _, err := s.SetAIPaused(ctx, "admin", "local", false); err != nil {
		t.Fatal(err)
	}
	remote := m
	remote.ClusterID = "remote"
	if id, err := s.CreateMonitorIncident(ctx, remote, r.JobID, 30); err == nil || id != uuid.Nil {
		t.Fatal("remote capture")
	}
	results := make(chan uuid.UUID, 8)
	for range cap(results) {
		go func() {
			id, err := s.CreateMonitorIncident(ctx, m, r.JobID, 30)
			if err != nil {
				t.Errorf("claim delivery: %v", err)
			}
			results <- id
		}()
	}
	var id uuid.UUID
	for range cap(results) {
		if got := <-results; got != uuid.Nil {
			if id != uuid.Nil {
				t.Error("multiple deliveries claimed")
			}
			id = got
		}
	}
	if id == uuid.Nil {
		t.Fatal("no incident created")
	}
	row, err := NewIncidentStore(s.db.Pool).Get(ctx, id)
	if err != nil || row == nil || row.OwnerID != m.OwnerID || row.ClusterID != "local" || row.Title != "Monitor incident" || row.Summary != "" || row.EvidenceCount != 0 {
		t.Fatalf("unexpected incident %v %v", row, err)
	}
	peer := NewAIStore(s.db, "local", testAIKey)
	prior := r.JobID
	r.JobID = uuid.NewString()
	job, err := peer.AdmitMonitor(ctx, r, 0)
	if err != nil || job != prior {
		t.Fatalf("event replay %q %v", job, err)
	}
	for i := range 2 {
		if i == 1 {
			if _, err := s.db.Pool.Exec(ctx, "DELETE FROM incidents WHERE id=$1", id); err != nil {
				t.Fatal(err)
			}
		}
		if again, err := peer.CreateMonitorIncident(ctx, m, job, 30); err != nil || again != uuid.Nil {
			t.Fatalf("duplicate delivery %v %v", again, err)
		}
	}
}
