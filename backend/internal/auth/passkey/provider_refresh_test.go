package passkey

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeMetadataStore mirrors store.PasskeyStore's provider metadata rules: a
// lease that only one claim wins until it is released, and a save that only
// replaces the names for a newer serial.
type fakeMetadataStore struct {
	mu          sync.Mutex
	serial      int64
	names       map[string]string
	leased      bool
	lastRetry   time.Duration
	lastFailure string
	attempts    int
}

func (f *fakeMetadataStore) ClaimProviderMetadataRefresh(_ context.Context, _ time.Duration) (int64, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.leased {
		return 0, false, nil
	}
	f.leased = true
	return f.serial, true, nil
}

func (f *fakeMetadataStore) SaveProviderMetadata(_ context.Context, serial int64, names map[string]string, refreshAfter time.Duration) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attempts++
	f.lastRetry, f.lastFailure = refreshAfter, ""
	if serial <= f.serial {
		return false, nil
	}
	f.serial, f.names = serial, names
	return true, nil
}

func (f *fakeMetadataStore) RecordProviderMetadataAttempt(_ context.Context, retryAfter time.Duration, failure string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attempts++
	f.lastRetry, f.lastFailure = retryAfter, failure
	return nil
}

func (f *fakeMetadataStore) ProviderMetadataSerial(context.Context) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.serial, nil
}

func (f *fakeMetadataStore) LoadProviderMetadata(context.Context) (int64, map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.serial, f.names, nil
}

func (f *fakeMetadataStore) expireLease() {
	f.mu.Lock()
	f.leased = false
	f.mu.Unlock()
}

const fetchedAAGUID = "2fc0579f-8113-47ea-b116-bb5a8db9202a"

func metadataDoc(serial int64, name string) string {
	return fmt.Sprintf(`{"no": %d, %q: {"friendlyNames": {"en-US": %q}, "icon": "data:image/png;base64,AA=="}}`, serial, fetchedAAGUID, name)
}

// metadataServer serves handler and records each request's localCopySerial.
type metadataServer struct {
	*httptest.Server
	mu      sync.Mutex
	serials []string
}

func newMetadataServer(t *testing.T, handler http.HandlerFunc) *metadataServer {
	t.Helper()
	m := &metadataServer{}
	m.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.serials = append(m.serials, r.URL.Query().Get("localCopySerial"))
		m.mu.Unlock()
		handler(w, r)
	}))
	t.Cleanup(m.Close)
	return m
}

func (m *metadataServer) requests() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.serials...)
}

func newTestRefresher(store ProviderMetadataStore, url string) (*ProviderRefresher, *ProviderNames, *bytes.Buffer) {
	var logs bytes.Buffer
	names := NewProviderNames()
	r := NewProviderRefresher(names, store, url, slog.New(slog.NewTextHandler(&logs, nil)))
	return r, names, &logs
}

func TestProviderRefresher_FetchesAndInstalls(t *testing.T) {
	srv := newMetadataServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, metadataDoc(85, "Fetched Manager"))
	})
	store := &fakeMetadataStore{}
	r, names, _ := newTestRefresher(store, srv.URL+"/")

	if err := r.Tick(t.Context()); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if got := names.Name(aaguidBytes(t, fetchedAAGUID)); got != "Fetched Manager" {
		t.Errorf("name after the fetch = %q", got)
	}
	if store.serial != 85 || store.lastRetry != ProviderRefreshAfter || store.lastFailure != "" {
		t.Errorf("store = serial %d, retry %v, failure %q; want 85, a day, none", store.serial, store.lastRetry, store.lastFailure)
	}
	if reqs := srv.requests(); len(reqs) != 1 || reqs[0] != "" {
		t.Errorf("requests = %q; want one, with no localCopySerial before any copy is cached", reqs)
	}

	// While the lease is held nothing is fetched.
	if err := r.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := len(srv.requests()); n != 1 {
		t.Errorf("%d requests while the lease was held; want 1", n)
	}
}

