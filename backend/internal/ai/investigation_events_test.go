package ai

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

func TestAnswerReplayScope(t *testing.T) {
	s := contract.Scope{ActorID: "owner", ClusterID: "prod", Generation: "one", BindingID: "binding"}
	h := history{ID: uuid.NewString(), JobID: uuid.NewString(), State: "queued", Sources: []sourceGrant{{Scope: s}}}
	h.recordAnswer(true, false)
	text := strings.Repeat("<", (16<<10)-1) + "界" + strings.Repeat(">", 16<<10)
	h.Messages = []contract.Message{{Role: "user", Content: "never replay this"}, {Role: "assistant", Content: text}}
	h.State = "complete"
	h.recordAnswer(false, false)
	cursor := answerCursor(h, "session")
	var got strings.Builder
	for n := range h.Answers.Frames {
		a := answerRead{after: int64(n), cursor: cursor}
		if err := a.next(h, "session", nil); err != nil {
			t.Fatal(err)
		}
		line, err := json.Marshal(a.frame)
		if err != nil || len(line) > 100<<10 {
			t.Fatal("invalid frame")
		}
		if a.frame.Kind == "delta" {
			if !utf8.ValidString(a.frame.Payload.Text) {
				t.Fatal("split code point")
			}
			got.WriteString(a.frame.Payload.Text)
		}
	}
	if got.String() != text {
		t.Fatal("incorrect delta reconstruction")
	}
	a := answerRead{after: 1, cursor: cursor}
	if !errors.Is(a.next(h, "other", nil), contract.ErrCursorExpired) {
		t.Fatal("session cursor reuse")
	}
	for _, field := range []*string{&h.JobID, &h.ID, &h.Sources[0].Scope.ActorID, &h.Sources[0].Scope.ClusterID, &h.Sources[0].Scope.Generation, &h.Sources[0].Scope.BindingID} {
		old := *field
		*field = "replacement"
		if !errors.Is(a.next(h, "session", nil), contract.ErrCursorExpired) {
			t.Fatal("cursor crossed scope", old)
		}
		*field = old
	}
}

func TestAnswerBusyRun(t *testing.T) {
	id := uuid.NewString()
	r := &investigation{owner: "owner", cluster: "local", session: "session"}
	i := &Investigations{active: map[string]*investigation{id: r}}
	r.mu.Lock()
	defer r.mu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, _, err := i.NextEvent(ctx, &auth.User{ID: "foreign"}, "local", id, 0, ""); !errors.Is(err, contract.ErrNoJob) {
		t.Fatal("exposed busy investigation", err)
	}
	if e, done, err := i.NextEvent(ctx, &auth.User{ID: "owner", SessionID: "session"}, "local", id, 0, ""); err != nil || done || e.Sequence != 0 {
		t.Fatal("expected idle stream", err)
	}
}

func TestAnswerExpiredDuringAuthorization(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := &investigation{lifetime: ctx, deadline: time.Now().Add(-time.Second)}
	h := history{Temporary: true, Sources: []sourceGrant{{}}, State: "queued"}
	h.recordAnswer(true, false)
	var a answerRead
	if err := a.next(h, "session", r); !errors.Is(err, contract.ErrNoJob) {
		t.Error("temporary deadline ignored", err)
	}
	r.deadline = time.Now().Add(time.Minute)
	cancel()
	if err := a.next(h, "session", r); !errors.Is(err, contract.ErrNoJob) {
		t.Error("canceled run exposed", err)
	}
}
