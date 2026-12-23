package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

const (
	testAIKey  = "test-key-that-is-long-enough-for-ai"
	testAIKey2 = "another-test-key-long-enough-for-ai"
	ringOne    = `{"active":1,"keys":{"1":"` + testAIKey + `"}}`
	ringBoth   = `{"active":2,"keys":{"1":"` + testAIKey + `","2":"` + testAIKey2 + `"}}`
	ringTwo    = `{"active":2,"keys":{"2":"` + testAIKey2 + `"}}`
)

func replaceAIRing(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path+".next", []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".next", path); err != nil {
		t.Fatal(err)
	}
}

func TestAIRecordProtection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	for _, bad := range []string{"", ringOne + ringTwo, strings.Repeat(" ", 65536) + ringOne,
		`{"active":1,"keys":{"1":"short                                "}}`,
		`{"active":2,"keys":{"1":"` + testAIKey + `"}}`,
		`{"active":1,"keys":{"1":"` + testAIKey + `","1":"` + testAIKey2 + `"}}`,
		`{"active":1,"keys":{"1":"` + testAIKey + `","0":"` + testAIKey2 + `"}}`} {
		replaceAIRing(t, path, bad)
		if _, err := NewAIStoreWithKeyFile(nil, "", path); err == nil || strings.Contains(err.Error(), testAIKey) {
			t.Fatalf("invalid ring accepted or leaked: %v", err)
		}
	}
	replaceAIRing(t, path, ringOne)
	s, err := NewAIStoreWithKeyFile(nil, "", path)
	if err != nil {
		t.Fatal(err)
	}
	b := RecordBinding{"alice", "id", "prompt", 1}
	data := []byte("sensitive")
	c, v, err := s.Seal(b, data)
	if err != nil || v != 1 || bytes.Contains(c, data) {
		t.Fatalf("seal: %v, %d", err, v)
	}
	for _, wrong := range []RecordBinding{{"bob", "id", "prompt", 1}, {"alice", "x", "prompt", 1}, {"alice", "id", "response", 1}, {"alice", "id", "prompt", 2}} {
		if _, err := s.Open(wrong, c, v); err == nil {
			t.Fatalf("accepted wrong binding %+v", wrong)
		}
	}
	replaceAIRing(t, path, strings.Replace(ringBoth, testAIKey2, testAIKey, 1))
	if _, err := s.Open(b, c, 2); err == nil {
		t.Fatal("accepted changed version with same key material")
	}
	replaceAIRing(t, path, ringBoth)
	if p, err := s.Open(b, c, v); err != nil || !bytes.Equal(p, data) {
		t.Fatalf("read previous version: %v", err)
	}
	if _, v, err := s.Seal(b, data); err != nil || v != 2 {
		t.Fatalf("reload: %v, %d", err, v)
	}
	c[0] ^= 1
	if _, err := s.Open(b, c, v); err == nil {
		t.Fatal("accepted changed ciphertext")
	}
	replaceAIRing(t, path, "{}")
	if _, _, err := s.Seal(b, data); err == nil {
		t.Fatal("stale key fallback")
	}
}

