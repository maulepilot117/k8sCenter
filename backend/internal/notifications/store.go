package notifications

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kubecenter/kubecenter/internal/seek"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/store"
)

// ErrNotFound is returned when a record does not exist.
var ErrNotFound = errors.New("not found")

// Store handles PostgreSQL CRUD for the notification center tables.
type Store struct {
	pool         *pgxpool.Pool
	masterSecret string
}

// NewStore creates a notification store backed by PostgreSQL.
func NewStore(pool *pgxpool.Pool, masterSecret string) *Store {
	return &Store{pool: pool, masterSecret: masterSecret}
}

// --- Notifications ---

// rowQuerier is the one pgx method the insert and the dedup lookup need, so
// each runs either on the pool or inside InsertDeduped's transaction.
type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// InsertNotification persists a notification and returns its ID.
func (s *Store) InsertNotification(ctx context.Context, n Notification) (string, error) {
	return insertNotification(ctx, s.pool, n)
}

func insertNotification(ctx context.Context, q rowQuerier, n Notification) (string, error) {
	var id string
	err := q.QueryRow(ctx, `
		INSERT INTO nc_notifications (source, severity, title, message, resource_kind, resource_ns, resource_name, resource_uid, cluster_id, target_user_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, NULLIF($10, ''))
		RETURNING id`,
		n.Source, n.Severity, n.Title, n.Message,
		n.ResourceKind, n.ResourceNS, n.ResourceName, n.ResourceUID, n.ClusterID, n.TargetUserID,
	).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("insert notification: %w", err)
	}
	return id, nil
}

// dedupExistsQuery is the dedup lookup. The identity is (source, kind,
// namespace, name, title, cluster, UID) inside the window.
//
// Cluster: a stored empty cluster_id is the local cluster (the column default, and what
// local-only sources and every pre-000021 row carry), so it is folded to the
// local id ($8) before comparing against the caller's id, which
// dedupClusterID has already folded the same way. Empty and "local"
// therefore match each other and never match a remote cluster id.
//
// UID: compared exactly. A legacy row has an empty resource_uid and so does not
// suppress a UID-bearing notification for the same resource; at worst one
// duplicate lands in the first window after upgrade, which is the service's
// stated preference ("better to duplicate than to drop").
//
// The leading equality columns and the created_at range are served by
// idx_nc_notif_dedup; cluster and UID are residual filters over the handful
// of rows that share the rest of the key inside the window.
//
// Window: measured from statement_timestamp(), not now(). Inside
// InsertDeduped's transaction now() is the transaction start, before the
// advisory-lock wait, and a cutoff built on it would still match a row that
// aged out during the wait. On the pool the two are the same instant.
const dedupExistsQuery = `
		SELECT EXISTS(
			SELECT 1 FROM nc_notifications
			WHERE source = $1 AND resource_kind = $2 AND resource_ns = $3
			  AND resource_name = $4 AND title = $5
			  AND resource_uid = $6
			  AND (CASE WHEN cluster_id = '' THEN $8::text ELSE cluster_id END) = $7::text
			  AND created_at > statement_timestamp() - $9::interval
		)`

// dedupClusterID folds the empty cluster id onto the local id so that the
// empty string and "local" are one cluster for dedup. Any other id is opaque and returned
// unchanged: trimming or case-folding could merge two registrations.
func dedupClusterID(clusterID string) string {
	if k8s.IsLocalClusterID(clusterID) {
		return k8s.LocalClusterID
	}
	return clusterID
}

// errDedupUnavailable marks an InsertDeduped failure that happened before
// anything was written: the transaction, the identity lock or the dedup
// lookup failed. The caller may still persist without dedup.
var errDedupUnavailable = errors.New("dedup unavailable")

// InsertDeduped persists n unless a notification with the same dedup
// identity was created within window, and reports whether it inserted.
//
// The lookup and the insert run in one transaction under a
// transaction-scoped advisory lock on the identity (dedupLockKey), so
// concurrent emits of one identity serialize: the first inserts, and each
// later one, whose lookup takes a fresh READ COMMITTED snapshot only after
// the lock is granted, sees that row and inserts nothing. A plain
// check-then-insert let every concurrent caller see "no row yet" (#590:
// two backup-assurance replicas sending one claimed intent at once).
//
// A failure before the insert wraps errDedupUnavailable and has written
// nothing. A commit failure does not: the row may or may not exist, and the
// caller's retry is absorbed by this same dedup.
func (s *Store) InsertDeduped(ctx context.Context, n Notification, window time.Duration) (string, bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", false, fmt.Errorf("%w: begin: %w", errDedupUnavailable, err)
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, dedupLockKey(n)); err != nil {
		return "", false, fmt.Errorf("%w: lock: %w", errDedupUnavailable, err)
	}
	exists, err := dedupExists(ctx, tx, n, window)
	if err != nil {
		return "", false, fmt.Errorf("%w: %w", errDedupUnavailable, err)
	}
	if exists {
		return "", false, nil
	}
	id, err := insertNotification(ctx, tx, n)
	if err != nil {
		return "", false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", false, fmt.Errorf("commit notification: %w", err)
	}
	return id, true, nil
}

