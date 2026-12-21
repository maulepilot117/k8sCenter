package notifications

// security_feed_test.go — per-user security alerts in the feed (passkey plan
// U11, KTD12). A security row names its one reader; the feed, the unread
// count and mark-read admit it for that reader alone, admins included, and
// email digests never carry it. PostgreSQL-backed, through the
// KUBECENTER_TEST_DATABASE_URL gate (see store_dedup_test.go).

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kubecenter/kubecenter/internal/auth"
)

// securityRows is one security alert each for two local users, plus the ids
// and feed readers of those users and of an admin.
type securityRows struct {
	alice, bob, admin             string // local user ids
	aliceRow, bobRow              string // notification ids
	aliceRead, bobRead, adminRead string // nc_reads user ids (Kubernetes usernames)
	since                         time.Time
}

func insertSecurityRows(t *testing.T, s *Store) securityRows {
	t.Helper()
	suffix := strings.TrimPrefix(uniqueName(t), "test-dedup-")
	r := securityRows{
		alice: "sec-alice-" + suffix, bob: "sec-bob-" + suffix, admin: "sec-admin-" + suffix,
		aliceRead: "alice-" + suffix, bobRead: "bob-" + suffix, adminRead: "admin-" + suffix,
		since: time.Now().Add(-time.Second),
	}
	for _, id := range []string{r.alice, r.bob, r.admin} {
		if _, err := s.pool.Exec(t.Context(), `INSERT INTO local_users (id, username, password_phc, k8s_username)
			VALUES ($1, $1, NULL, $1)`, id); err != nil {
			t.Fatalf("writing user %s: %v", id, err)
		}
	}
	// Deleting the users deletes their alerts and read marks.
	t.Cleanup(func() {
		_, _ = s.pool.Exec(t.Context(), `DELETE FROM local_users WHERE id = ANY($1)`, []string{r.alice, r.bob, r.admin})
	})
	alert := func(target string) string {
		return mustInsert(t, s, Notification{
			Source: SourceSecurity, Severity: SeverityInfo,
			Title: "A passkey was added to your account", TargetUserID: target,
		})
	}
	r.aliceRow, r.bobRow = alert(r.alice), alert(r.bob)
	return r
}

// securityFeed lists the security rows scope admits that this test wrote.
func securityFeed(t *testing.T, s *Store, r securityRows, reader string, scope FeedScope) []string {
	t.Helper()
	got, _, err := s.ListNotifications(t.Context(), ListOpts{
		UserID: reader, Namespaces: scope.Namespaces, AllNamespaces: scope.AllNamespaces,
		Rubrik: scope.Rubrik, SecurityUser: scope.SecurityUser,
		Source: SourceSecurity, Since: r.since, Limit: 200,
	})
	if err != nil {
		t.Fatalf("ListNotifications: %v", err)
	}
	var ids []string
	for _, n := range got {
		if n.ID == r.aliceRow || n.ID == r.bobRow {
			ids = append(ids, n.ID)
		}
	}
	return ids
}

// Covers U11's feed scenario: a security alert for alice is in alice's
// feed and no one else's: not bob's, not an admin's who sees every other
// row, not an OIDC caller's.
func TestFeed_SecurityRowsReachOnlyTheirTarget(t *testing.T) {
	s := testNotifStore(t)
	r := insertSecurityRows(t, s)
	admin := FeedScope{AllNamespaces: true, Rubrik: RubrikScope{All: true}}

	for _, tc := range []struct {
		name   string
		reader string
		scope  FeedScope
		want   []string
	}{
		{"alice", r.aliceRead, FeedScope{SecurityUser: r.alice}, []string{r.aliceRow}},
		{"bob", r.bobRead, FeedScope{SecurityUser: r.bob}, []string{r.bobRow}},
		{"an admin", r.adminRead, FeedScope{AllNamespaces: true, Rubrik: RubrikScope{All: true}, SecurityUser: r.admin}, nil},
		{"an OIDC admin", r.adminRead, admin, nil},
	} {
		if got := securityFeed(t, s, r, tc.reader, tc.scope); strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Errorf("%s sees %v; want %v", tc.name, got, tc.want)
		}
	}
}

