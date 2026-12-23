package helm

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/kubecenter/kubecenter/internal/auth"
)

// fakeRepoStore mirrors RepoStore in memory, password included, so tests can
// check what the handler stores and never returns.
type fakeRepoStore struct {
	mu    sync.Mutex
	next  int64
	repos map[int64]Repository
	pw    map[int64]string
	links map[int64][]ReleaseKey // what Delete drops
}

func newFakeRepoStore() *fakeRepoStore {
	return &fakeRepoStore{repos: map[int64]Repository{}, pw: map[int64]string{}, links: map[int64][]ReleaseKey{}}
}

func (f *fakeRepoStore) List(context.Context) ([]Repository, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []Repository{}
	for _, r := range f.repos {
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b Repository) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

func (f *fakeRepoStore) Get(_ context.Context, id int64) (*Repository, *RepoCredentials, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.repos[id]
	if !ok {
		return nil, nil, ErrRepoNotFound
	}
	return &r, &RepoCredentials{Username: r.Username, Password: f.pw[id]}, nil
}

func (f *fakeRepoStore) Create(_ context.Context, r Repository, password, by string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, o := range f.repos {
		if o.Name == r.Name {
			return 0, ErrRepoNameTaken
		}
	}
	f.next++
	r.ID, r.CreatedBy, r.HasPassword = f.next, by, password != ""
	f.repos[r.ID], f.pw[r.ID] = r, password
	return r.ID, nil
}

func (f *fakeRepoStore) Update(_ context.Context, id int64, r Repository, password *string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	old, ok := f.repos[id]
	if !ok {
		return ErrRepoNotFound
	}
	if password != nil {
		f.pw[id] = *password
	}
	r.ID, r.CreatedBy, r.HasPassword = id, old.CreatedBy, f.pw[id] != ""
	f.repos[id] = r
	return nil
}

func (f *fakeRepoStore) Delete(_ context.Context, id int64) ([]ReleaseKey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.repos[id]; !ok {
		return nil, ErrRepoNotFound
	}
	delete(f.repos, id)
	return f.links[id], nil
}

func repoHandler(t *testing.T) (*Handler, *fakeRepoStore, *fakeAudit, *fakeChecker) {
	t.Helper()
	h, _ := trackedHandler(t, seeded(t))
	rs, fa, fc := newFakeRepoStore(), &fakeAudit{}, &fakeChecker{}
	h.repos, h.repoAdmin, h.audit, h.checker = rs, rs, fa, fc
	return h, rs, fa, fc
}

var adminUser = &auth.User{Username: "root@example.com", KubernetesUsername: "root", Roles: []string{"admin"}}

func TestRepositories_PasswordNeverReturnedOrAudited(t *testing.T) {
	h, _, fa, _ := repoHandler(t)
	rr := doReq(t, adminUser, "local", http.MethodPost, "/settings/helm-repositories",
		`{"name":"internal","kind":"http","url":"https://93.184.216.34/charts","username":"bot","password":"s3cret"}`, h.HandleCreateRepository, nil)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create: status %d: %s", rr.Code, rr.Body)
	}
	var created struct{ Data Repository }
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	id := strconv.FormatInt(created.Data.ID, 10)

	// A PUT without password keeps it.
	rr = doReq(t, adminUser, "local", http.MethodPut, "/settings/helm-repositories/"+id,
		`{"name":"internal","kind":"http","url":"https://93.184.216.34/charts2","username":"bot"}`, h.HandleUpdateRepository, map[string]string{"id": id})
	if rr.Code != http.StatusOK {
		t.Fatalf("update: status %d: %s", rr.Code, rr.Body)
	}

	rr = do(t, adminUser, "local", "/settings/helm-repositories", h.HandleAdminListRepositories, nil)
	if rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), "s3cret") {
		t.Fatalf("list: status %d body %s", rr.Code, rr.Body)
	}
	var list struct{ Data []Repository }
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Data) != 1 || !list.Data[0].HasPassword || list.Data[0].Username != "bot" || list.Data[0].URL != "https://93.184.216.34/charts2" {
		t.Fatalf("list = %+v, want one repository with hasPassword", list.Data)
	}
	entries := fa.snapshot()
	if len(entries) != 2 || entries[0].Action != "helm_repository_add" || entries[1].Action != "helm_repository_update" {
		t.Fatalf("audit = %+v", entries)
	}
	for _, e := range entries {
		if strings.Contains(e.Detail, "s3cret") || strings.Contains(e.Detail, "bot") || e.ResourceKind != "HelmRepository" || e.ResourceName != "internal" {
			t.Errorf("audit entry %+v", e)
		}
	}
}

