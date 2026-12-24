package server

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/httputil"
)

// ClusterContext also accepts arbitrary short admin headers. Restrict
// persisted cluster identifiers to local and generateClusterID's format.
func validAIClusterID(id string) bool {
	return id == "local" || len(id) == 32 && strings.Trim(id, "0123456789abcdef") == ""
}

func parseAIAuditFilter(raw string) (contract.AuditFilter, bool) {
	f := contract.AuditFilter{Limit: 100}
	q, err := url.ParseQuery(raw)
	if err != nil {
		return f, false
	}
	for key, values := range q {
		if len(values) != 1 {
			return f, false
		}
		v := values[0]
		if v == "" || len(v) > 1024 || !utf8.ValidString(v) || strings.TrimSpace(v) != v || strings.IndexFunc(v, unicode.IsControl) >= 0 {
			return f, false
		}
		switch key {
		case "actorId":
			f.ActorID = v
		case "clusterId":
			if !validAIClusterID(v) {
				return f, false
			}
			f.ClusterID = v
		case "action":
			if !contract.ValidAuditAction(v) {
				return f, false
			}
			f.Action = v
		case "operationId":
			id, err := uuid.Parse(v)
			if err != nil || id == uuid.Nil || id.String() != v {
				return f, false
			}
			f.OperationID = v
		case "limit":
			f.Limit, err = strconv.Atoi(v)
			if err != nil || f.Limit < 1 || f.Limit > 100 {
				return f, false
			}
		case "since", "before":
			at, err := time.Parse(time.RFC3339Nano, v)
			if err != nil || at.IsZero() {
				return f, false
			}
			if key == "since" {
				f.Since = at.UTC()
			} else {
				f.Before = at.UTC()
			}
		default:
			return f, false
		}
	}
	return f, f.Since.IsZero() || f.Before.IsZero() || f.Since.Before(f.Before)
}

func (s *Server) handleAIAudit(w http.ResponseWriter, r *http.Request) {
	if !s.aiAvailable(w) {
		return
	}
	f, ok := parseAIAuditFilter(r.URL.RawQuery)
	if !ok {
		httputil.WriteErrorWithReason(w, 400, "Invalid AI audit filter", "invalid_request", nil)
		return
	}
	rows, err := s.AI.Audit.ListAudit(r.Context(), f)
	if err != nil {
		aiUnavailable(w)
		return
	}
	httputil.WriteData(w, rows)
}

func (s *Server) handleAIRetention(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		if !s.aiAvailable(w) {
			return
		}
		current, err := s.AI.Audit.Retention(r.Context())
		if err != nil {
			aiUnavailable(w)
			return
		}
		httputil.WriteData(w, current)
		return
	}
	var next contract.Retention
	s.aiAudited(w, r, "retention.update", &next, func(_ *auth.User, _ *contract.AuditEntry) (any, error) {
		if next.Days < 1 || next.Days > 3650 || next.Revision < 1 {
			return nil, errAIInvalid
		}
		if err := s.AI.Audit.SetRetention(r.Context(), next); err != nil {
			return nil, err
		}
		next.Revision++
		return next, nil
	})
}
