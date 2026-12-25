package contract

import "errors"

var ErrCursorExpired = errors.New("AI answer cursor expired")

// AnswerEvent is the browser projection of an investigation's events. The
// worker Event has a separate sequence and opaque payload, neither of which
// can be accepted from or forwarded directly to a subscriber.
type AnswerEvent struct {
	JobID       string         `json:"jobId"`
	Sequence    int64          `json:"sequence"`
	Cursor      string         `json:"cursor"`
	Kind        string         `json:"kind"`
	EvidenceIDs []string       `json:"evidenceIds,omitempty"`
	Payload     *AnswerPayload `json:"payload,omitempty"`
}

// State, consent and terminal carry State. Delta carries Text. Citation
// contains only authorized evidence IDs, never raw observations.
type AnswerPayload struct {
	State string `json:"state,omitempty"`
	Text  string `json:"text,omitempty"`
}