func TestRepositories_PrivateAddressRefused(t *testing.T) {
	h, rs, _, _ := repoHandler(t)
	for _, url := range []string{"https://10.0.0.5/charts", "oci://10.0.0.5/charts"} {
		kind := "http"
		if strings.HasPrefix(url, "oci") {
			kind = "oci"
		}
		rr := doReq(t, adminUser, "local", http.MethodPost, "/settings/helm-repositories",
			`{"name":"x","kind":"`+kind+`","url":"`+url+`"}`, h.HandleCreateRepository, nil)
		if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "Repository URL must be a public address") || strings.Contains(rr.Body.String(), "10.0") {
			t.Errorf("%s: status %d body %s", url, rr.Code, rr.Body)
		}
	}
	if len(rs.repos) != 0 {
		t.Errorf("refused repository stored: %v", rs.repos)
	}
}

// The resolver's error names its own address, so only fixed text is sent.
func TestRepositories_DNSFailureIsUnreachable(t *testing.T) {
	h, rs, _, _ := repoHandler(t)
	allowLoopback(t)
	validateURL = func(context.Context, string) error {
		return &net.DNSError{Err: "server misbehaving", Name: "x", Server: "10.43.0.10:53"}
	}
	for kind, url := range map[string]string{"http": "https://x/charts", "oci": "oci://x/charts"} {
		save := doReq(t, adminUser, "local", http.MethodPost, "/settings/helm-repositories",
			`{"name":"x","kind":"`+kind+`","url":"`+url+`"}`, h.HandleCreateRepository, nil)
		link := doReq(t, testUser, "local", http.MethodPut, "/",
			`{"kind":"`+strings.Replace(kind, "http", "repo", 1)+`","ref":"`+url+`"}`, h.HandleLinkSource, webParams)
		for what, rr := range map[string]*httptest.ResponseRecorder{"save": save, "link": link} {
			if _, msg := errReason(t, rr); rr.Code != http.StatusBadGateway || msg != msgSourceUnreachable || strings.Contains(rr.Body.String(), "10.43") {
				t.Errorf("%s %s: status %d body %s", what, kind, rr.Code, rr.Body)
			}
		}
	}
	if len(rs.repos) != 0 {
		t.Errorf("unchecked repository stored: %v", rs.repos)
	}
}

func TestRepositories_ShapeErrors(t *testing.T) {
	h, rs, _, _ := repoHandler(t)
	for body, want := range map[string]string{
		`{"name":"Bad_Name","kind":"http","url":"https://93.184.216.34/c"}`:        "name",
		`{"name":"x","kind":"oci","url":"https://93.184.216.34/c"}`:                "kind",
		`{"name":"x","kind":"http","url":"oci://93.184.216.34/c"}`:                 "kind",
		`{"name":"x","kind":"git","url":"https://93.184.216.34/c"}`:                "kind",
		`{"name":"x","kind":"http","url":"http://93.184.216.34/c","username":"u"}`: "Credentials need an https:// or oci:// repository URL",
		`{"name":"x","kind":"http","url":"http://93.184.216.34/c","password":"p"}`: "Credentials need an https:// or oci:// repository URL",
		`{"name":"x","kind":"oci","url":"oci://93.184.216.34"}`:                    "url",
	} {
		rr := doReq(t, adminUser, "local", http.MethodPost, "/settings/helm-repositories", body, h.HandleCreateRepository, nil)
		if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), want) {
			t.Errorf("%s: status %d body %s, want 400 naming %q", body, rr.Code, rr.Body, want)
		}
	}
	if len(rs.repos) != 0 {
		t.Errorf("refused repository stored: %v", rs.repos)
	}
}

