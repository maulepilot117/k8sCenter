package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/access"
)

func TestCompareFiles(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, r report) string {
		path := filepath.Join(dir, name)
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path, b, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	now := time.Now()
	end := now.Add(time.Minute)
	s := access.Snapshot{InstallationID: "hub", Principals: []access.Principal{{ID: "a", Provider: "oidc", ExpiresAt: &end}, {ID: "b", Provider: "local"}}}
	before := write("before", review(now, nil, nil, s))
	after := write("after", review(end, nil, nil, s))
	var out bytes.Buffer
	if err := compareFiles(before, after, &out); err != nil {
		t.Fatal(err)
	}
	var changes []difference
	if json.Unmarshal(out.Bytes(), &changes) != nil || len(changes) != 1 || changes[0].ID != "a" || changes[0].After.State != "needs-fresh-sign-in" {
		t.Fatal(out.String())
	}
	s.InstallationID = "other"
	other := write("other", review(end, nil, nil, s))
	out.Reset()
	if compareFiles(after, before, &out) == nil || compareFiles(before, other, &out) == nil || out.Len() != 0 {
		t.Fatal("accepted incompatible reports")
	}
}
