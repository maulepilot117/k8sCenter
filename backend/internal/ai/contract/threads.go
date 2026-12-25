package contract

import (
	"errors"
	"time"
)

// ErrThreadQuota means the lease was terminated after a worker save was refused.
var ErrThreadQuota = errors.New("AI thread content quota reached")

// Thread is a backend-only snapshot of private history. Data contains the
// serialized investigation, never a session token or temporary conversation.
// Save compares Revision and advances it once. Zero is reserved for creation.
type Thread struct {
	ID, OwnerID, ClusterID string
	Revision               int64
	ExpiresAt              time.Time
	QuotaRefused           bool
	Data                   []byte `json:"-"`
}