// Decision 1: a password kept on a repository moved to http:// would be unusable.
func TestRepositories_HTTPUpdateRefusesKeptPassword(t *testing.T) {
	h, rs, _, _ := repoHandler(t)
	id, _ := rs.Create(t.Context(), Repository{Name: "x", Kind: RepoHTTP, URL: "https://93.184.216.34/c"}, "pw", "a")
	p := map[string]string{"id": strconv.FormatInt(id, 10)}
	rr := doReq(t, adminUser, "local", http.MethodPut, "/", `{"name":"x","kind":"http","url":"http://93.184.216.34/c"}`, h.HandleUpdateRepository, p)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("kept password on http: status %d", rr.Code)
	}
	rr = doReq(t, adminUser, "local", http.MethodPut, "/", `{"name":"x","kind":"http","url":"http://93.184.216.34/c","password":""}`, h.HandleUpdateRepository, p)
	if rr.Code != http.StatusOK || rs.pw[id] != "" {
		t.Fatalf("cleared password on http: status %d %s", rr.Code, rr.Body)
	}
}

// A kept password must never follow the repository to another origin: the next
// check would send it to whoever runs that host.
func TestRepositories_UpdateRefusesKeptPasswordToNewOrigin(t *testing.T) {
	h, rs, _, _ := repoHandler(t)
	id, _ := rs.Create(t.Context(), Repository{Name: "x", Kind: RepoHTTP, URL: "https://93.184.216.34/c", Username: "bot"}, "pw", "a")
	p := map[string]string{"id": strconv.FormatInt(id, 10)}
	for _, body := range []string{
		`{"name":"x","kind":"http","url":"https://93.184.216.35/c","username":"bot"}`,
		`{"name":"x","kind":"http","url":"https://93.184.216.34:8443/c","username":"bot"}`,
		`{"name":"x","kind":"oci","url":"oci://93.184.216.35/c","username":"bot"}`,
	} {
		rr := doReq(t, adminUser, "local", http.MethodPut, "/", body, h.HandleUpdateRepository, p)
		if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "Enter the password again") {
			t.Fatalf("%s: status %d %s", body, rr.Code, rr.Body)
		}
		if got := rs.repos[id].URL; got != "https://93.184.216.34/c" || rs.pw[id] != "pw" {
			t.Fatalf("%s: store changed: %s %q", body, got, rs.pw[id])
		}
	}
	// Same origin, another path keeps the password.
	rr := doReq(t, adminUser, "local", http.MethodPut, "/", `{"name":"x","kind":"http","url":"https://93.184.216.34/d","username":"bot"}`, h.HandleUpdateRepository, p)
	if rr.Code != http.StatusOK || rs.pw[id] != "pw" {
		t.Fatalf("same origin: status %d %s", rr.Code, rr.Body)
	}
	// oci at the same host is the same https origin.
	rr = doReq(t, adminUser, "local", http.MethodPut, "/", `{"name":"x","kind":"oci","url":"oci://93.184.216.34/d","username":"bot"}`, h.HandleUpdateRepository, p)
	if rr.Code != http.StatusOK || rs.pw[id] != "pw" {
		t.Fatalf("oci same origin: status %d %s", rr.Code, rr.Body)
	}
	// A new password may go anywhere.
	rr = doReq(t, adminUser, "local", http.MethodPut, "/", `{"name":"x","kind":"http","url":"https://93.184.216.35/c","username":"bot","password":"new"}`, h.HandleUpdateRepository, p)
	if rr.Code != http.StatusOK || rs.pw[id] != "new" {
		t.Fatalf("new password: status %d %s", rr.Code, rr.Body)
	}
	// No stored password: a username alone may move.
	id2, _ := rs.Create(t.Context(), Repository{Name: "y", Kind: RepoHTTP, URL: "https://93.184.216.34/c", Username: "bot"}, "", "a")
	rr = doReq(t, adminUser, "local", http.MethodPut, "/", `{"name":"y","kind":"http","url":"https://93.184.216.35/c","username":"bot"}`, h.HandleUpdateRepository, map[string]string{"id": strconv.FormatInt(id2, 10)})
	if rr.Code != http.StatusOK {
		t.Fatalf("username only: status %d %s", rr.Code, rr.Body)
	}
}