func TestAIGrantRewrap(t *testing.T) {
	// Rotation scans across owners. Use a dedicated throwaway database.
	m, pool := migrationScratchDB(t)
	if err := m.Migrate(47); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := NewClusterStore(pool, "").EnsureLocal(ctx, "here", "in-cluster"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "keys.json")
	replaceAIRing(t, path, ringOne)
	s, err := NewAIStoreWithKeyFile(&DB{Pool: pool}, "here", path)
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.Policies(ctx, "local")
	if err != nil {
		t.Fatal(err)
	}
	for _, route := range []string{grantTestRoute(t, s), grantTestRoute(t, s)} {
		p.Grants = append(p.Grants, contract.ExportGrant{ID: uuid.NewString(), RouteID: route, RouteRev: 1, Rules: []contract.Policy{{Effect: "allow", ExpiresAt: time.Now().Add(time.Hour)}}})
	}
	if err := s.PutPolicies(ctx, "alice", p); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("UPDATE ai_policies SET owner_id='bob'")
	if _, err := s.Policies(ctx, "local"); err == nil {
		t.Fatal("read under changed owner")
	}
	exec("UPDATE ai_policies SET owner_id='alice'")
	p.Revision = 1
	if err := s.PutPolicies(ctx, "bob", p); err != nil {
		t.Fatal(err)
	}
	// PR01 serialized only binding, revision and grant and encrypted them directly.
	legacy, err := json.Marshal(struct {
		BindingID string
		Revision  int64
		Grant     contract.ExportGrant
	}{p.BindingID, 2, p.Grants[0]})
	if err != nil {
		t.Fatal(err)
	}
	c, err := Encrypt(legacy, testAIKey)
	if err != nil {
		t.Fatal(err)
	}
	exec("UPDATE ai_export_grants SET ciphertext=$1 WHERE id=$2", c, p.Grants[0].ID)
	check := func() {
		t.Helper()
		got, err := s.Policies(ctx, "local")
		if err != nil || got.Revision != 2 || len(got.Grants) != 2 {
			t.Fatalf("read: %+v, %v", got, err)
		}
	}
	check()
	// Old ciphertext cannot be moved to another grant, labelled as a
	// newer key, or read outside the PR01 grant compatibility path.
	if _, err := s.Open(grantBinding("alice", p.Grants[0].ID, 2), c, 1); err == nil {
		t.Fatal("generic Open accepted PR01 ciphertext")
	}
	exec("UPDATE ai_export_grants SET key_version=2 WHERE id=$1", p.Grants[0].ID)
	replaceAIRing(t, path, strings.Replace(ringBoth, testAIKey2, testAIKey, 1))
	if _, err := s.Policies(ctx, "local"); err == nil {
		t.Fatal("accepted legacy ciphertext with newer version")
	}
	exec("UPDATE ai_export_grants SET key_version=1")
	replaceAIRing(t, path, ringTwo)
	if n, err := s.RewrapGrants(ctx, 10); n != 0 || err == nil {
		t.Fatalf("missing old key: %d %v", n, err)
	}
	replaceAIRing(t, path, ringBoth)
	exec("UPDATE ai_policies SET revision=3")
	if _, err := s.Policies(ctx, "local"); err == nil {
		t.Fatal("accepted changed revision")
	}
	exec("UPDATE ai_policies SET revision=2")
	exec("UPDATE ai_export_grants a SET ciphertext=b.ciphertext FROM ai_export_grants b WHERE a.id<>b.id")
	if _, err := s.Policies(ctx, "local"); err == nil {
		t.Fatal("accepted swapped ciphertext")
	}
	exec("UPDATE ai_export_grants a SET ciphertext=b.ciphertext FROM ai_export_grants b WHERE a.id<>b.id")
	check()
	exec("UPDATE ai_export_grants SET route_revision=3 WHERE id=$1", p.Grants[0].ID)
	if n, err := s.RewrapGrants(ctx, 10); n != 0 || err == nil {
		t.Fatalf("rewrapped mismatched route: %d %v", n, err)
	}
	exec("UPDATE ai_export_grants SET route_revision=1")
	if n, err := s.RewrapGrants(ctx, 1); n != 1 || err != nil {
		t.Fatalf("batch limit: %d %v", n, err)
	}
	check()
	results := make(chan int, 2)
	for range 2 {
		go func() {
			n, err := s.RewrapGrants(ctx, 10)
			if err != nil {
				t.Errorf("rewrap: %v", err)
			}
			results <- n
		}()
	}
	if n := <-results + <-results; n != 1 {
		t.Fatalf("competing workers rewrote %d rows", n)
	}
	replaceAIRing(t, path, strings.Replace(ringBoth, `"active":2`, `"active":1`, 1))
	if n, err := s.RewrapGrants(ctx, 10); n != 0 || err == nil {
		t.Fatalf("stale replica attempted downgrade: %d %v", n, err)
	}
	p.Revision = 2
	if err := s.PutPolicies(ctx, "alice", p); err == nil {
		t.Fatal("stale replacement succeeded")
	}
	replaceAIRing(t, path, ringTwo)
	check()
	exec("UPDATE ai_policies SET owner_id='bob'")
	if _, err := s.Policies(ctx, "local"); err == nil {
		t.Fatal("lost owner binding after rotation")
	}
	exec("UPDATE ai_policies SET owner_id='alice'")
	revoke := p
	revoke.Grants = nil
	if err := s.PutPolicies(ctx, "alice", revoke); err != nil {
		t.Fatal(err)
	}
	replaceAIRing(t, path, ringOne)
	p.Revision = 3
	if err := s.PutPolicies(ctx, "alice", p); err == nil {
		t.Fatal("stale write succeeded after revocation")
	}
}

func TestAIGrantRotationWaitsForWriter(t *testing.T) {
	m, pool := migrationScratchDB(t)
	if err := m.Migrate(47); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := NewClusterStore(pool, "").EnsureLocal(ctx, "here", "in-cluster"); err != nil {
		t.Fatal(err)
	}
	writer := NewAIStore(&DB{Pool: pool}, "here", testAIKey)
	path := filepath.Join(t.TempDir(), "keys.json")
	replaceAIRing(t, path, ringBoth)
	rotator, err := NewAIStoreWithKeyFile(&DB{Pool: pool}, "here", path)
	if err != nil {
		t.Fatal(err)
	}
	p, err := writer.Policies(ctx, "local")
	if err != nil {
		t.Fatal(err)
	}
	p.Grants = []contract.ExportGrant{{ID: uuid.NewString(), RouteID: grantTestRoute(t, writer), RouteRev: 1, Rules: []contract.Policy{{Effect: "allow", ExpiresAt: time.Now().Add(time.Hour)}}}}
	// Block registration after the writer takes its key snapshot.
	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback(context.Background())
	if _, err := blocker.Exec(ctx, "SELECT id FROM clusters WHERE id='here' FOR UPDATE"); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { result <- writer.PutPolicies(ctx, "alice", p) }()
	for {
		var waiting bool
		if err := pool.QueryRow(ctx, "SELECT EXISTS(SELECT FROM pg_stat_activity WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid)))", int32(blocker.Conn().PgConn().PID())).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	short, stop := context.WithTimeout(ctx, 250*time.Millisecond)
	defer stop()
	if _, err := rotator.RewrapGrants(short, 10); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("rotation did not wait for writer: %v", err)
	}
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if n, err := rotator.RewrapGrants(ctx, 10); err != nil || n != 1 {
		t.Fatalf("rotation missed writer: %d %v", n, err)
	}
	replaceAIRing(t, path, ringTwo)
	if got, err := rotator.Policies(ctx, "local"); err != nil || len(got.Grants) != 1 {
		t.Fatalf("read after old key removed: %v", err)
	}
}
