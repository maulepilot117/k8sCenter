package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestAIRewrapJobs(t *testing.T) {
	ctx := t.Context()
	old := aiQueueFixture(t)
	job := aiQueueJob("interactive")
	if _, err := old.Enqueue(ctx, job); err != nil {
		t.Fatal(err)
	}
	lease, err := old.Claim(ctx, "worker", "shared")
	if err != nil {
		t.Fatal(err)
	}
	event := contract.Event{JobID: job.ID, Kind: "progress", Payload: []byte("private progress")}
	for range 2 {
		if _, err := old.Append(ctx, lease, event); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(t.TempDir(), "keys.json")
	replaceAIRing(t, path, ringBoth)
	s, err := NewAIStoreWithKeyFile(old.db, "local", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, limit := range []int{0, 1001} {
		if _, err := s.RewrapJobs(ctx, limit); err == nil {
			t.Fatalf("accepted batch size %d", limit)
		}
	}

	// A misplaced event must roll back the entire batch, including the job.
	if _, err := s.db.Pool.Exec(ctx, "UPDATE ai_job_events SET sequence=3 WHERE sequence=2"); err != nil {
		t.Fatal(err)
	}
	if n, err := s.RewrapJobs(ctx, 3); n != 0 || !errors.Is(err, errAIRecord) {
		t.Fatalf("misbound event: count=%d err=%v", n, err)
	}
	if _, err := s.db.Pool.Exec(ctx, "UPDATE ai_job_events SET sequence=2 WHERE sequence=3"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []int{2, 1, 0} {
		if n, err := s.RewrapJobs(ctx, 2); n != want || err != nil {
			t.Fatalf("rewrapped %d, want %d: %v", n, want, err)
		}
	}
	if _, err := old.RewrapJobs(ctx, 2); err == nil {
		t.Fatal("accepted stale keyring")
	}
	replaceAIRing(t, path, ringTwo)
	var input []byte
	var jobVersion int
	if err := s.db.Pool.QueryRow(ctx, "SELECT ciphertext,key_version FROM ai_jobs WHERE id=$1", job.ID).Scan(&input, &jobVersion); err != nil {
		t.Fatal(err)
	}
	data, err := s.Open(jobBinding(job.Scope.ActorID, job.ID), input, jobVersion)
	var saved storedJob
	if err != nil || jobVersion != 2 || json.Unmarshal(data, &saved) != nil || saved.InputRef != job.InputRef {
		t.Fatalf("job input failed after retiring key: %v", err)
	}
	for seq := int64(1); seq <= 2; seq++ {
		var ciphertext []byte
		var version int
		if err := s.db.Pool.QueryRow(ctx, `SELECT ciphertext,key_version FROM ai_job_events
			WHERE job_id=$1 AND sequence=$2`, job.ID, seq).Scan(&ciphertext, &version); err != nil {
			t.Fatal(err)
		}
		raw, err := s.Open(RecordBinding{job.Scope.ActorID, job.ID, "ai_job_events", seq}, ciphertext, version)
		var got contract.Event
		if err != nil || version != 2 || json.Unmarshal(raw, &got) != nil || got.Sequence != seq || !bytes.Equal(got.Payload, event.Payload) {
			t.Fatalf("event %d failed after retiring key: %v", seq, err)
		}
	}
}
