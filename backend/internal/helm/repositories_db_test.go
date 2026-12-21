package helm

import (
	"errors"
	"strconv"
	"strings"
	"testing"
)

const testRepoKey = "test-encryption-key"

func testRepoStore(t *testing.T) (*RepoStore, *Store) {
	t.Helper()
	s := testStore(t)
	return NewRepoStore(s.pool, testRepoKey), s
}

func createRepo(t *testing.T, rs *RepoStore, name, password string) int64 {
	t.Helper()
	name = uniqueNS(t, name)
	id, err := rs.Create(t.Context(), Repository{Name: name, Kind: RepoHTTP, URL: "https://charts.example", Username: "bob"}, password, "admin")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = rs.Delete(t.Context(), id) })
	return id
}

func TestRepoStore_PasswordEncryptedAtRest(t *testing.T) {
	rs, _ := testRepoStore(t)
	id := createRepo(t, rs, "enc", "s3cret")
	var raw []byte
	if err := rs.pool.QueryRow(t.Context(), `SELECT password_enc FROM helm_repositories WHERE id=$1`, id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if len(raw) == 0 || strings.Contains(string(raw), "s3cret") {
		t.Fatalf("password not encrypted at rest: %q", raw)
	}
	r, creds, err := rs.Get(t.Context(), id)
	if err != nil || creds.Password != "s3cret" || creds.Username != "bob" || !r.HasPassword {
		t.Fatalf("Get = %+v %+v %v", r, creds, err)
	}
}

func TestRepoStore_UpdateKeepsOrClearsPassword(t *testing.T) {
	rs, _ := testRepoStore(t)
	id := createRepo(t, rs, "upd", "s3cret")
	r, _, _ := rs.Get(t.Context(), id)
	r.URL = "https://other.example"
	if err := rs.Update(t.Context(), id, *r, nil); err != nil {
		t.Fatal(err)
	}
	r, creds, _ := rs.Get(t.Context(), id)
	if creds.Password != "s3cret" || !r.HasPassword || r.URL != "https://other.example" {
		t.Fatalf("nil must keep the password: %+v %+v", r, creds)
	}
	empty := ""
	if err := rs.Update(t.Context(), id, *r, &empty); err != nil {
		t.Fatal(err)
	}
	r, creds, _ = rs.Get(t.Context(), id)
	if r.HasPassword || creds.Password != "" {
		t.Fatalf("empty must clear the password: %+v %+v", r, creds)
	}
}

func TestRepoStore_DuplicateNameRefused(t *testing.T) {
	rs, _ := testRepoStore(t)
	id := createRepo(t, rs, "dup", "")
	r, _, _ := rs.Get(t.Context(), id)
	if _, err := rs.Create(t.Context(), Repository{Name: r.Name, Kind: RepoOCI, URL: "oci://x"}, "", "a"); !errors.Is(err, ErrRepoNameTaken) {
		t.Fatalf("err = %v; want ErrRepoNameTaken", err)
	}
	if _, _, err := rs.Get(t.Context(), -1); !errors.Is(err, ErrRepoNotFound) {
		t.Fatalf("err = %v; want ErrRepoNotFound", err)
	}
}

func TestRepoStore_DeleteDropsItsLinks(t *testing.T) {
	rs, s := testRepoStore(t)
	id := createRepo(t, rs, "del", "")
	other := createRepo(t, rs, "keep", "")
	ns := uniqueNS(t, "a")
	if _, err := s.UpsertSnapshots(t.Context(), "", []ReleaseSummary{rel(ns, "a"), rel(ns, "b")}); err != nil {
		t.Fatal(err)
	}
	ka, kb := ReleaseKey{"", ns, "a"}, ReleaseKey{"", ns, "b"}
	for k, rid := range map[ReleaseKey]int64{ka: id, kb: other} {
		if err := s.ReplaceLink(t.Context(), k, &Link{Kind: SourceRepository, Ref: strconv.FormatInt(rid, 10), Method: LinkInstalled}); err != nil {
			t.Fatal(err)
		}
	}
	keys, err := rs.Delete(t.Context(), id)
	if err != nil || len(keys) != 1 || keys[0] != ka {
		t.Fatalf("Delete = %v, %v; want [%v]", keys, err, ka)
	}
	tr, err := s.Tracking(t.Context(), "", []ReleaseKey{ka, kb})
	if err != nil || tr[ka].Link != nil || tr[kb].Link == nil {
		t.Fatalf("links after delete: %+v %v", tr, err)
	}
}
