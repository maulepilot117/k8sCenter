// Package knowledge manages explicitly saved, access-controlled AI context.
package knowledge

import (
	"context"
	"slices"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

type Audience struct {
	Users  []string `json:"users,omitempty"`
	Groups []string `json:"groups,omitempty"`
}

type Input struct {
	Kind      string    `json:"kind"`
	Content   string    `json:"content"`
	Audience  Audience  `json:"audience"`
	SourceIDs []string  `json:"sourceIds,omitempty"`
	ExpiresAt time.Time `json:"expiresAt,omitzero"`
	Revision  int64     `json:"revision,omitempty"`
}

// Source holds an immutable authorization snapshot for one investigation step.
// No messages, session or bearer credentials may appear here.
type Source struct {
	Grant  string
	Scope  contract.Scope
	Checks []Check
}
type Check struct {
	Kind, Target string
	ReadPins     []contract.ReadPin `json:"readPins,omitempty"`
}

func (c Check) Equal(other Check) bool {
	return c.Kind == other.Kind && c.Target == other.Target && slices.Equal(c.ReadPins, other.ReadPins)
}

type Memory struct {
	// Store loads comments only with the authorized body. They are exposed
	// exclusively by the team timeline, never by a memory read or export.
	Annotations []Annotation `json:"-"`

	ValidUntil time.Time `json:"-"` // request-scoped, never persisted
	ID         string    `json:"id"`
	Kind       string    `json:"kind"`
	OwnerID    string    `json:"ownerId"`
	ClusterID  string    `json:"clusterId"`
	Generation string    `json:"generation"`
	BindingID  string    `json:"-"`
	Audience   Audience  `json:"audience"`
	SourceIDs  []string  `json:"sourceIds,omitempty"`
	Sources    []Source  `json:"-"`
	KeyVersion int       `json:"-"`
	Content    string    `json:"content"`
	ObservedAt time.Time `json:"observedAt"`
	ExpiresAt  time.Time `json:"expiresAt"`
	Revision   int64     `json:"revision"`
}

// Store separates discovery and provenance checks from disclosure.
// LoadKnowledge must fence against deletion or revision change after authorization.
type Store interface {
	CurrentKnowledge(ctx context.Context, cluster string, ids []string) (map[string]int64, error)
	KnowledgeIDs(ctx context.Context, cluster, actor string, groups []string, page uint16) ([]string, error)
	OwnedKnowledgeIDs(ctx context.Context, cluster, owner, after string) ([]string, error)
	KnowledgeMeta(ctx context.Context, cluster, id string) (Memory, error)
	LoadKnowledge(ctx context.Context, meta Memory) (Memory, error)
	PutKnowledge(ctx context.Context, m Memory) (Memory, error)
	DeleteKnowledge(ctx context.Context, cluster, owner, id string, revision int64) error
	PurgeKnowledge(ctx context.Context) error
}

type Registration struct {
	Generation, BindingID string
	PolicyRev             int64
}

type Recorder interface {
	Record(context.Context, contract.AuditEntry) error
}

// Publisher commits a saved item and its successful audit outcome together.
type Publisher interface {
	PublishKnowledge(context.Context, Memory, contract.AuditEntry, Recorder) (Memory, error)
}

type Authority interface {
	SafeContent(text string) bool
	Principal(ctx context.Context, actor *auth.User, cluster string) (*auth.User, Registration, error)
	Capture(ctx context.Context, actor *auth.User, cluster, investigationID string) ([]Source, error)
	AuthorizeSource(ctx context.Context, actor *auth.User, src Source) (time.Time, error)
}

type Knowledge struct {
	Invalidate func(context.Context, string)
	Cluster    string
	Store      Store
	Authority  Authority
}