func TestRepositories_NameTakenAndUnknownID(t *testing.T) {
	h, rs, _, _ := repoHandler(t)
	_, _ = rs.Create(t.Context(), Repository{Name: "x", Kind: RepoHTTP, URL: "https://93.184.216.34/c"}, "", "a")
	rr := doReq(t, adminUser, "local", http.MethodPost, "/", `{"name":"x","kind":"http","url":"https://93.184.216.34/c"}`, h.HandleCreateRepository, nil)
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "repository_name_taken") {
		t.Errorf("name taken: status %d body %s", rr.Code, rr.Body)
	}
	rr = doReq(t, adminUser, "local", http.MethodPut, "/", `{"name":"y","kind":"http","url":"https://93.184.216.34/c"}`, h.HandleUpdateRepository, map[string]string{"id": "99"})
	if rr.Code != http.StatusNotFound {
		t.Errorf("update unknown: status %d", rr.Code)
	}
	rr = doReq(t, adminUser, "local", http.MethodDelete, "/", "", h.HandleDeleteRepository, map[string]string{"id": "99"})
	if rr.Code != http.StatusNotFound {
		t.Errorf("delete unknown: status %d", rr.Code)
	}
}

func TestRepositories_NoDatabase503(t *testing.T) {
	h := newTestHandler(t, &fakeClients{cs: seeded(t)})
	if rr := do(t, testUser, "local", "/helm/repositories", h.HandleListRepositories, nil); rr.Code != http.StatusServiceUnavailable {
		t.Errorf("list: status %d", rr.Code)
	}
	if rr := doReq(t, adminUser, "local", http.MethodPost, "/", `{}`, h.HandleCreateRepository, nil); rr.Code != http.StatusServiceUnavailable {
		t.Errorf("create: status %d", rr.Code)
	}
}

func TestRepositories_UserListHasNoCredentials(t *testing.T) {
	h, rs, _, _ := repoHandler(t)
	_, _ = rs.Create(t.Context(), Repository{Name: "x", Kind: RepoHTTP, URL: "https://93.184.216.34/c", Username: "bot"}, "pw", "a")
	rr := do(t, testUser, "local", "/helm/repositories", h.HandleListRepositories, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d", rr.Code)
	}
	body := rr.Body.String()
	if strings.Contains(body, "username") || strings.Contains(body, "hasPassword") || strings.Contains(body, "bot") ||
		!strings.Contains(body, `"name":"x"`) || !strings.Contains(body, `"url":"https://93.184.216.34/c"`) {
		t.Fatalf("body %s", body)
	}
}

