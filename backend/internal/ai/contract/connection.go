package contract

import "errors"

var (
	ErrConnectionLimit    = errors.New("AI connection limit reached")
	ErrInvalidConnection  = errors.New("invalid AI connection")
	ErrConnectionNotFound = errors.New("AI connection unavailable")
)

// Connection is public metadata. Credential material has a separate write
// path and is never part of a list, mutation result, or audit event.
type Connection struct {
	ID            string `json:"id"`
	OwnerID       string `json:"-"`
	LocalOwner    bool   `json:"-"` // session-derived write precondition only
	OperationID   string `json:"-"`
	Kind          string `json:"kind"`
	Endpoint      string `json:"endpoint"`
	TrustRef      string `json:"trustRef,omitempty"`
	TemplateID    string `json:"templateId,omitempty"`
	Revision      int64  `json:"revision"`
	TemplateRev   int64  `json:"templateRev,omitempty"`
	Shared        bool   `json:"shared"`
	AllowPersonal bool   `json:"allowPersonal"`
	HasCredential bool   `json:"hasCredential"`
	Revoked       bool   `json:"revoked"`
}