// dedupLockKey is the advisory-lock key for n's dedup identity: the fields
// dedupExistsQuery compares, with the cluster folded the same way, so two
// emits that would dedup against each other always contend for one lock.
// Identities that hash alike only serialize; they never dedup each other,
// because the lookup under the lock still compares every field.
func dedupLockKey(n Notification) string {
	return strings.Join([]string{
		"nc_notifications_dedup",
		string(n.Source), n.ResourceKind, n.ResourceNS, n.ResourceName, n.Title,
		n.ResourceUID, dedupClusterID(n.ClusterID),
	}, "\x1f")
}

// dedupExists checks whether a matching notification was created within the dedup window.
// Uses database time (statement_timestamp()) to avoid clock drift between app server and PostgreSQL.
func dedupExists(ctx context.Context, q rowQuerier, n Notification, window time.Duration) (bool, error) {
	var exists bool
	err := q.QueryRow(ctx, dedupExistsQuery,
		n.Source, n.ResourceKind, n.ResourceNS, n.ResourceName, n.Title,
		n.ResourceUID, dedupClusterID(n.ClusterID), k8s.LocalClusterID,
		fmt.Sprintf("%d seconds", int(window.Seconds())),
	).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("dedup check: %w", err)
	}
	return exists, nil
}

// ListNotifications returns paginated, RBAC-filtered notifications for a user.
func (s *Store) ListNotifications(ctx context.Context, opts ListOpts) ([]Notification, int, error) {
	if opts.Limit <= 0 {
		opts.Limit = 25
	}
	if opts.Limit > 200 {
		opts.Limit = 200
	}

	args := []any{opts.UserID}
	where := "WHERE 1=1"

	clause, scopeArgs := feedClause(opts.scope(), len(args)+1)
	where += " AND " + clause
	args = append(args, scopeArgs...)
	argIdx := len(args) + 1
	if opts.Source != "" {
		where += fmt.Sprintf(" AND n.source = $%d", argIdx)
		args = append(args, string(opts.Source))
		argIdx++
	}
	if opts.Severity != "" {
		where += fmt.Sprintf(" AND n.severity = $%d", argIdx)
		args = append(args, string(opts.Severity))
		argIdx++
	}
	if !opts.Since.IsZero() {
		where += fmt.Sprintf(" AND n.created_at >= $%d", argIdx)
		args = append(args, opts.Since)
		argIdx++
	}
	if !opts.Until.IsZero() {
		where += fmt.Sprintf(" AND n.created_at <= $%d", argIdx)
		args = append(args, opts.Until)
		argIdx++
	}
	if opts.ReadFilter == "read" {
		where += " AND nr.notification_id IS NOT NULL"
	} else if opts.ReadFilter == "unread" {
		where += " AND nr.notification_id IS NULL"
	}

	var total int
	limit, offset := opts.Limit, opts.Offset
	if page := opts.Cursor; page != nil {
		page.Next = ""
		limit++
		offset = 0
		if page.ID != "" {
			where += fmt.Sprintf(" AND (n.created_at,n.id)<($%d,$%d)", argIdx, argIdx+1)
			args = append(args, page.Time, page.ID)
			argIdx += 2
		}
	} else {
		countQuery := fmt.Sprintf(`
		SELECT COUNT(*) FROM nc_notifications n
		LEFT JOIN nc_reads nr ON nr.notification_id = n.id AND nr.user_id = $1
		%s`, where)
		if err := s.pool.QueryRow(ctx, countQuery, args...).Scan(&total); err != nil {
			return nil, 0, fmt.Errorf("count notifications: %w", err)
		}

	}
	listQuery := fmt.Sprintf(`
		SELECT n.id, n.source, n.severity, n.title, n.message,
		       n.resource_kind, n.resource_ns, n.resource_name, n.resource_uid, n.cluster_id, n.created_at,
		       (nr.notification_id IS NOT NULL) AS read
		FROM nc_notifications n
		LEFT JOIN nc_reads nr ON nr.notification_id = n.id AND nr.user_id = $1
		%s
		ORDER BY n.created_at DESC,n.id DESC
		LIMIT $%d OFFSET $%d`,
		where, argIdx, argIdx+1)
	args = append(args, limit, offset)

	rows, err := s.pool.Query(ctx, listQuery, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("list notifications: %w", err)
	}
	defer rows.Close()

	var notifications []Notification
	for rows.Next() {
		if opts.Cursor != nil && len(notifications) == opts.Limit {
			last := notifications[len(notifications)-1]
			opts.Cursor.Next = seek.Encode(last.CreatedAt, last.ID)
			break
		}
		var n Notification
		if err := rows.Scan(
			&n.ID, &n.Source, &n.Severity, &n.Title, &n.Message,
			&n.ResourceKind, &n.ResourceNS, &n.ResourceName, &n.ResourceUID, &n.ClusterID, &n.CreatedAt,
			&n.Read,
		); err != nil {
			return nil, 0, fmt.Errorf("scan notification: %w", err)
		}
		notifications = append(notifications, n)
	}
	return notifications, total, rows.Err()
}

