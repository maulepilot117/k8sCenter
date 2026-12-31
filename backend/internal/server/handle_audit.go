package server

import (
	"github.com/kubecenter/kubecenter/internal/seek"
	"net/http"
	"strconv"
	"time"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/pkg/api"
)

// handleAuditLogs returns paginated, filterable audit log entries.
// Requires the audit logger to implement audit.Queryable (SQLiteLogger does).
func (s *Server) handleAuditLogs(w http.ResponseWriter, r *http.Request) {
	queryable, ok := s.AuditLogger.(audit.Queryable)
	if !ok {
		writeJSON(w, http.StatusServiceUnavailable, api.Response{
			Error: &api.APIError{Code: 503, Message: "audit log persistence is not enabled"},
		})
		return
	}

	q := r.URL.Query()
	params := audit.QueryParams{
		User:         q.Get("user"),
		Action:       q.Get("action"),
		ResourceKind: q.Get("kind"),
		Namespace:    q.Get("namespace"),
	}

	if since := q.Get("since"); since != "" {
		if t, err := time.Parse(time.RFC3339, since); err == nil {
			params.Since = t
		}
	}
	if until := q.Get("until"); until != "" {
		if t, err := time.Parse(time.RFC3339, until); err == nil {
			params.Until = t
		}
	}
	if page := q.Get("page"); page != "" {
		params.Page, _ = strconv.Atoi(page)
	}
	if pageSize := q.Get("pageSize"); pageSize != "" {
		params.PageSize, _ = strconv.Atoi(pageSize)
	}

	if q.Has("cursor") {
		page, err := seek.Parse(q.Get("cursor"), false)
		if err != nil || q.Has("page") || len(q["cursor"]) != 1 {
			writeJSON(w, 400, api.Response{Error: &api.APIError{Code: 400, Message: "invalid audit cursor"}})
			return
		}
		params.Cursor = page
	}
	entries, total, err := queryable.Query(r.Context(), params)
	if err != nil {
		s.Logger.Error("failed to query audit logs", "error", err)
		writeJSON(w, http.StatusInternalServerError, api.Response{
			Error: &api.APIError{Code: 500, Message: "failed to query audit logs"},
		})
		return
	}

	params.Normalize()
	if params.Cursor != nil {
		writeJSON(w, 200, map[string]any{"data": entries, "metadata": map[string]any{"continue": params.Cursor.Next, "pageSize": params.PageSize}})
		return
	}
	writeJSON(w, http.StatusOK, api.Response{
		Data: entries,
		Metadata: &api.Metadata{
			Total:    total,
			Page:     params.Page,
			PageSize: params.PageSize,
		},
	})
}
