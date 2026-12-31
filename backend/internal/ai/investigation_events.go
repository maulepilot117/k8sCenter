package ai

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"
	"unicode/utf8"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

// Index only committed observations and screened assistant messages. The
// index shares their encryption, 1 MiB limit and lifetime (including RAM-only
// conversations). Handoff begins a new sequence after all prior content.
type answerLog struct {
	Messages, Evidence int
	Frames             []answerRef
}

type answerRef struct {
	Kind  string
	State string `json:",omitempty"`
	Index int    `json:",omitempty"`
	Start int    `json:",omitempty"`
	End   int    `json:",omitempty"`
}

func (h *history) recordAnswer(newJob, consent bool) {
	log := &h.Answers
	if newJob {
		*log = answerLog{Messages: len(h.Messages), Evidence: len(h.Evidence)}
	}
	for ; log.Evidence < len(h.Evidence); log.Evidence++ {
		log.Frames = append(log.Frames, answerRef{Kind: "citation", Index: log.Evidence})
	}
	for ; log.Messages < len(h.Messages); log.Messages++ {
		m := h.Messages[log.Messages]
		if m.Role != "assistant" {
			continue
		}
		// Even worst-case six-byte JSON escapes fit a 100 KiB line.
		for offset := 0; offset < len(m.Content); {
			end := min(offset+(16<<10), len(m.Content))
			for end < len(m.Content) && !utf8.RuneStart(m.Content[end]) {
				end--
			}
			log.Frames = append(log.Frames, answerRef{Kind: "delta", Index: log.Messages, Start: offset, End: end})
			offset = end
		}
	}
	ref := answerRef{Kind: "state", State: h.State}
	switch h.State {
	case "awaiting_consent":
		if consent {
			ref.Kind = "consent"
		}
	case "denied", "complete", "expired", "canceled", "uncertain":
		ref.Kind = "terminal"
	}
	if len(log.Frames) == 0 || log.Frames[len(log.Frames)-1] != ref {
		log.Frames = append(log.Frames, ref)
	}
}

type answerRead struct {
	after  int64
	cursor string
	frame  contract.AnswerEvent
	done   bool
}

// NextEvent is a read, never a worker action. Zero sequence means there
// is no new event yet. done distinguishes a parked or terminal snapshot.
func (i *Investigations) NextEvent(ctx context.Context, u *auth.User, cluster, id string, after int64, cursor string) (contract.AnswerEvent, bool, error) {
	read := answerRead{after: after, cursor: cursor}
	_, _, err := i.readAuthorized(ctx, u, cluster, id, &read)
	if err == contract.ErrConflict {
		return contract.AnswerEvent{}, false, nil
	}
	return read.frame, read.done, err
}

func answerCursor(h history, session string) string {
	s := h.Sources[len(h.Sources)-1].Scope
	// This is a scope tag, never authorization. Every frame requires a
	// new live session and source check even for a matching tag.
	data, _ := json.Marshal([]string{h.ID, h.JobID, s.ActorID, session, s.ClusterID, s.Generation, s.BindingID})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (a *answerRead) next(h history, session string, r *investigation) error {
	// Stop can cancel while waiting for this lock. Sweep skips a locked
	// run, so a temporary expiry must also be checked after authorization.
	if r != nil && (r.lifetime.Err() != nil || h.Temporary && !r.deadline.After(time.Now())) {
		return contract.ErrNoJob
	}
	return a.frameAfter(h, session, r != nil, r != nil && r.parked)
}

// This also serves immutable progress snapshots without reading run fields
// that can change while the worker owns the lock.
func (a *answerRead) frameAfter(h history, session string, active, parked bool) error {
	cursor := answerCursor(h, session)
	frames := h.Answers.Frames
	if len(frames) == 0 || a.after < 0 || (a.after > 0 || a.cursor != "") && a.cursor != cursor {
		return contract.ErrCursorExpired
	}
	// After a restart a queued job is expired and an interrupted send is
	// uncertain. Preserve the prefix and append the recovery verdict.
	if !active && frames[len(frames)-1].State != h.State {
		frames = append(frames, answerRef{Kind: "terminal", State: h.State})
	}
	count := int64(len(frames))
	if a.after > count {
		return contract.ErrCursorExpired
	}
	if a.after == count {
		a.done = !active || parked
		return nil
	}
	f := frames[a.after]
	if active && !parked && a.after+1 == count && (f.State == "complete" || f.State == "paused" || f.Kind == "consent") {
		// Follow-ups and approvals are safe only after the lease parks.
		return nil
	}
	e := contract.AnswerEvent{JobID: h.JobID, Sequence: a.after + 1, Cursor: cursor, Kind: f.Kind}
	switch f.Kind {
	case "delta":
		if f.Index < 0 || f.Index >= len(h.Messages) {
			return contract.ErrCursorExpired
		}
		m := h.Messages[f.Index]
		if m.Role != "assistant" || f.Start < 0 || f.Start >= f.End || f.End > len(m.Content) {
			return contract.ErrCursorExpired
		}
		e.Payload = &contract.AnswerPayload{Text: m.Content[f.Start:f.End]}
	case "citation":
		if f.Index < 0 || f.Index >= len(h.Evidence) {
			return contract.ErrCursorExpired
		}
		e.EvidenceIDs = []string{h.Evidence[f.Index].ID}
	case "state", "consent", "terminal":
		e.Payload = &contract.AnswerPayload{State: f.State}
	default:
		return contract.ErrCursorExpired
	}
	a.frame = e
	return nil
}

// Progress returns one shared, one-shot wake hint per live investigation.
// Subscribe before reading the snapshot to avoid missing a concurrent
// publication. NextEvent always performs fresh authorization.
func (i *Investigations) Progress(u *auth.User, cluster, id string) <-chan struct{} {
	r := i.lookup(id)
	if r == nil || u == nil || u.Scope != "" || r.owner != u.ID || r.session != u.SessionID || r.cluster != cluster {
		return nil
	}
	r.progressMu.Lock()
	defer r.progressMu.Unlock()
	if r.progress == nil {
		r.progress = make(chan struct{})
	}
	return r.progress
}

func (r *investigation) wakeReaders() {
	r.progressMu.Lock()
	defer r.progressMu.Unlock()
	if r.progress != nil {
		close(r.progress)
		r.progress = nil
	}
}