// namespaceClause returns the feed's namespace predicate over n.resource_ns,
// bound at $argIdx, and the value to bind. ok is false only when all is set,
// which adds no predicate.
//
// Without all, the predicate is always added, so an empty or nil namespaces
// admits cluster-scoped rows and no namespaced ones. Before this, the feed
// skipped the predicate for an empty list, and a non-admin whose namespace
// list came back empty saw every row.
//
// namespaces is bound as a non-nil slice because pgx sends a nil slice as
// NULL. "= ANY(NULL)" is NULL rather than false; the row would still be
// excluded, but an empty array states the intent.
func namespaceClause(all bool, namespaces []string, argIdx int) (clause string, arg []string, ok bool) {
	if all {
		return "", nil, false
	}
	if namespaces == nil {
		namespaces = []string{}
	}
	return fmt.Sprintf("(n.resource_ns = ANY($%d) OR n.resource_ns = '')", argIdx), namespaces, true
}

// rubrikSource is SourceRubrik as a SQL literal. It is a constant, so
// writing it into the query text binds nothing a caller controls.
const rubrikSource = "'" + string(SourceRubrik) + "'"

// rubrikClause returns the predicate a Rubrik row must meet to be visible in
// scope (KTD11), bound from $argIdx, and the values to bind. ok is false
// only for scope.All, which adds no predicate.
//
// A row passes when it is on the local cluster (an empty cluster id is the
// local one, as in dedup), its namespace is listed, and it was created at or
// after that namespace's creation time. An empty list passes no row. So
// does a listed namespace with no creation time, because it could not tell
// an earlier namespace's rows from the current one's.
func rubrikClause(scope RubrikScope, argIdx int) (clause string, args []any, ok bool) {
	if scope.All {
		return "", nil, false
	}
	names := make([]string, 0, len(scope.Namespaces))
	since := make([]time.Time, 0, len(scope.Namespaces))
	for _, ns := range scope.Namespaces {
		if ns.Name == "" || ns.Since.IsZero() {
			continue
		}
		names = append(names, ns.Name)
		since = append(since, ns.Since)
	}
	clause = fmt.Sprintf(`(n.resource_ns <> '' AND (n.cluster_id = '' OR n.cluster_id = $%d) AND EXISTS (
		SELECT 1 FROM unnest($%d::text[], $%d::timestamptz[]) AS v(name, since)
		WHERE v.name = n.resource_ns AND n.created_at >= v.since))`, argIdx, argIdx+1, argIdx+2)
	return clause, []any{k8s.LocalClusterID, names, since}, true
}

// securitySource is the per-user security alert source (passkey plan U11,
// KTD12, migration 000037) as a SQL literal, like rubrikSource. Its rows
// carry target_user_id, and the feed shows each only to that user.
const securitySource = "'security'"

// securityClause returns the predicate a security row must meet to be
// visible to securityUser (KTD12), bound at $argIdx, and the values to
// bind. An empty securityUser admits no security row.
func securityClause(securityUser string, argIdx int) (clause string, args []any) {
	if securityUser == "" {
		return "FALSE", nil
	}
	return fmt.Sprintf("n.target_user_id = $%d", argIdx), []any{securityUser}
}

// helmSource is SourceHelm as a SQL literal, like rubrikSource.
const helmSource = "'" + string(SourceHelm) + "'"

// helmClause returns the predicate a Helm row must meet to be visible in
// scope, bound from $argIdx, and the values to bind. ok is false only for
// scope.All. A row passes when it is on the local cluster and its namespace
// is listed; an empty list passes no row.
func helmClause(scope HelmScope, argIdx int) (clause string, args []any, ok bool) {
	if scope.All {
		return "", nil, false
	}
	names := scope.Namespaces
	if names == nil {
		names = []string{}
	}
	clause = fmt.Sprintf("(n.resource_ns <> '' AND (n.cluster_id = '' OR n.cluster_id = $%d) AND n.resource_ns = ANY($%d))", argIdx, argIdx+1)
	return clause, []any{k8s.LocalClusterID, names}, true
}

