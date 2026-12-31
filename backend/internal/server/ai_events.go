package server

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/knowledge"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/httputil"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
)

func (s *Server) handleAIEvents() http.HandlerFunc {
	// Limit concurrent checks independently of the admission rate. No
	// per-subscriber event queue, goroutine or detached provider call.
	slots := make(chan struct{}, 16)
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		u, ok := httputil.RequireUser(w, r)
		if !ok || !s.aiAvailable(w) {
			return
		}
		engine := s.AI.Investigations
		if engine == nil {
			aiUnavailable(w)
			return
		}
		cluster, id := middleware.ClusterIDFromContext(r.Context()), chi.URLParam(r, "id")
		if !validAIClusterID(cluster) || !validConnectionID(id) {
			httputil.WriteErrorWithReason(w, 400, "Invalid investigation request", "invalid_request", nil)
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			w.Header().Set("Retry-After", "1")
			httputil.WriteErrorWithReason(w, 429, "AI stream limit exceeded", "ai_rate_limited", nil)
			return
		}
		reader := func(ctx context.Context, after int64, cursor string) (contract.AnswerEvent, bool, error) {
			return engine.NextEvent(ctx, u, cluster, id, after, cursor)
		}
		streamWithProgress(w, r, guardAnswerSession(s.Sessions, u, reader), func() <-chan struct{} { return engine.Progress(u, cluster, id) })
	}
}

type answerNext func(context.Context, int64, string) (contract.AnswerEvent, bool, error)

// Logout removes the refresh family before canceling active work. A reader
// of retained history has no active run to cancel. Check the in-memory
// family after the final policy I/O and before returning a frame.
func guardAnswerSession(sessions *auth.SessionStore, u *auth.User, next answerNext) answerNext {
	return func(ctx context.Context, after int64, cursor string) (contract.AnswerEvent, bool, error) {
		frame, done, err := next(ctx, after, cursor)
		if err != nil {
			return contract.AnswerEvent{}, false, err
		}
		if sessions == nil || u.SessionID == "" {
			return contract.AnswerEvent{}, false, contract.ErrNoJob
		}
		row := aiLiveSession(sessions, u.ID, u.SessionID)
		if row.UserID != u.ID || row.SessionEpoch != u.SessionEpoch || row.Provider != u.Provider {
			return contract.AnswerEvent{}, false, contract.ErrNoJob
		}
		return frame, done, nil
	}
}

func streamAIEvents(w http.ResponseWriter, r *http.Request, next answerNext) {
	streamWithProgress(w, r, next, nil)
}

func streamWithProgress(w http.ResponseWriter, r *http.Request, next answerNext, wake func() <-chan struct{}) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	raw := strings.TrimPrefix(r.URL.RawQuery, "after=")
	after, err := strconv.ParseInt(raw, 10, 64)
	headers := r.Header.Values("X-AI-Cursor")
	cursor := r.Header.Get("X-AI-Cursor")
	if err != nil || after < 0 || r.URL.RawQuery != "after="+strconv.FormatInt(after, 10) || len(headers) > 1 || len(headers) == 1 && len(cursor) != 64 {
		httputil.WriteErrorWithReason(w, 400, "Invalid event request", "invalid_request", nil)
		return
	}
	if _, err := hex.DecodeString(cursor); err != nil {
		httputil.WriteErrorWithReason(w, 400, "Invalid cursor", "invalid_request", nil)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 14*time.Second)
	defer cancel()
	ctrl := http.NewResponseController(w)
	deadline, _ := ctx.Deadline()
	if ctrl.SetWriteDeadline(deadline.Add(500*time.Millisecond)) == nil {
		defer ctrl.SetWriteDeadline(time.Time{})
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	sent := false
	for ctx.Err() == nil {
		var changed <-chan struct{}
		if wake != nil {
			changed = wake()
		}
		frame, done, err := next(ctx, after, cursor)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			// Once NDJSON has started, close without an extra byte. The next
			// authenticated request sees the new status before any replay.
			if sent {
				return
			}
			switch {
			case errors.Is(err, contract.ErrNoJob), errors.Is(err, contract.ErrDispatchDenied):
				httputil.WriteErrorWithReason(w, 404, "Investigation not found", "not_found", nil)
			case errors.Is(err, contract.ErrCursorExpired):
				httputil.WriteErrorWithReason(w, 409, "Reload investigation", "cursor_expired", nil)
			default:
				aiUnavailable(w)
			}
			return
		}
		if done {
			if !sent {
				w.WriteHeader(http.StatusNoContent)
			}
			return
		}
		if frame.Sequence == 0 {
			select {
			case <-ctx.Done():
				return
			case <-changed:
				continue
			case <-time.After(750 * time.Millisecond):
				continue
			}
		}
		if frame.Sequence != after+1 || cursor != "" && frame.Cursor != cursor {
			if !sent {
				httputil.WriteErrorWithReason(w, 409, "Reload investigation", "cursor_expired", nil)
			}
			return
		}
		line, err := json.Marshal(frame)
		if err != nil || ctx.Err() != nil {
			return
		}
		line = append(line, '\n')
		n, err := w.Write(line)
		if err != nil || n != len(line) || ctrl.Flush() != nil {
			return
		}
		sent = true
		after, cursor = frame.Sequence, frame.Cursor
	}
}

type shareSnapshot struct {
	item  knowledge.Memory
	after int64
}

// Each request returns at most one authorized snapshot. Even an up-to-date
// subscriber must pass the full access check before learning the revision.
// Private answer cursors and investigation events are never used here.
func resumeShare(r *http.Request, k *knowledge.Knowledge, u *auth.User, investigation, item string) (any, error) {
	after, err := strconv.ParseInt(strings.TrimPrefix(r.URL.RawQuery, "after="), 10, 64)
	if err != nil || after < 0 || r.URL.RawQuery != "after="+strconv.FormatInt(after, 10) || len(r.Header.Values("X-AI-Cursor")) != 0 {
		return nil, contract.ErrInvalidJob
	}
	m, err := k.Resume(r.Context(), u, item)
	if err != nil {
		return nil, err
	}
	if m.Kind != "share" || len(m.SourceIDs) != 1 || m.SourceIDs[0] != investigation {
		return nil, contract.ErrNoJob
	}
	if after > m.Revision {
		return nil, contract.ErrConflict
	}
	return shareSnapshot{item: m, after: after}, nil
}

func writeShareSnapshot(w http.ResponseWriter, snapshot shareSnapshot) {
	if snapshot.after == snapshot.item.Revision {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("X-Accel-Buffering", "no")
	_ = json.NewEncoder(w).Encode(snapshot.item)
}
