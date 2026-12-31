package notifications

import (
	"github.com/kubecenter/kubecenter/internal/seek"
	"testing"
	"time"
)

func TestSeekNotificationScopeAndTies(t *testing.T) {
	s := testNotifStore(t)
	ctx := t.Context()
	ns := uniqueName(t)
	_, err := s.pool.Exec(ctx, `INSERT INTO nc_notifications(source,severity,title,resource_ns,created_at) SELECT 'alert','info','x',CASE WHEN i<=5 THEN $1 ELSE $1||'-other' END,NOW() FROM generate_series(1,6)i`, ns)
	if err != nil {
		t.Fatal(err)
	}
	defer s.pool.Exec(ctx, `DELETE FROM nc_notifications WHERE resource_ns IN ($1,$1||'-other')`, ns)
	var since time.Time
	if err := s.pool.QueryRow(ctx, `SELECT created_at FROM nc_notifications WHERE resource_ns=$1 LIMIT 1`, ns).Scan(&since); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	token := "start"
	for token != "" {
		p, err := seek.Parse(token, true)
		if err != nil {
			t.Fatal(err)
		}
		rows, total, err := s.ListNotifications(ctx, ListOpts{Since: since, Until: since, UserID: ns, Namespaces: []string{ns}, Source: SourceAlert, Limit: 2, Cursor: p, ReadFilter: "unread"})
		if err != nil || total != 0 || len(rows) > 2 {
			t.Fatal(total, err)
		}
		for _, row := range rows {
			if seen[row.ID] || row.ResourceNS != ns {
				t.Fatal("wrong page")
			}
			seen[row.ID] = true
			if err := s.MarkRead(ctx, ns, row.ID, RubrikScope{}, HelmScope{}, ""); err != nil {
				t.Fatal(err)
			}
		}
		token = p.Next
	}
	// Changing read status on page one must not shift the cursor for page two.
	// A second identity sees its own unread state and only its namespace.
	for _, tc := range []struct {
		user, namespace string
		want            int
	}{
		{ns, ns, 0}, {ns + "-other", ns, 5}, {ns + "-other", ns + "-other", 1},
	} {
		rows, _, err := s.ListNotifications(ctx, ListOpts{Since: since, Until: since, UserID: tc.user, Namespaces: []string{tc.namespace}, Source: SourceAlert, Limit: 10, Cursor: &seek.Page{}, ReadFilter: "unread"})
		if err != nil || len(rows) != tc.want {
			t.Fatalf("unread=%d want=%d err=%v", len(rows), tc.want, err)
		}
	}
	if len(seen) != 5 {
		t.Fatal(len(seen))
	}
}