// The unread count includes a user's own alert and no one else's. Other
// packages may write cluster-scoped rows meanwhile, so the count is taken
// as a difference and retried until it is stable.
func TestFeed_SecurityUnreadCount(t *testing.T) {
	s := testNotifStore(t)
	r := insertSecurityRows(t, s)
	count := func(scope FeedScope) int {
		c, err := s.UnreadCount(t.Context(), r.aliceRead, scope)
		if err != nil {
			t.Fatalf("UnreadCount: %v", err)
		}
		return c
	}
	for _, tc := range []struct {
		name  string
		scope FeedScope
		extra int
	}{
		{"alice's own alert", FeedScope{SecurityUser: r.alice}, 1},
		{"a user with no alerts of their own", FeedScope{SecurityUser: r.admin}, 0},
		{"an admin's scope", FeedScope{AllNamespaces: true, Rubrik: RubrikScope{All: true}, SecurityUser: r.admin}, 0},
	} {
		base := FeedScope{Namespaces: tc.scope.Namespaces, AllNamespaces: tc.scope.AllNamespaces, Rubrik: tc.scope.Rubrik}
		var got int
		for range 5 {
			before, with, after := count(base), count(tc.scope), count(base)
			if before == after {
				got = with - before
				break
			}
			got = -1
		}
		if got != tc.extra {
			t.Errorf("%s adds %d to the unread count; want %d", tc.name, got, tc.extra)
		}
	}
}