func TestProviderRefresher_NotModified(t *testing.T) {
	srv := newMetadataServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("localCopySerial") == "85" {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		_, _ = fmt.Fprint(w, metadataDoc(86, "Should Not Arrive"))
	})
	store := &fakeMetadataStore{serial: 85, names: map[string]string{fetchedAAGUID: "Cached"}, lastFailure: "earlier"}
	r, names, _ := newTestRefresher(store, srv.URL+"/?mirrorToken=abc")

	if err := r.Tick(t.Context()); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if reqs := srv.requests(); len(reqs) != 1 || reqs[0] != "85" {
		t.Errorf("localCopySerial sent = %q; want 85", reqs)
	}
	if got := names.Name(aaguidBytes(t, fetchedAAGUID)); got != "Cached" {
		t.Errorf("name = %q; want the cached copy installed and kept", got)
	}
	if store.serial != 85 || store.lastRetry != ProviderRefreshAfter || store.lastFailure != "" {
		t.Errorf("store = serial %d, retry %v, failure %q; want 85, a day, cleared", store.serial, store.lastRetry, store.lastFailure)
	}
}

// Each failure keeps the cached names, waits an hour, and a lasting outage
// logs one warning.
func TestProviderRefresher_Failures(t *testing.T) {
	for name, handler := range map[string]http.HandlerFunc{
		"rate limited": func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "Too many requests", http.StatusTooManyRequests)
		},
		"server error": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) },
		"malformed":    func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, `{"no": 90, "x": `) },
		"no serial":    func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, `{}`) },
		"oversized": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, `{"no": 90, "x": "`)
			chunk := bytes.Repeat([]byte("a"), 1<<20)
			for range MaxProviderMetadataBytes/len(chunk) + 2 {
				if _, err := w.Write(chunk); err != nil {
					return
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := newMetadataServer(t, handler)
			store := &fakeMetadataStore{serial: 85, names: map[string]string{fetchedAAGUID: "Cached"}}
			r, names, logs := newTestRefresher(store, srv.URL+"/?mirrorToken=s3cret")

			for range 2 {
				if err := r.Tick(t.Context()); err != nil {
					t.Fatalf("Tick: %v", err)
				}
				store.expireLease()
			}
			if got := names.Name(aaguidBytes(t, fetchedAAGUID)); got != "Cached" {
				t.Errorf("name = %q; want the cached copy kept", got)
			}
			if store.serial != 85 || store.lastRetry != ProviderRetryAfter || store.lastFailure == "" {
				t.Errorf("store = serial %d, retry %v, failure %q; want 85, an hour, a recorded failure", store.serial, store.lastRetry, store.lastFailure)
			}
			if n := strings.Count(logs.String(), "cannot fetch passkey provider names"); n != 1 {
				t.Errorf("%d warnings over two failed attempts; want 1\n%s", n, logs)
			}
			if strings.Contains(logs.String()+store.lastFailure, "s3cret") {
				t.Errorf("the mirror's query token leaked into logs or the stored failure")
			}
		})
	}
}

func TestProviderRefresher_RecoveryIsLogged(t *testing.T) {
	var fail sync.Mutex
	failing := true
	srv := newMetadataServer(t, func(w http.ResponseWriter, _ *http.Request) {
		fail.Lock()
		defer fail.Unlock()
		if failing {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = fmt.Fprint(w, metadataDoc(2, "Back"))
	})
	store := &fakeMetadataStore{}
	r, names, logs := newTestRefresher(store, srv.URL)
	if err := r.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	store.expireLease()
	fail.Lock()
	failing = false
	fail.Unlock()
	if err := r.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "reachable again") || names.Name(aaguidBytes(t, fetchedAAGUID)) != "Back" {
		t.Errorf("recovery not applied or not logged:\n%s", logs)
	}
}