// feedClause returns the feed's visibility predicate for scope, bound from
// $argIdx, and the values to bind. Rows from every source but Rubrik, Helm
// and security keep namespaceClause unchanged, Rubrik rows meet rubrikClause
// instead, Helm rows helmClause, and security rows securityClause. There is
// always a predicate: even an admin, who sees every other row, sees only
// their own security alerts.
func feedClause(scope FeedScope, argIdx int) (clause string, args []any) {
	general, nsArg, nsOK := namespaceClause(scope.AllNamespaces, scope.Namespaces, argIdx)
	if nsOK {
		args = append(args, nsArg)
		argIdx++
	} else {
		general = "TRUE"
	}
	rubrik, rubrikArgs, rubrikOK := rubrikClause(scope.Rubrik, argIdx)
	if !rubrikOK {
		rubrik = "TRUE"
	}
	args = append(args, rubrikArgs...)
	argIdx += len(rubrikArgs)
	helm, helmArgs, helmOK := helmClause(scope.Helm, argIdx)
	if !helmOK {
		helm = "TRUE"
	}
	args = append(args, helmArgs...)
	security, securityArgs := securityClause(scope.SecurityUser, argIdx+len(helmArgs))
	args = append(args, securityArgs...)
	clause = fmt.Sprintf("((n.source NOT IN (%s, %s, %s) AND %s) OR (n.source = %s AND %s) OR (n.source = %s AND %s) OR (n.source = %s AND %s))",
		rubrikSource, helmSource, securitySource, general, rubrikSource, rubrik, helmSource, helm, securitySource, security)
	return clause, args
}

// scope returns the FeedScope opts carries.
func (opts ListOpts) scope() FeedScope {
	return FeedScope{Namespaces: opts.Namespaces, AllNamespaces: opts.AllNamespaces, Rubrik: opts.Rubrik, Helm: opts.Helm, SecurityUser: opts.SecurityUser}
}

// UnreadCount returns the number of unread notifications for a user that
// scope lets them see, as ListNotifications would list them.
func (s *Store) UnreadCount(ctx context.Context, userID string, scope FeedScope) (int, error) {
	query := `
		SELECT COUNT(*) FROM nc_notifications n
		LEFT JOIN nc_reads nr ON nr.notification_id = n.id AND nr.user_id = $1
		WHERE nr.notification_id IS NULL
		  AND n.created_at > now() - INTERVAL '30 days'`
	clause, scopeArgs := feedClause(scope, 2)
	query += " AND " + clause
	args := append([]any{userID}, scopeArgs...)

	var count int
	err := s.pool.QueryRow(ctx, query, args...).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("unread count: %w", err)
	}
	return count, nil
}

// MarkRead marks a single notification as read for a user. A Rubrik row
// outside rubrik, a Helm row outside helm, or a security row not for securityUser (the caller's
// local user id, empty for none), is left unread, and the call still
// succeeds, as it does for a visible row. Other rows keep the unfiltered
// behaviour, so an id that names no row still fails on the foreign key, as
// it always has. That difference tells a caller a hidden Rubrik, Helm or security
// id exists, which reveals nothing new: the live push already sends every
// such row's id to every subscriber.
func (s *Store) MarkRead(ctx context.Context, userID, notificationID string, rubrik RubrikScope, helm HelmScope, securityUser string) error {
	hidden := fmt.Sprintf("(n.source = %s AND n.target_user_id IS DISTINCT FROM NULLIF($3::text, ''))", securitySource)
	args := []any{userID, notificationID, securityUser}
	if clause, rubrikArgs, ok := rubrikClause(rubrik, len(args)+1); ok {
		hidden += fmt.Sprintf(" OR (n.source = %s AND NOT COALESCE(%s, FALSE))", rubrikSource, clause)
		args = append(args, rubrikArgs...)
	}
	if clause, helmArgs, ok := helmClause(helm, len(args)+1); ok {
		hidden += fmt.Sprintf(" OR (n.source = %s AND NOT COALESCE(%s, FALSE))", helmSource, clause)
		args = append(args, helmArgs...)
	}
	query := fmt.Sprintf(`
		INSERT INTO nc_reads (user_id, notification_id)
		SELECT $1::text, $2::uuid
		WHERE NOT EXISTS (
			SELECT 1 FROM nc_notifications n
			WHERE n.id = $2::uuid AND (%s))
		ON CONFLICT DO NOTHING`, hidden)
	if _, err := s.pool.Exec(ctx, query, args...); err != nil {
		return fmt.Errorf("mark read: %w", err)
	}
	return nil
}