func readMarks(t *testing.T, s *Store, reader, notificationID string) int {
	t.Helper()
	var n int
	if err := s.pool.QueryRow(t.Context(), `SELECT count(*) FROM nc_reads WHERE user_id = $1 AND notification_id = $2`,
		reader, notificationID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Mark-read and mark-all-read leave another user's alert unread, admins
// included, and still succeed; a user marks their own.
func TestFeed_SecurityMarkRead(t *testing.T) {
	s := testNotifStore(t)
	r := insertSecurityRows(t, s)
	ctx := t.Context()

	if err := s.MarkRead(ctx, r.adminRead, r.aliceRow, RubrikScope{All: true}, HelmScope{All: true}, r.admin); err != nil {
		t.Fatalf("admin marking alice's alert: %v", err)
	}
	if err := s.MarkRead(ctx, r.bobRead, r.aliceRow, RubrikScope{}, HelmScope{}, ""); err != nil {
		t.Fatalf("a caller with no local account marking alice's alert: %v", err)
	}
	if readMarks(t, s, r.adminRead, r.aliceRow)+readMarks(t, s, r.bobRead, r.aliceRow) != 0 {
		t.Error("another user marked alice's alert read")
	}
	if err := s.MarkRead(ctx, r.aliceRead, r.aliceRow, RubrikScope{}, HelmScope{}, r.alice); err != nil {
		t.Fatalf("alice marking her alert: %v", err)
	}
	if readMarks(t, s, r.aliceRead, r.aliceRow) != 1 {
		t.Error("alice could not mark her own alert read")
	}

	if err := s.MarkAllRead(ctx, r.bobRead, RubrikScope{All: true}, HelmScope{All: true}, r.bob); err != nil {
		t.Fatalf("MarkAllRead: %v", err)
	}
	if readMarks(t, s, r.bobRead, r.aliceRow) != 0 {
		t.Error("mark-all-read marked another user's alert")
	}
	if readMarks(t, s, r.bobRead, r.bobRow) != 1 {
		t.Error("mark-all-read skipped the caller's own alert")
	}
	if err := s.MarkAllRead(ctx, r.adminRead, RubrikScope{All: true}, HelmScope{All: true}, ""); err != nil {
		t.Fatalf("MarkAllRead without a local account: %v", err)
	}
	if readMarks(t, s, r.adminRead, r.bobRow) != 0 {
		t.Error("mark-all-read without a local account marked a security alert")
	}
}

// Email digests never carry a security row, whatever the rule filters say.
func TestNotificationsSince_SkipsSecurityRows(t *testing.T) {
	s := testNotifStore(t)
	r := insertSecurityRows(t, s)
	for _, filter := range [][]string{nil, {"security"}} {
		got, err := s.NotificationsSince(t.Context(), r.since, nil, filter, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range got {
			if n.ID == r.aliceRow || n.ID == r.bobRow || n.Source == SourceSecurity {
				t.Errorf("source filter %v: the digest query returned security row %s", filter, n.ID)
			}
		}
	}
}

// Covers the handlers' half (KTD12): each feed route scopes security rows
// to the caller's local account. An OIDC admin whose subject happens to
// equal a local user's id sees none of that user's alerts.
func TestHandler_SecurityRowsFollowTheCaller(t *testing.T) {
	s := testNotifStore(t)
	r := insertSecurityRows(t, s)
	h := &Handler{Service: &NotificationService{store: s}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	alice := &auth.User{ID: r.alice, Username: "alice", KubernetesUsername: r.aliceRead, Provider: "local", Roles: []string{"admin"}}
	oidc := &auth.User{ID: r.bob, Username: "carol", KubernetesUsername: r.adminRead, Provider: "oidc", Roles: []string{"admin"}}

	call := func(u *auth.User, handler http.HandlerFunc, method, target, id string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, nil)
		ctx := auth.ContextWithUser(req.Context(), u)
		if id != "" {
			rctx := chi.NewRouteContext()
			rctx.URLParams.Add("id", id)
			ctx = context.WithValue(ctx, chi.RouteCtxKey, rctx)
		}
		w := httptest.NewRecorder()
		handler(w, req.WithContext(ctx))
		return w
	}
	list := func(u *auth.User) []string {
		w := call(u, h.HandleList, http.MethodGet, "/notifications?source=security&limit=200&since="+r.since.UTC().Format(time.RFC3339), "")
		var resp struct {
			Data []Notification `json:"data"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &resp) != nil {
			t.Fatalf("list: %d %s", w.Code, w.Body.String())
		}
		var ids []string
		for _, n := range resp.Data {
			if n.ID == r.aliceRow || n.ID == r.bobRow {
				ids = append(ids, n.ID)
			}
		}
		return ids
	}
	if got := list(alice); strings.Join(got, ",") != r.aliceRow {
		t.Errorf("alice's feed = %v; want only her alert", got)
	}
	if got := list(oidc); len(got) != 0 {
		t.Errorf("the OIDC admin's feed = %v; want no security alerts", got)
	}

	// Unread: alice's scope differs from the OIDC admin's (same reader, both
	// admins) by exactly her one unread alert.
	unread := func(u *auth.User) int {
		w := call(u, h.HandleUnreadCount, http.MethodGet, "/notifications/unread-count", "")
		var resp struct {
			Data struct {
				Count int `json:"count"`
			} `json:"data"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &resp) != nil {
			t.Fatalf("unread count: %d %s", w.Code, w.Body.String())
		}
		return resp.Data.Count
	}
	aliceAsReader := *oidc
	aliceAsReader.KubernetesUsername = r.aliceRead
	diff := -1
	for range 5 {
		before, with, after := unread(&aliceAsReader), unread(alice), unread(&aliceAsReader)
		if before == after {
			diff = with - before
			break
		}
	}
	if diff != 1 {
		t.Errorf("alice's unread count exceeds an OIDC admin's by %d; want 1 (her alert)", diff)
	}

	if w := call(oidc, h.HandleMarkRead, http.MethodPost, "/notifications/x/read", r.bobRow); w.Code != http.StatusNoContent {
		t.Fatalf("OIDC mark-read: %d", w.Code)
	}
	if readMarks(t, s, r.adminRead, r.bobRow) != 0 {
		t.Error("the OIDC admin marked bob's alert read")
	}
	if w := call(alice, h.HandleMarkRead, http.MethodPost, "/notifications/x/read", r.aliceRow); w.Code != http.StatusNoContent {
		t.Fatalf("alice mark-read: %d", w.Code)
	}
	if readMarks(t, s, r.aliceRead, r.aliceRow) != 1 {
		t.Error("alice could not mark her alert read through the handler")
	}
	if w := call(oidc, h.HandleMarkAllRead, http.MethodPost, "/notifications/read-all", ""); w.Code != http.StatusNoContent {
		t.Fatalf("OIDC mark-all-read: %d", w.Code)
	}
	if readMarks(t, s, r.adminRead, r.bobRow)+readMarks(t, s, r.adminRead, r.aliceRow) != 0 {
		t.Error("the OIDC admin's mark-all-read marked security alerts")
	}
	bob := &auth.User{ID: r.bob, Username: "bob", KubernetesUsername: r.bobRead, Provider: "local", Roles: []string{"admin"}}
	if w := call(bob, h.HandleMarkAllRead, http.MethodPost, "/notifications/read-all", ""); w.Code != http.StatusNoContent {
		t.Fatalf("bob mark-all-read: %d", w.Code)
	}
	if readMarks(t, s, r.bobRead, r.bobRow) != 1 {
		t.Error("bob's mark-all-read skipped his own alert")
	}
}

func TestSecurityUser(t *testing.T) {
	for _, tc := range []struct {
		provider, want string
	}{{"local", "u1"}, {"oidc", ""}, {"ldap", ""}} {
		if got := securityUser(&auth.User{ID: "u1", Provider: tc.provider}); got != tc.want {
			t.Errorf("%s: securityUser = %q; want %q", tc.provider, got, tc.want)
		}
	}
}

// localUser writes a local user for this test and returns its id. Deleting
// it on cleanup deletes its alerts.
func localUser(t *testing.T, s *Store) string {
	t.Helper()
	id := "sec-user-" + strings.TrimPrefix(uniqueName(t), "test-dedup-")
	if _, err := s.pool.Exec(t.Context(), `INSERT INTO local_users (id, username, password_phc, k8s_username)
		VALUES ($1, $1, NULL, $1)`, id); err != nil {
		t.Fatalf("writing user: %v", err)
	}
	t.Cleanup(func() { _, _ = s.pool.Exec(context.Background(), `DELETE FROM local_users WHERE id = $1`, id) })
	return id
}

// securityAlerts returns the user's security alerts, newest first.
func securityAlerts(t *testing.T, s *Store, userID string) []Notification {
	t.Helper()
	got, _, err := s.ListNotifications(t.Context(), ListOpts{
		UserID: "reader-" + userID, SecurityUser: userID, Source: SourceSecurity, Limit: 200,
	})
	if err != nil {
		t.Fatalf("ListNotifications: %v", err)
	}
	return got
}

// Covers R20 and U11's emission scenarios: each event reaches its user's
// feed with its fixed text (and the passkey's name when given), is pushed
// live as its id alone and queued for no channel, and two identical events
// within the dedup window are two alerts.
func TestEmitSecurityAlert(t *testing.T) {
	st := testNotifStore(t)
	for event, text := range securityAlertText {
		t.Run(string(event), func(t *testing.T) {
			svc, rec := newTestService(st)
			user := localUser(t, st)
			for range 2 {
				if err := svc.EmitSecurityAlert(t.Context(), user, event, "Work laptop"); err != nil {
					t.Fatalf("EmitSecurityAlert: %v", err)
				}
			}
			got := securityAlerts(t, st, user)
			if len(got) != 2 {
				t.Fatalf("alerts = %d; want 2 (identical events are never deduplicated)", len(got))
			}
			for _, n := range got {
				if n.Title != text.title || n.Severity != text.severity || n.Message != "Passkey: Work laptop. "+text.message {
					t.Errorf("alert = %q/%s/%q; want %q/%s with the passkey named", n.Title, n.Severity, n.Message, text.title, text.severity)
				}
			}
			calls := rec.take()
			if len(calls) != 2 {
				t.Fatalf("broadcasts = %d; want 2", len(calls))
			}
			for _, c := range calls {
				if c.payload != fmt.Sprintf(`{"id":%q}`, c.name) {
					t.Errorf("live push %s carries more than the id", c.payload)
				}
			}
			if len(svc.queue) != 0 {
				t.Errorf("a security alert was queued for channel dispatch")
			}
		})
	}

	// Without a passkey name the message is the event's own.
	svc, _ := newTestService(st)
	user := localUser(t, st)
	if err := svc.EmitSecurityAlert(t.Context(), user, SecurityPasswordRemoved, ""); err != nil {
		t.Fatal(err)
	}
	if got := securityAlerts(t, st, user); len(got) != 1 || got[0].Message != securityAlertText[SecurityPasswordRemoved].message {
		t.Errorf("alert without a passkey = %+v", got)
	}
}

// An unknown event, a missing user and a security notification without a
// target are refused and write nothing.
func TestEmitSecurityAlert_Refusals(t *testing.T) {
	st := testNotifStore(t)
	svc, rec := newTestService(st)
	user := localUser(t, st)
	// Each is refused by the service itself, before the database's CHECKs
	// would refuse it with a less useful error.
	if err := svc.EmitSecurityAlert(t.Context(), user, SecurityEvent("passkey_renamed"), ""); err == nil || !strings.Contains(err.Error(), "unknown security event") {
		t.Errorf("unknown event: %v; want it refused as unknown", err)
	}
	if err := svc.EmitSecurityAlert(t.Context(), "", SecurityPasskeyAdded, ""); err == nil || !strings.Contains(err.Error(), "no target user") {
		t.Errorf("no user: %v; want it refused for its missing target", err)
	}
	res, err := svc.EmitSync(t.Context(), Notification{Source: SourceSecurity, Severity: SeverityInfo, Title: "t"})
	if res != EmitFailed || err == nil || !strings.Contains(err.Error(), "no target user") {
		t.Errorf("EmitSync of an untargeted security row = %v, %v; want EmitFailed for its missing target", res, err)
	}
	if got := securityAlerts(t, st, user); len(got) != 0 {
		t.Errorf("refused alerts were written: %+v", got)
	}
	if calls := rec.take(); len(calls) != 0 {
		t.Errorf("refused alerts were broadcast: %+v", calls)
	}
}

// A failed write is returned to the caller, which logs it (KTD20).
func TestEmitSecurityAlert_ReturnsWriteFailure(t *testing.T) {
	svc, _ := newTestService(unreachableStore(t))
	if err := svc.EmitSecurityAlert(t.Context(), "u1", SecurityPasskeyAdded, ""); err == nil {
		t.Error("a failed write was reported as success")
	}
}

// dispatch refuses a security alert outright, before any channel code runs.
func TestDispatch_RefusesSecurityAlerts(t *testing.T) {
	called := false
	svc := &NotificationService{dispatchHook: func(context.Context, Channel, Notification) error {
		called = true
		return nil
	}}
	n := Notification{Source: SourceSecurity, Severity: SeverityWarning, Title: "A passkey was added to your account", TargetUserID: "u1"}
	for _, ch := range []ChannelType{ChannelSlack, ChannelWebhook, ChannelMobilePush} {
		if err := svc.dispatch(t.Context(), Channel{Type: ch}, n); err == nil {
			t.Errorf("dispatch to %s accepted a security alert", ch)
		}
	}
	if called {
		t.Error("a security alert reached channel code")
	}
}

// A rule cannot name the security source: it would never fire.
func TestValidateRuleFilters_RefusesSecurity(t *testing.T) {
	if msg := validateRuleFilters(Rule{SourceFilter: []Source{SourceVelero, SourceSecurity}}); !strings.Contains(msg, "security") {
		t.Errorf("rule naming security: %q; want it refused", msg)
	}
	if msg := validateRuleFilters(Rule{SourceFilter: []Source{SourceVelero, SourceRubrik}}); msg != "" {
		t.Errorf("rule naming dispatchable sources: %q; want it accepted", msg)
	}
	if SourceSecurity.Dispatchable() || !SourceSecurity.Valid() || !SourceRubrik.Dispatchable() || Source("nope").Dispatchable() {
		t.Error("Dispatchable must be every valid source but security")
	}
}

// The store's SQL literal is the source constant.
func TestSecuritySourceLiteral(t *testing.T) {
	if securitySource != "'"+string(SourceSecurity)+"'" {
		t.Fatalf("securitySource = %s; want the quoted SourceSecurity", securitySource)
	}
}