// Until a passkey hostname is in force nothing is fetched, though stored
// copies are still installed; once one is saved, the next tick fetches.
func TestProviderRefresher_FetchesOnlyOncePasskeysAreSetUp(t *testing.T) {
	srv := newMetadataServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, metadataDoc(85, "Fetched Manager"))
	})
	store := &fakeMetadataStore{serial: 80, names: map[string]string{fetchedAAGUID: "From Another Replica"}}
	saved := &fakeHostnameStore{}
	r, names, _ := newTestRefresher(store, srv.URL+"/")
	r.FetchWhileConfigured(NewHostnames(Config{DisplayName: "k8sCenter"}, saved))

	if err := r.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := len(srv.requests()); n != 0 || store.leased {
		t.Errorf("%d requests (lease claimed %v) before a hostname was saved; want none", n, store.leased)
	}
	if got := names.Name(aaguidBytes(t, fetchedAAGUID)); got != "From Another Replica" {
		t.Errorf("name = %q; want the stored copy installed", got)
	}

	if _, err := r.hosts.Save(t.Context(), "k8s.example.com", []string{"https://k8s.example.com"}); err != nil {
		t.Fatal(err)
	}
	if err := r.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := len(srv.requests()); n != 1 {
		t.Errorf("%d requests once a hostname was saved; want 1", n)
	}
}

// With fetching off, a copy another replica stored is still installed.
func TestProviderRefresher_DisabledStillSyncs(t *testing.T) {
	store := &fakeMetadataStore{serial: 90, names: map[string]string{fetchedAAGUID: "From Another Replica"}}
	r, names, _ := newTestRefresher(store, "")
	if err := r.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := names.Name(aaguidBytes(t, fetchedAAGUID)); got != "From Another Replica" || names.Serial() != 90 {
		t.Errorf("name = %q at %d; want the stored copy", got, names.Serial())
	}
	if store.leased || store.attempts != 0 {
		t.Error("a refresher with fetching off claimed the lease or recorded an attempt")
	}
}

func TestProviderRefresher_RefusesDowngradeRedirect(t *testing.T) {
	plain := newMetadataServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, metadataDoc(99, "Downgraded"))
	})
	tlsSrv := httptest.NewTLSServer(http.RedirectHandler(plain.URL+"/", http.StatusFound))
	t.Cleanup(tlsSrv.Close)

	store := &fakeMetadataStore{}
	r, names, _ := newTestRefresher(store, tlsSrv.URL+"/")
	r.client.Transport = tlsSrv.Client().Transport // trust the test certificate only

	if err := r.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(plain.requests()) != 0 || names.Serial() != 0 || !strings.Contains(store.lastFailure, "redirect") {
		t.Errorf("https -> http redirect followed: %d plain requests, serial %d, failure %q",
			len(plain.requests()), names.Serial(), store.lastFailure)
	}
}

// Shutting down mid-fetch records nothing; the lease lapses on its own.
func TestProviderRefresher_CancelledFetch(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	srv := newMetadataServer(t, func(_ http.ResponseWriter, r *http.Request) {
		cancel()
		<-r.Context().Done()
	})
	store := &fakeMetadataStore{}
	r, _, _ := newTestRefresher(store, srv.URL)
	if err := r.Tick(ctx); err == nil {
		t.Error("Tick after cancellation = nil; want the context error")
	}
	if store.attempts != 0 {
		t.Errorf("%d attempts recorded for a cancelled fetch; want 0", store.attempts)
	}
}

// A connection failure's error repeats the request URL; a mirror's query
// token must not reach the logs or the stored failure.
func TestProviderRefresher_ConnectionErrorHidesQuery(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL + "/?mirrorToken=s3cret"
	srv.Close() // nothing listens any more

	store := &fakeMetadataStore{}
	r, _, logs := newTestRefresher(store, url)
	if err := r.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if store.lastFailure == "" || store.lastRetry != ProviderRetryAfter {
		t.Fatalf("failure %q, retry %v; want a recorded failure and an hour", store.lastFailure, store.lastRetry)
	}
	if strings.Contains(logs.String()+store.lastFailure, "s3cret") {
		t.Errorf("the mirror's query token leaked:\nstored: %s\nlogs: %s", store.lastFailure, logs)
	}
}