// MarkAllRead marks all notifications as read for a user (batched to avoid
// WAL pressure). Rubrik rows outside rubrik, Helm rows outside helm, and
// security rows not for securityUser, stay unread. Other rows keep the
// unfiltered behaviour they have always had here.
func (s *Store) MarkAllRead(ctx context.Context, userID string, rubrik RubrikScope, helm HelmScope, securityUser string) error {
	query := fmt.Sprintf(`
			INSERT INTO nc_reads (user_id, notification_id)
			SELECT $1, n.id FROM nc_notifications n
			LEFT JOIN nc_reads nr ON nr.notification_id = n.id AND nr.user_id = $1
			WHERE nr.notification_id IS NULL
			  AND n.created_at > now() - INTERVAL '90 days'
			  AND (n.source <> %s OR n.target_user_id = NULLIF($2::text, ''))`, securitySource)
	args := []any{userID, securityUser}
	if clause, rubrikArgs, ok := rubrikClause(rubrik, len(args)+1); ok {
		query += fmt.Sprintf(`
			  AND (n.source <> %s OR %s)`, rubrikSource, clause)
		args = append(args, rubrikArgs...)
	}
	if clause, helmArgs, ok := helmClause(helm, len(args)+1); ok {
		query += fmt.Sprintf(`
			  AND (n.source <> %s OR %s)`, helmSource, clause)
		args = append(args, helmArgs...)
	}
	query += `
			LIMIT 5000`
	for {
		tag, err := s.pool.Exec(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("mark all read: %w", err)
		}
		if tag.RowsAffected() == 0 {
			break
		}
	}
	return nil
}

// RubrikFeedNamespaces returns the distinct namespaces of the local
// cluster's Rubrik rows: the candidates whose Rubrik visibility the feed
// asks about (KTD11). Rows with no namespace, and remote clusters' rows,
// are admin-only, so they name no candidate.
func (s *Store) RubrikFeedNamespaces(ctx context.Context) ([]string, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT DISTINCT resource_ns FROM nc_notifications
		WHERE source = `+rubrikSource+` AND resource_ns <> ''
		  AND (cluster_id = '' OR cluster_id = $1)
		ORDER BY resource_ns`, k8s.LocalClusterID)
	if err != nil {
		return nil, fmt.Errorf("rubrik feed namespaces: %w", err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("rubrik feed namespaces: %w", err)
	}
	return names, nil
}

// HelmFeedNamespaces returns the distinct namespaces of the local cluster's
// Helm rows: the candidates whose Secret access the feed asks about. Remote
// clusters' rows are admin-only, so they name no candidate.
func (s *Store) HelmFeedNamespaces(ctx context.Context) ([]string, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT DISTINCT resource_ns FROM nc_notifications
		WHERE source = `+helmSource+` AND resource_ns <> ''
		  AND (cluster_id = '' OR cluster_id = $1)
		ORDER BY resource_ns`, k8s.LocalClusterID)
	if err != nil {
		return nil, fmt.Errorf("helm feed namespaces: %w", err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("helm feed namespaces: %w", err)
	}
	return names, nil
}

// pruneBatchSize bounds one prune DELETE, so a backlog (first run after an
// upgrade, or a long outage) never holds locks on millions of rows at once.
var pruneBatchSize int64 = 5000

// PruneOlderThan deletes notifications older than the given duration, in
// batches. Returns count deleted.
func (s *Store) PruneOlderThan(ctx context.Context, age time.Duration) (int64, error) {
	cutoff := time.Now().Add(-age)
	var total int64
	for {
		tag, err := s.pool.Exec(ctx,
			`DELETE FROM nc_notifications WHERE id IN (
			     SELECT id FROM nc_notifications WHERE created_at < $1 ORDER BY created_at LIMIT $2)`,
			cutoff, pruneBatchSize)
		if err != nil {
			return total, fmt.Errorf("prune notifications: %w", err)
		}
		n := tag.RowsAffected()
		total += n
		if n < pruneBatchSize {
			return total, nil
		}
	}
}

