package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/gorilla/websocket"
	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
	"github.com/kubecenter/kubecenter/internal/store"
	ws "github.com/kubecenter/kubecenter/internal/websocket"
)

// countingClusterRecords is a cluster registry that counts its lookups, so a
// test can prove a refusal happened before any of them.
type countingClusterRecords struct {
	mu      sync.Mutex
	records map[string]*store.ClusterRecord
	calls   int
}

func (c *countingClusterRecords) Get(_ context.Context, id string) (*store.ClusterRecord, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	rec, ok := c.records[id]
	if !ok {
		return nil, fmt.Errorf("getting cluster %s: %w", id, pgx.ErrNoRows)
	}
	return rec, nil
}

// remoteCreatedAt is the registration instant of the fake remote cluster.
var remoteCreatedAt = time.Date(2026, 10, 1, 12, 30, 0, 123456789, time.UTC)

type wsHelperFixture struct {
	url     string
	srv     *Server
	audit   *captureAudit
	records *countingClusterRecords
}

// newWSHelperFixture serves one WebSocket route through the real
// WSClusterContext middleware and wsAuthAndUpgradeFor. A connection that
// passes answers {"type":"ok","cluster":<effective id>}.
func newWSHelperFixture(t *testing.T, route wsRoute) *wsHelperFixture {
	t.Helper()
	f := &wsHelperFixture{
		srv:   testServer(t),
		audit: &captureAudit{},
		records: &countingClusterRecords{records: map[string]*store.ClusterRecord{
			"remote-1": {ID: "remote-1", CreatedAt: remoteCreatedAt},
		}},
	}
	f.srv.AuditLogger = f.audit
	f.srv.metricsClusters = f.records

	mux := chi.NewRouter()
	mux.Use(middleware.WSClusterContext)
	mux.Get("/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, _, ctx := f.srv.wsAuthAndUpgradeFor(w, r, route)
		if conn == nil {
			return
		}
		defer conn.Close()
		conn.WriteJSON(map[string]any{"type": "ok", "cluster": middleware.ClusterIDFromContext(ctx)})
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	f.url = "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	return f
}

func (f *wsHelperFixture) token(t *testing.T, admin bool) string {
	t.Helper()
	roles := []string{"viewer"}
	if admin {
		roles = []string{"admin"}
	}
	tok, err := f.srv.TokenManager.IssueAccessToken(&auth.User{
		ID: "u1", Username: "alice", KubernetesUsername: "alice", Roles: roles,
	})
	if err != nil {
		t.Fatalf("IssueAccessToken: %v", err)
	}
	return tok
}

// connect dials with an optional X-Cluster-ID header, sends the auth frame
// and returns the first frame the server answers with.
func (f *wsHelperFixture) connect(t *testing.T, header string, authMsg map[string]any) map[string]any {
	t.Helper()
	h := http.Header{"Origin": {"http://localhost"}}
	if header != "" {
		h.Set("X-Cluster-ID", header)
	}
	conn, resp, err := websocket.DefaultDialer.Dial(f.url, h)
	if err != nil {
		if resp != nil {
			t.Fatalf("dial: HTTP %d: %v", resp.StatusCode, err)
		}
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	authMsg["type"] = "auth"
	if err := conn.WriteJSON(authMsg); err != nil {
		t.Fatalf("write auth: %v", err)
	}
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var msg map[string]any
	if err := conn.ReadJSON(&msg); err != nil {
		t.Fatalf("read: %v", err)
	}
	return msg
}

func expectRefused(t *testing.T, msg map[string]any, reason string) {
	t.Helper()
	if msg["type"] != "error" || msg["reason"] != reason {
		t.Fatalf("got %v, want an error frame with reason %q", msg, reason)
	}
}

func expectCluster(t *testing.T, msg map[string]any, cluster string) {
	t.Helper()
	if msg["type"] != "ok" || msg["cluster"] != cluster {
		t.Fatalf("got %v, want an accepted connection on cluster %q", msg, cluster)
	}
}

var logsRoute = wsRoute{auditAction: audit.ActionReadLogs, auditKind: "Pod"}

// Covers AE1: a flows connection naming no cluster is never served as local.
func TestWSAuth_FlowsWithoutAnyClusterIsRefused(t *testing.T) {
	f := newWSHelperFixture(t, flowsWSRoute)
	msg := f.connect(t, "", map[string]any{"token": f.token(t, true)})
	expectRefused(t, msg, wsReasonClusterRequired)
}

func TestWSAuth_FlowsAcceptsLocalInBandOrHeader(t *testing.T) {
	f := newWSHelperFixture(t, flowsWSRoute)
	expectCluster(t, f.connect(t, "", map[string]any{"token": f.token(t, false), "clusterId": "local"}), "local")
	expectCluster(t, f.connect(t, "local", map[string]any{"token": f.token(t, false)}), "local")
	expectCluster(t, f.connect(t, "remote-1", map[string]any{"token": f.token(t, true)}), "remote-1")
}

func TestWSAuth_LogsRefuseRemoteInBand(t *testing.T) {
	f := newWSHelperFixture(t, logsRoute)
	msg := f.connect(t, "", map[string]any{"token": f.token(t, true), "clusterId": "remote-1"})
	expectRefused(t, msg, "unsupported_platform")

	// Without the requirement, a connection naming nothing is local.
	expectCluster(t, f.connect(t, "", map[string]any{"token": f.token(t, false)}), "local")
}

func TestWSAuth_HeaderConflictIsRefusedAndAudited(t *testing.T) {
	f := newWSHelperFixture(t, flowsWSRoute)
	msg := f.connect(t, "local", map[string]any{"token": f.token(t, true), "clusterId": "remote-1"})
	expectRefused(t, msg, wsReasonPinMismatch)

	f.audit.mu.Lock()
	defer f.audit.mu.Unlock()
	if len(f.audit.entries) != 1 {
		t.Fatalf("audit entries = %d, want 1", len(f.audit.entries))
	}
	e := f.audit.entries[0]
	if e.Result != audit.ResultFailure || e.ClusterID != "remote-1" || e.ResourceKind != "Flow" {
		t.Errorf("audit entry = %+v, want a Flow failure naming remote-1", e)
	}
}

func TestWSAuth_NonAdminRemoteRefusedBeforeLookup(t *testing.T) {
	f := newWSHelperFixture(t, flowsWSRoute)
	msg := f.connect(t, "", map[string]any{
		"token":      f.token(t, false),
		"clusterId":  "remote-1",
		"generation": remoteCreatedAt.Format(time.RFC3339Nano),
	})
	expectRefused(t, msg, "forbidden")

	if f.records.calls != 0 {
		t.Errorf("cluster lookups = %d, want 0 before the admin check", f.records.calls)
	}
	f.audit.mu.Lock()
	defer f.audit.mu.Unlock()
	if len(f.audit.entries) != 1 || f.audit.entries[0].ClusterID != "remote-1" {
		t.Errorf("audit entries = %+v, want one naming remote-1", f.audit.entries)
	}
}

func TestWSAuth_GenerationComparesInstants(t *testing.T) {
	f := newWSHelperFixture(t, flowsWSRoute)
	tok := f.token(t, true)

	// The same instant written with a non-UTC offset is the same registration.
	sameInstant := remoteCreatedAt.In(time.FixedZone("UTC+2", 2*60*60)).Format(time.RFC3339Nano)
	expectCluster(t, f.connect(t, "", map[string]any{"token": tok, "clusterId": "remote-1", "generation": sameInstant}), "remote-1")

	other := remoteCreatedAt.Add(time.Second).Format(time.RFC3339Nano)
	expectRefused(t, f.connect(t, "", map[string]any{"token": tok, "clusterId": "remote-1", "generation": other}), wsReasonGenerationMismatch)

	expectRefused(t, f.connect(t, "", map[string]any{"token": tok, "clusterId": "gone", "generation": other}), "cluster_unknown")

	// A missing generation is allowed.
	expectCluster(t, f.connect(t, "", map[string]any{"token": tok, "clusterId": "remote-1"}), "remote-1")

	// The local generation is the literal "local".
	expectCluster(t, f.connect(t, "", map[string]any{"token": tok, "clusterId": "local", "generation": "local"}), "local")
	expectRefused(t, f.connect(t, "", map[string]any{"token": tok, "clusterId": "local", "generation": other}), wsReasonGenerationMismatch)
}

func TestWSAuth_OverlongInBandIDIsRefused(t *testing.T) {
	f := newWSHelperFixture(t, flowsWSRoute)
	msg := f.connect(t, "", map[string]any{"token": f.token(t, true), "clusterId": strings.Repeat("a", 65)})
	expectRefused(t, msg, wsReasonClusterInvalid)
}

// failingClusterRecords is a cluster registry whose reads fail.
type failingClusterRecords struct{}

func (failingClusterRecords) Get(context.Context, string) (*store.ClusterRecord, error) {
	return nil, errors.New("connection refused")
}

// A generation that cannot be checked is refused: with no registry the
// cluster is unknown, and a registry that cannot be read is reported as such.
func TestWSAuth_GenerationLookupFailures(t *testing.T) {
	gen := remoteCreatedAt.Format(time.RFC3339Nano)

	t.Run("no registry", func(t *testing.T) {
		f := newWSHelperFixture(t, flowsWSRoute)
		f.srv.metricsClusters = nil
		f.srv.ClusterStore = nil
		msg := f.connect(t, "", map[string]any{"token": f.token(t, true), "clusterId": "remote-1", "generation": gen})
		expectRefused(t, msg, "cluster_unknown")
	})
	t.Run("registry unreadable", func(t *testing.T) {
		f := newWSHelperFixture(t, flowsWSRoute)
		f.srv.metricsClusters = failingClusterRecords{}
		msg := f.connect(t, "", map[string]any{"token": f.token(t, true), "clusterId": "remote-1", "generation": gen})
		expectRefused(t, msg, "db_unavailable")
	})
}

// The frame sizes below are literals rather than the constants, so a change
// to either limit has to change these tests too.
const (
	testAuthFrameLimit  = 16 * 1024
	testLaterFrameLimit = 4 * 1024
)

// largeAuthFrame returns an auth frame for a user in enough IdP groups that
// the frame is at least minLen bytes, so it outgrows the limit later frames
// get. The groups are what make a real token this large.
func largeAuthFrame(t *testing.T, srv *Server, minLen int) []byte {
	t.Helper()
	var groups []string
	for i := 0; ; i++ {
		groups = append(groups, fmt.Sprintf("oidc:%08d-7f3c-4a1e-9b2d-5c8e0f6a1b2c", i))
		if i%10 != 0 {
			continue
		}
		tok, err := srv.TokenManager.IssueAccessToken(&auth.User{
			ID: "u1", Username: "alice", KubernetesUsername: "alice",
			KubernetesGroups: groups, Roles: []string{"viewer"},
		})
		if err != nil {
			t.Fatalf("IssueAccessToken: %v", err)
		}
		frame, _ := json.Marshal(map[string]any{"type": "auth", "token": tok, "clusterId": "local"})
		if len(frame) >= minLen {
			return frame
		}
	}
}

// A user in many groups has a token larger than later frames may be. An
// auth frame just under the auth limit is still accepted.
func TestWSAuth_LargeTokenIsAccepted(t *testing.T) {
	f := newWSHelperFixture(t, flowsWSRoute)
	frame := largeAuthFrame(t, f.srv, testAuthFrameLimit-700)
	if len(frame) > testAuthFrameLimit {
		t.Fatalf("frame is %d bytes, want it under %d", len(frame), testAuthFrameLimit)
	}

	conn, _, err := websocket.DefaultDialer.Dial(f.url, http.Header{"Origin": {"http://localhost"}})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if err := conn.WriteMessage(websocket.TextMessage, frame); err != nil {
		t.Fatalf("write auth: %v", err)
	}
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var msg map[string]any
	if err := conn.ReadJSON(&msg); err != nil {
		t.Fatalf("read: %v", err)
	}
	expectCluster(t, msg, "local")
}

// The auth frame's allowance has its own bound, and frames after auth are
// held to the small limit again.
func TestWSAuth_FrameLimits(t *testing.T) {
	srv := testServer(t)
	mux := chi.NewRouter()
	mux.Use(middleware.WSClusterContext)
	mux.Get("/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, _, _ := srv.wsAuthAndUpgradeFor(w, r, flowsWSRoute)
		if conn == nil {
			return
		}
		defer conn.Close()
		conn.WriteJSON(map[string]any{"type": "ok"})
		if _, _, err := conn.ReadMessage(); err == nil {
			conn.WriteJSON(map[string]any{"type": "read"})
		}
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	url := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"

	// authed dials and authenticates with a token over the later-frame limit.
	authed := func(t *testing.T) *websocket.Conn {
		t.Helper()
		conn, _, err := websocket.DefaultDialer.Dial(url, http.Header{"Origin": {"http://localhost"}})
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		t.Cleanup(func() { conn.Close() })
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		conn.WriteMessage(websocket.TextMessage, largeAuthFrame(t, srv, testLaterFrameLimit+1))
		var msg map[string]any
		if err := conn.ReadJSON(&msg); err != nil || msg["type"] != "ok" {
			t.Fatalf("auth: msg=%v err=%v, want ok", msg, err)
		}
		return conn
	}

	t.Run("a frame after auth at the small limit is read", func(t *testing.T) {
		conn := authed(t)
		conn.WriteMessage(websocket.TextMessage, []byte(strings.Repeat("x", testLaterFrameLimit)))
		var msg map[string]any
		if err := conn.ReadJSON(&msg); err != nil || msg["type"] != "read" {
			t.Fatalf("msg=%v err=%v, want the frame read", msg, err)
		}
	})

	t.Run("a frame after auth over the small limit ends the stream", func(t *testing.T) {
		conn := authed(t)
		conn.WriteMessage(websocket.TextMessage, []byte(strings.Repeat("x", testLaterFrameLimit+1)))
		var msg map[string]any
		if err := conn.ReadJSON(&msg); err == nil {
			t.Fatalf("got %v, want the stream closed for an oversized frame", msg)
		}
	})

	t.Run("an auth frame over its own limit is not read", func(t *testing.T) {
		conn, _, err := websocket.DefaultDialer.Dial(url, http.Header{"Origin": {"http://localhost"}})
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		t.Cleanup(func() { conn.Close() })
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		// Under the limit this token would earn "invalid token"; over it,
		// the frame is never parsed and the connection closes.
		frame, _ := json.Marshal(map[string]any{"type": "auth", "token": strings.Repeat("x", testAuthFrameLimit)})
		conn.WriteMessage(websocket.TextMessage, frame)
		var msg map[string]any
		if err := conn.ReadJSON(&msg); err == nil {
			t.Fatalf("got %v, want the connection closed unread", msg)
		}
	})
}

// localToken mints a local user's token at a session epoch.
func localToken(t *testing.T, srv *Server, id string, epoch int64) string {
	t.Helper()
	tok, err := srv.TokenManager.IssueAccessToken(&auth.User{
		ID: id, Username: id, Provider: "local", KubernetesUsername: id, Roles: []string{"admin"}, SessionEpoch: epoch,
	})
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// Covers AE10 on pod exec and log WebSockets: a local token from an older
// session epoch is refused at sign-in on the socket, and an unreadable
// epoch is a retryable refusal, not an invalid token.
func TestWSAuth_SessionEpoch(t *testing.T) {
	f := newWSHelperFixture(t, logsRoute)
	src := &stubEpochs{epochs: map[string]int64{"alice": 2}}
	f.srv.TokenValidator = auth.NewTokenValidator(f.srv.TokenManager, src)

	expectCluster(t, f.connect(t, "", map[string]any{"token": localToken(t, f.srv, "alice", 2)}), "local")

	msg := f.connect(t, "", map[string]any{"token": localToken(t, f.srv, "alice", 1)})
	if msg["type"] != "error" || msg["message"] != "invalid token" {
		t.Errorf("older epoch = %v; want the invalid-token frame", msg)
	}
	msg = f.connect(t, "", map[string]any{"token": localToken(t, f.srv, "deleted", 0)})
	if msg["type"] != "error" || msg["message"] != "invalid token" {
		t.Errorf("deleted account = %v; want the invalid-token frame", msg)
	}

	src.set("carol", 0, errors.New("connection refused"))
	expectRefused(t, f.connect(t, "", map[string]any{"token": localToken(t, f.srv, "carol", 0)}), wsReasonSessionCheckUnavailable)
}

// enrollOnlyToken is localToken for an enroll-only session (passkey plan
// KTD14).
func enrollOnlyToken(t *testing.T, srv *Server, id string, epoch int64) string {
	t.Helper()
	tok, err := srv.TokenManager.IssueAccessToken(&auth.User{
		ID: id, Username: id, Provider: "local", KubernetesUsername: id, Roles: []string{"admin"},
		SessionEpoch: epoch, Scope: auth.ScopeEnroll,
	})
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// Covers KTD14 on pod exec and log WebSockets: an enroll-only session is
// refused with a reason that sends the client to enrollment, not with the
// invalid-token frame a client answers by refreshing.
func TestWSAuth_EnrollOnlySessionIsRefused(t *testing.T) {
	f := newWSHelperFixture(t, logsRoute)
	f.srv.TokenValidator = auth.NewTokenValidator(f.srv.TokenManager, &stubEpochs{epochs: map[string]int64{"alice": 2}})
	expectRefused(t, f.connect(t, "", map[string]any{"token": enrollOnlyToken(t, f.srv, "alice", 2)}), wsReasonEnrollmentRequired)
}

// resourcesSocket serves the resource WebSocket with a running hub and an
// epoch-checking validator, alice at epoch 2, and returns its URL.
func resourcesSocket(t *testing.T) (*Server, *stubEpochs, string) {
	t.Helper()
	srv := testServer(t)
	src := &stubEpochs{epochs: map[string]int64{"alice": 2}}
	srv.TokenValidator = auth.NewTokenValidator(srv.TokenManager, src)
	srv.Hub = ws.NewHub(srv.Logger, nil)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go srv.Hub.Run(ctx)

	ts := httptest.NewServer(http.HandlerFunc(srv.handleWSResources))
	t.Cleanup(ts.Close)
	return srv, src, "ws" + strings.TrimPrefix(ts.URL, "http")
}

// Covers AE10 on the resource WebSocket: its sign-in frame runs the same
// token check, and an unreadable epoch is a retryable close, not 4001,
// which the web client treats as permanent.
func TestWSResources_SessionEpoch(t *testing.T) {
	srv, src, url := resourcesSocket(t)

	signIn := func(token string) (string, int) {
		t.Helper()
		conn, _, err := websocket.DefaultDialer.Dial(url, http.Header{"Origin": {"http://localhost"}})
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer conn.Close()
		if err := conn.WriteJSON(map[string]any{"type": "auth", "token": token}); err != nil {
			t.Fatal(err)
		}
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		var msg map[string]any
		if err := conn.ReadJSON(&msg); err != nil {
			if ce, ok := errors.AsType[*websocket.CloseError](err); ok {
				return "", ce.Code
			}
			t.Fatalf("read: %v", err)
		}
		typ, _ := msg["type"].(string)
		return typ, 0
	}

	if typ, _ := signIn(localToken(t, srv, "alice", 2)); typ != ws.MsgTypeAuthOK {
		t.Errorf("current epoch = %q; want %q", typ, ws.MsgTypeAuthOK)
	}
	if typ, code := signIn(localToken(t, srv, "alice", 1)); typ == ws.MsgTypeAuthOK || code != 4001 {
		t.Errorf("older epoch = %q, close %d; want close 4001", typ, code)
	}
	// KTD14: an enroll-only session is refused too.
	if typ, code := signIn(enrollOnlyToken(t, srv, "alice", 2)); typ == ws.MsgTypeAuthOK || code != 4001 {
		t.Errorf("enroll-only session = %q, close %d; want close 4001", typ, code)
	}
	src.set("carol", 0, errors.New("connection refused"))
	if typ, code := signIn(localToken(t, srv, "carol", 0)); typ == ws.MsgTypeAuthOK || code != websocket.CloseTryAgainLater {
		t.Errorf("unreadable epoch = %q, close %d; want the retryable close %d", typ, code, websocket.CloseTryAgainLater)
	}
}

// Covers AE10 on an open resource WebSocket: an epoch that cannot be read
// leaves it open, and within one re-check of the epoch moving it closes
// with 4001.
func TestWSResources_OpenSocketEndsWhenSessionEpochMoves(t *testing.T) {
	prev := ws.SessionEpochRecheckInterval
	ws.SessionEpochRecheckInterval = 20 * time.Millisecond
	t.Cleanup(func() { ws.SessionEpochRecheckInterval = prev })
	srv, src, url := resourcesSocket(t)

	conn, _, err := websocket.DefaultDialer.Dial(url, http.Header{"Origin": {"http://localhost"}})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := conn.WriteJSON(map[string]any{"type": "auth", "token": localToken(t, srv, "alice", 2)}); err != nil {
		t.Fatal(err)
	}
	if msg := readFrame(t, conn); msg["type"] != ws.MsgTypeAuthOK {
		t.Fatalf("first frame = %v; want %s", msg, ws.MsgTypeAuthOK)
	}

	src.set("alice", 2, errors.New("connection refused"))
	srv.TokenValidator.InvalidateEpoch("alice")
	time.Sleep(100 * time.Millisecond)
	src.set("alice", 2, nil)
	// The socket still answers: an unreadable epoch did not close it.
	if err := conn.WriteJSON(map[string]any{"type": "ping-check"}); err != nil {
		t.Fatal(err)
	}
	if msg := readFrame(t, conn); msg["type"] != ws.MsgTypeError {
		t.Fatalf("reply after an unreadable epoch = %v; want an error frame from the open socket", msg)
	}

	src.set("alice", 3, nil)
	srv.TokenValidator.InvalidateEpoch("alice")
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		_, _, err := conn.ReadMessage()
		if err == nil {
			continue
		}
		if ce, ok := errors.AsType[*websocket.CloseError](err); !ok || ce.Code != 4001 {
			t.Fatalf("socket ended with %v; want close 4001", err)
		}
		return
	}
}