func TestRepositories_DeleteRetriggersLinkedReleases(t *testing.T) {
	h, rs, fa, fc := repoHandler(t)
	id, _ := rs.Create(t.Context(), Repository{Name: "x", Kind: RepoHTTP, URL: "https://93.184.216.34/c"}, "", "a")
	k := ReleaseKey{"local", "a", "web"}
	rs.links[id] = []ReleaseKey{k}
	rr := doReq(t, adminUser, "local", http.MethodDelete, "/", "", h.HandleDeleteRepository, map[string]string{"id": strconv.FormatInt(id, 10)})
	if rr.Code != http.StatusNoContent {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	if !slices.Equal(fc.one, []ReleaseKey{k}) {
		t.Fatalf("TriggerOne = %v, want %v", fc.one, k)
	}
	e := fa.snapshot()
	if len(e) != 1 || e[0].Action != "helm_repository_delete" || !strings.Contains(e[0].Detail, "1 link") {
		t.Fatalf("audit = %+v", e)
	}
}

func TestLinkSource_RepositoryAndOCI(t *testing.T) {
	h, rs, _, _ := repoHandler(t)
	fs := h.store.(*fakeStore)
	id, _ := rs.Create(t.Context(), Repository{Name: "x", Kind: RepoHTTP, URL: "https://93.184.216.34/c"}, "", "a")
	ok := `{"kind":"repository","ref":"` + strconv.FormatInt(id, 10) + `"}`
	if rr := doReq(t, testUser, "local", http.MethodPut, "/", ok, h.HandleLinkSource, webParams); rr.Code != http.StatusOK {
		t.Fatalf("known repository: status %d %s", rr.Code, rr.Body)
	}
	if l := fs.links[fkey("local", "a", "web")]; l == nil || l.Kind != SourceRepository {
		t.Fatalf("link = %+v", l)
	}
	for _, body := range []string{`{"kind":"repository","ref":"99"}`, `{"kind":"repository","ref":"nope"}`} {
		rr := doReq(t, testUser, "local", http.MethodPut, "/", body, h.HandleLinkSource, webParams)
		if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "unknown repository") {
			t.Errorf("%s: status %d body %s", body, rr.Code, rr.Body)
		}
	}
	if rr := doReq(t, testUser, "local", http.MethodPut, "/", `{"kind":"oci","ref":"oci://10.0.0.1/x"}`, h.HandleLinkSource, webParams); rr.Code != http.StatusBadRequest {
		t.Errorf("private oci: status %d", rr.Code)
	}
	if rr := doReq(t, testUser, "local", http.MethodPut, "/", `{"kind":"oci","ref":"oci://93.184.216.34/charts/nginx"}`, h.HandleLinkSource, webParams); rr.Code != http.StatusOK {
		t.Errorf("public oci: status %d %s", rr.Code, rr.Body)
	}
	rr := doReq(t, testUser, "local", http.MethodPut, "/", `{"kind":"git","ref":"x"}`, h.HandleLinkSource, webParams)
	for _, k := range []string{"artifacthub", "repo", "repository", "oci"} {
		if !strings.Contains(rr.Body.String(), `\"`+k+`\"`) {
			t.Errorf("unknown kind text %s does not list %s", rr.Body, k)
		}
	}
}

// A tag or digest on an OCI ref would make every fetch fail: the version is appended.
func TestOCIRef_TagOrDigestRefused(t *testing.T) {
	h, rs, _, _ := repoHandler(t)
	digest := "@sha256:" + strings.Repeat("a", 64)
	for _, ref := range []string{"oci://93.184.216.34/charts/nginx:1.0", "oci://93.184.216.34/charts/nginx" + digest} {
		rr := doReq(t, testUser, "local", http.MethodPut, "/", `{"kind":"oci","ref":"`+ref+`"}`, h.HandleLinkSource, webParams)
		if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "without a tag or digest") {
			t.Errorf("link %s: status %d body %s", ref, rr.Code, rr.Body)
		}
		rr = doReq(t, adminUser, "local", http.MethodPost, "/", `{"name":"x","kind":"oci","url":"`+ref+`"}`, h.HandleCreateRepository, nil)
		if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "without a tag or digest") {
			t.Errorf("repository %s: status %d body %s", ref, rr.Code, rr.Body)
		}
	}
	if len(rs.repos) != 0 {
		t.Errorf("refused repository stored: %v", rs.repos)
	}
	if rr := doReq(t, testUser, "local", http.MethodPut, "/", `{"kind":"oci","ref":"oci://93.184.216.34/charts/nginx"}`, h.HandleLinkSource, webParams); rr.Code != http.StatusOK {
		t.Errorf("untagged link: status %d %s", rr.Code, rr.Body)
	}
	if rr := doReq(t, adminUser, "local", http.MethodPost, "/", `{"name":"x","kind":"oci","url":"oci://93.184.216.34/charts"}`, h.HandleCreateRepository, nil); rr.Code != http.StatusCreated {
		t.Errorf("untagged repository: status %d %s", rr.Code, rr.Body)
	}
}