// RecentBySource returns the most-recent persisted notification per
// (resource_kind, resource_ns, resource_name) tuple for the given source,
// optionally scoped to clusterID, created on or after `since`. Used by
// pollers (notably ESO) to seed in-memory dedupe state at startup so a
// recovery transition that happened across a process restart still
// fires an event — without seeding, the post-restart first tick
// observes Healthy, has no prior bucket recorded, and silently swallows
// the recovery.
//
// clusterID is matched as: empty-string in the parameter selects rows
// regardless of cluster_id (single-cluster install or callers that want
// the whole catalog). A non-empty parameter restricts to rows whose
// cluster_id matches OR whose cluster_id is empty (legacy rows from
// before cluster_id was populated). This avoids a multi-cluster phantom
// where cluster B inherits cluster A's prev-bucket via the (ns, name)
// seed key.
//
// The schema has no `kind` column, so callers reconstruct the event
// class (failure / stale / recovery) from severity + title.
func (s *Store) RecentBySource(ctx context.Context, source Source, clusterID string, since time.Time) ([]Notification, error) {
	query := `
		SELECT DISTINCT ON (resource_kind, resource_ns, resource_name)
		       id, source, severity, title, message,
		       resource_kind, resource_ns, resource_name, resource_uid, cluster_id, created_at
		FROM nc_notifications
		WHERE source = $1
		  AND created_at >= $2
		  AND resource_kind <> ''
		  AND resource_name <> ''`
	args := []any{source, since}
	if clusterID != "" {
		query += " AND (cluster_id = $3 OR cluster_id = '')"
		args = append(args, clusterID)
	}
	query += " ORDER BY resource_kind, resource_ns, resource_name, created_at DESC"

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("recent notifications by source: %w", err)
	}
	defer rows.Close()

	var notifications []Notification
	for rows.Next() {
		var n Notification
		if err := rows.Scan(
			&n.ID, &n.Source, &n.Severity, &n.Title, &n.Message,
			&n.ResourceKind, &n.ResourceNS, &n.ResourceName, &n.ResourceUID, &n.ClusterID, &n.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan recent notification: %w", err)
		}
		notifications = append(notifications, n)
	}
	return notifications, rows.Err()
}

// NotificationsSince returns notifications matching filters created after the given time.
// Includes namespace filtering for RBAC compliance. It feeds email digests,
// so it never returns a security row (KTD12), whatever the filters say.
func (s *Store) NotificationsSince(ctx context.Context, since time.Time, namespaces []string, sourceFilter []string, severityFilter []string) ([]Notification, error) {
	query := `
		SELECT id, source, severity, title, message,
		       resource_kind, resource_ns, resource_name, resource_uid, cluster_id, created_at
		FROM nc_notifications
		WHERE created_at > $1
		  AND source <> ` + securitySource
	args := []any{since}
	argIdx := 2

	if len(namespaces) > 0 {
		query += fmt.Sprintf(" AND (resource_ns = ANY($%d) OR resource_ns = '')", argIdx)
		args = append(args, namespaces)
		argIdx++
	}
	if len(sourceFilter) > 0 {
		query += fmt.Sprintf(" AND source = ANY($%d)", argIdx)
		args = append(args, sourceFilter)
		argIdx++
	}
	if len(severityFilter) > 0 {
		query += fmt.Sprintf(" AND severity = ANY($%d)", argIdx)
		args = append(args, severityFilter)
	}
	query += " ORDER BY created_at DESC LIMIT 500"

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("notifications since: %w", err)
	}
	defer rows.Close()

	var notifications []Notification
	for rows.Next() {
		var n Notification
		if err := rows.Scan(
			&n.ID, &n.Source, &n.Severity, &n.Title, &n.Message,
			&n.ResourceKind, &n.ResourceNS, &n.ResourceName, &n.ResourceUID, &n.ClusterID, &n.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan notification: %w", err)
		}
		notifications = append(notifications, n)
	}
	return notifications, rows.Err()
}

// --- Channels ---

// channelScanner is satisfied by both pgx.Row and pgx.Rows.
type channelScanner interface {
	Scan(dest ...any) error
}

func (s *Store) scanChannelFrom(sc channelScanner) (Channel, error) {
	var ch Channel
	var configBytes []byte
	if err := sc.Scan(
		&ch.ID, &ch.Name, &ch.Type, &configBytes, &ch.CreatedBy, &ch.CreatedAt,
		&ch.UpdatedAt, &ch.UpdatedBy, &ch.LastSentAt, &ch.LastError, &ch.LastErrorAt,
	); err != nil {
		return Channel{}, fmt.Errorf("scan channel: %w", err)
	}
	cfg, err := s.decryptConfig(configBytes)
	if err != nil {
		return Channel{}, err
	}
	ch.Config = cfg
	return ch, nil
}

// updated_by and last_error are nullable (a channel never edited, or one
// whose last send succeeded) but scan into strings, and pgx refuses NULL
// there, which failed the whole list and left dispatch with no channels.
const channelColumns = `id, name, type, config, created_by, created_at,
	updated_at, COALESCE(updated_by, ''), last_sent_at, COALESCE(last_error, ''), last_error_at`

