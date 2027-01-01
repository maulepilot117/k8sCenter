package store

import (
	"encoding/json"
	"testing"
)

func TestPinTargetsProjection(t *testing.T) {
	s := newPreferenceStore(t)
	owner := testOwnerID(t)
	ctx := t.Context()
	for _, name := range []string{"one", "two", "three"} {
		rec := pinRecord(owner, "pods", "default", name, "uid-"+name)
		rec.SchemaVersion = 2
		rec.Config = json.RawMessage(`{"schemaVersion":2,"resourceKind":"pods","namespace":"default","name":"` + name + `","uid":"uid-` + name + `","displayKind":"Pod","extra":"future"}`)
		mustCreate(t, s, rec, testMaxPerKind)
	}
	if _, err := s.pool.Exec(ctx, "UPDATE user_preferences SET updated_at=now() WHERE owner_id=$1", owner); err != nil {
		t.Fatal(err)
	}
	legacy, err := s.List(ctx, owner, PreferenceKindPin)
	if err != nil {
		t.Fatal(err)
	}
	compact, err := s.ListCompact(ctx, owner, PreferenceKindPin, "")
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.ListPinTargets(ctx, owner, "pods")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || len(compact) != 3 || len(legacy) != 3 {
		t.Fatal("missing pin")
	}
	for i, p := range got {
		if p.ID != legacy[i].ID || p.ID != compact[i].ID || (i > 0 && got[i-1].ID.String() >= p.ID.String()) {
			t.Fatal("inconsistent order for tied timestamps")
		}
		var cfg map[string]any
		payload, err := json.Marshal(p.Config)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(payload, &cfg); err != nil {
			t.Fatal(err)
		}
		if len(cfg) != 6 || cfg["extra"] != nil || cfg["schemaVersion"] != float64(2) || cfg["uid"] != "uid-"+legacy[i].Name {
			t.Fatalf("unexpected v1 pin fields: %v", cfg)
		}
	}
}
