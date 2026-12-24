package contract

import "time"

// Thread is a backend-only snapshot of private history. Data contains the
// serialized investigation, never a session token or temporary conversation.
// Save compares Revision and advances it once. Zero is reserved for creation.
type Thread struct {
	ID, OwnerID, ClusterID string
	Revision               int64
	ExpiresAt              time.Time
	Data                   []byte `json:"-"`
}