// ListChannels returns all notification channels.
func (s *Store) ListChannels(ctx context.Context) ([]Channel, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT `+channelColumns+`
		FROM nc_channels
		ORDER BY created_at`)
	if err != nil {
		return nil, fmt.Errorf("list channels: %w", err)
	}
	defer rows.Close()

	var channels []Channel
	for rows.Next() {
		ch, err := s.scanChannelFrom(rows)
		if err != nil {
			return nil, err
		}
		channels = append(channels, ch)
	}
	return channels, rows.Err()
}

// GetChannel returns a single channel by ID.
func (s *Store) GetChannel(ctx context.Context, id string) (Channel, error) {
	row := s.pool.QueryRow(ctx, `
		SELECT `+channelColumns+`
		FROM nc_channels WHERE id = $1`, id)
	ch, err := s.scanChannelFrom(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Channel{}, ErrNotFound
	}
	return ch, err
}

// CreateChannel creates a new channel with encrypted config.
func (s *Store) CreateChannel(ctx context.Context, ch Channel) (string, error) {
	configBytes, err := s.encryptConfig(ch.Config)
	if err != nil {
		return "", err
	}

	var id string
	err = s.pool.QueryRow(ctx, `
		INSERT INTO nc_channels (name, type, config, created_by)
		VALUES ($1, $2, $3, $4)
		RETURNING id`,
		ch.Name, ch.Type, configBytes, ch.CreatedBy,
	).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("create channel: %w", err)
	}
	return id, nil
}

// UpdateChannel updates a channel's name and config. Returns ErrNotFound if ID doesn't exist.
func (s *Store) UpdateChannel(ctx context.Context, ch Channel) error {
	configBytes, err := s.encryptConfig(ch.Config)
	if err != nil {
		return err
	}

	tag, err := s.pool.Exec(ctx, `
		UPDATE nc_channels SET name = $1, config = $2, updated_at = now(), updated_by = $3
		WHERE id = $4`,
		ch.Name, configBytes, ch.UpdatedBy, ch.ID)
	if err != nil {
		return fmt.Errorf("update channel: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteChannel deletes a channel (cascades to rules). Returns ErrNotFound if ID doesn't exist.
func (s *Store) DeleteChannel(ctx context.Context, id string) error {
	tag, err := s.pool.Exec(ctx, "DELETE FROM nc_channels WHERE id = $1", id)
	if err != nil {
		return fmt.Errorf("delete channel: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateChannelError records a dispatch error on a channel.
func (s *Store) UpdateChannelError(ctx context.Context, id, errMsg string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE nc_channels SET last_error = $1, last_error_at = now() WHERE id = $2`,
		errMsg, id)
	if err != nil {
		return fmt.Errorf("update channel error: %w", err)
	}
	return nil
}

// UpdateChannelLastSent updates the last_sent_at timestamp and clears errors for digest tracking.
// UpdateChannelLastSent records a successful digest. at is the created_at of
// the newest notification it carried, so the next digest starts after it and
// a row inserted while this one was being built is not skipped.
func (s *Store) UpdateChannelLastSent(ctx context.Context, id string, at time.Time) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE nc_channels SET last_sent_at = $2, last_error = NULL, last_error_at = NULL WHERE id = $1`, id, at)
	if err != nil {
		return fmt.Errorf("update channel last sent: %w", err)
	}
	return nil
}

// --- Rules ---

// sourcesToStrings converts a Source slice to a string slice for PostgreSQL TEXT[] columns.
func sourcesToStrings(sources []Source) []string {
	out := make([]string, len(sources))
	for i, v := range sources {
		out[i] = string(v)
	}
	return out
}

// severitiesToStrings converts a Severity slice to a string slice for PostgreSQL TEXT[] columns.
func severitiesToStrings(severities []Severity) []string {
	out := make([]string, len(severities))
	for i, v := range severities {
		out[i] = string(v)
	}
	return out
}

// ListRules returns all notification rules with channel names.
func (s *Store) ListRules(ctx context.Context) ([]Rule, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT r.id, r.name, r.source_filter, r.severity_filter, r.channel_id,
		       c.name, r.enabled, r.created_by, r.created_at, r.updated_at, COALESCE(r.updated_by, '')
		FROM nc_rules r
		INNER JOIN nc_channels c ON c.id = r.channel_id
		ORDER BY r.created_at`)
	if err != nil {
		return nil, fmt.Errorf("list rules: %w", err)
	}
	defer rows.Close()

	var rules []Rule
	for rows.Next() {
		var r Rule
		if err := rows.Scan(
			&r.ID, &r.Name, &r.SourceFilter, &r.SeverityFilter, &r.ChannelID,
			&r.ChannelName, &r.Enabled, &r.CreatedBy, &r.CreatedAt, &r.UpdatedAt, &r.UpdatedBy,
		); err != nil {
			return nil, fmt.Errorf("scan rule: %w", err)
		}
		rules = append(rules, r)
	}
	return rules, rows.Err()
}

// CreateRule creates a new routing rule.
func (s *Store) CreateRule(ctx context.Context, r Rule) (string, error) {
	var id string
	err := s.pool.QueryRow(ctx, `
		INSERT INTO nc_rules (name, source_filter, severity_filter, channel_id, enabled, created_by)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING id`,
		r.Name, sourcesToStrings(r.SourceFilter), severitiesToStrings(r.SeverityFilter),
		r.ChannelID, r.Enabled, r.CreatedBy,
	).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("create rule: %w", err)
	}
	return id, nil
}

