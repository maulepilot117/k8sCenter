package contract

import (
	"strings"

	"github.com/google/uuid"
)

// DeliveryRule is pinned by the installation approval. ChannelID is one
// registered mobile device UUID. RecipientID is the owner's immutable ID,
// never a Kubernetes username, group, generic webhook or shared channel.
type DeliveryRule struct {
	Incident    bool   `json:"incident"`
	ChannelID   string `json:"channelId,omitempty"`
	RecipientID string `json:"recipientId,omitempty"`
}

func (r DeliveryRule) Valid() bool {
	if r.ChannelID == "" && r.RecipientID == "" {
		return true
	}
	id, err := uuid.Parse(r.ChannelID)
	return r.Incident && err == nil && id != uuid.Nil && id.String() == r.ChannelID &&
		r.RecipientID != "" && len(r.RecipientID) <= 256 && strings.TrimSpace(r.RecipientID) == r.RecipientID
}