// UpdateRule updates a rule's filters, channel, and enabled state. Returns ErrNotFound if ID doesn't exist.
func (s *Store) UpdateRule(ctx context.Context, r Rule) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE nc_rules
		SET name = $1, source_filter = $2, severity_filter = $3, channel_id = $4,
		    enabled = $5, updated_at = now(), updated_by = $6
		WHERE id = $7`,
		r.Name, sourcesToStrings(r.SourceFilter), severitiesToStrings(r.SeverityFilter),
		r.ChannelID, r.Enabled, r.UpdatedBy, r.ID)
	if err != nil {
		return fmt.Errorf("update rule: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteRule deletes a routing rule. Returns ErrNotFound if ID doesn't exist.
func (s *Store) DeleteRule(ctx context.Context, id string) error {
	tag, err := s.pool.Exec(ctx, "DELETE FROM nc_rules WHERE id = $1", id)
	if err != nil {
		return fmt.Errorf("delete rule: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// --- Helpers ---

func (s *Store) encryptConfig(cfg ChannelConfig) ([]byte, error) {
	plaintext, err := json.Marshal(cfg)
	if err != nil {
		return nil, fmt.Errorf("marshal channel config: %w", err)
	}
	encrypted, err := store.Encrypt(plaintext, s.masterSecret)
	if err != nil {
		return nil, fmt.Errorf("encrypt channel config: %w", err)
	}
	return encrypted, nil
}

func (s *Store) decryptConfig(encrypted []byte) (ChannelConfig, error) {
	plaintext, err := store.Decrypt(encrypted, s.masterSecret)
	if err != nil {
		return nil, fmt.Errorf("decrypt channel config: %w", err)
	}
	var cfg ChannelConfig
	if err := json.Unmarshal(plaintext, &cfg); err != nil {
		return nil, fmt.Errorf("unmarshal channel config: %w", err)
	}
	return cfg, nil
}

// --- Mobile push devices ---

// RegisterDevice upserts a mobile push device for the user. Re-registering
// the same device_token preserves the original id and registered_at while
// bumping last_seen_at — which keeps the FCM token stable across app
// restarts and lets us drop stale devices via a periodic sweep on
// last_seen_at age.
func (s *Store) RegisterDevice(ctx context.Context, userID, deviceToken, platform string) (MobilePushDevice, error) {
	// Ordinary dispatch uses the Kubernetes username. Private monitor links
	// additionally require a registration by the same immutable local account.
	// Clear that binding on every unverified or nonlocal re-registration.
	var ownerID *string
	if u, ok := auth.UserFromContext(ctx); ok && u != nil && u.Provider == "local" &&
		u.Scope == "" && u.ID != "" && u.KubernetesUsername == userID {
		ownerID = &u.ID
	}
	var d MobilePushDevice
	err := s.pool.QueryRow(ctx, `
		INSERT INTO mobile_push_devices (user_id, device_token, platform, owner_id)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (device_token) DO UPDATE
			SET user_id = EXCLUDED.user_id,
			    owner_id = EXCLUDED.owner_id,
			    platform = EXCLUDED.platform,
			    last_seen_at = now()
		RETURNING id, user_id, device_token, platform, registered_at, last_seen_at`,
		userID, deviceToken, platform, ownerID,
	).Scan(&d.ID, &d.UserID, &d.DeviceToken, &d.Platform, &d.RegisteredAt, &d.LastSeenAt)
	if err != nil {
		return MobilePushDevice{}, fmt.Errorf("register device: %w", err)
	}
	return d, nil
}

// UnregisterDevice deletes a device by id, scoped to the calling user so
// admins on shared deployments can't accidentally remove peers' devices via
// a guessed UUID.
func (s *Store) UnregisterDevice(ctx context.Context, userID, id string) error {
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM mobile_push_devices WHERE id = $1 AND user_id = $2`,
		id, userID)
	if err != nil {
		return fmt.Errorf("unregister device: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// ListDevicesForUser returns all registered devices for the user, ordered by
// most-recently-seen first.
func (s *Store) ListDevicesForUser(ctx context.Context, userID string) ([]MobilePushDevice, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, user_id, device_token, platform, registered_at, last_seen_at
		FROM mobile_push_devices WHERE user_id = $1
		ORDER BY last_seen_at DESC`, userID)
	if err != nil {
		return nil, fmt.Errorf("list devices: %w", err)
	}
	defer rows.Close()

	var out []MobilePushDevice
	for rows.Next() {
		var d MobilePushDevice
		if err := rows.Scan(&d.ID, &d.UserID, &d.DeviceToken, &d.Platform, &d.RegisteredAt, &d.LastSeenAt); err != nil {
			return nil, fmt.Errorf("scan device: %w", err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
