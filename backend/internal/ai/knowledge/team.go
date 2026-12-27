package knowledge

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

const MaxAnnotations = 32
const MaxAnnotationBytes = 1024

type Annotation struct {
	AuthorID  string    `json:"authorId"`
	Content   string    `json:"content"`
	CreatedAt time.Time `json:"createdAt"`
}

type Evidence struct {
	Kind   string `json:"kind"`
	Target string `json:"target"`
}

type Timeline struct {
	Share       Memory       `json:"share"`
	Evidence    []Evidence   `json:"evidence"`
	Annotations []Annotation `json:"annotations"`
	Report      string       `json:"report,omitempty"`
}

// Team reads the explicitly reviewed snapshot, never the owner's private
// conversation. A report or annotation must name the exact revision viewed.
func (k *Knowledge) Team(ctx context.Context, u *auth.User, investigation, share string, revision int64) (Timeline, error) {
	m, err := k.readWithAnnotations(ctx, u, share)
	if err != nil {
		return Timeline{}, err
	}
	if m.Kind != "share" || len(m.SourceIDs) != 1 || m.SourceIDs[0] != investigation {
		return Timeline{}, contract.ErrNoJob
	}
	if revision != 0 && m.Revision != revision {
		return Timeline{}, contract.ErrConflict
	}
	for _, a := range m.Annotations {
		if !k.safe(a.Content) {
			return Timeline{}, contract.ErrNoJob
		}
	}
	t := Timeline{Share: m, Evidence: []Evidence{}, Annotations: append([]Annotation{}, m.Annotations...)}
	t.Share.Annotations = nil
	// Preserve the server-recorded evidence order. Neither grant snapshots
	// nor session or agent state are part of the timeline.
	seen := map[Evidence]bool{}
	for _, src := range m.Sources {
		for _, c := range src.Checks {
			e := Evidence{Kind: c.Kind, Target: c.Target}
			if !seen[e] {
				seen[e] = true
				t.Evidence = append(t.Evidence, e)
			}
		}
	}
	return t, nil
}

func (k *Knowledge) Annotate(ctx context.Context, u *auth.User, investigation, share string, revision int64, content string) (Timeline, error) {
	if revision < 1 || len(content) > MaxAnnotationBytes || !k.safe(content) {
		return Timeline{}, contract.ErrInvalidJob
	}
	t, err := k.Team(ctx, u, investigation, share, revision)
	if err != nil {
		return Timeline{}, err
	}
	if len(t.Annotations) >= MaxAnnotations {
		return Timeline{}, contract.ErrConflict
	}
	m := t.Share
	m.Annotations = append(t.Annotations, Annotation{AuthorID: u.ID, Content: content, CreatedAt: time.Now().UTC()})
	deadline := m.ValidUntil
	m.ValidUntil = time.Time{}
	saveCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	saved, err := k.Store.PutKnowledge(saveCtx, m)
	if err != nil {
		return Timeline{}, err
	}
	if k.Invalidate != nil {
		k.Invalidate(ctx, m.ID)
	}
	saved.ValidUntil = deadline
	t.Annotations = saved.Annotations
	saved.Annotations = nil
	t.Share = saved
	return t, nil
}

// ReviewedReport formats plain text from the same authorized snapshot the
// caller reviewed. Untrusted comments never become model instructions.
func (t Timeline) ReviewedReport() string {
	if t.Share.Kind != "share" || len(t.Share.SourceIDs) != 1 {
		return ""
	}
	// Keep free text visually distinct from author and evidence labels.
	quoted := func(text string) string {
		text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
		return "> " + strings.ReplaceAll(text, "\n", "\n> ")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Incident report\nInvestigation %s\nCluster %s\nSnapshot %s, revision %d\nObserved %s\n\nReviewed summary\n%s\n\nEvidence\n",
		t.Share.SourceIDs[0], t.Share.ClusterID, t.Share.ID, t.Share.Revision, t.Share.ObservedAt.UTC().Format(time.RFC3339), quoted(t.Share.Content))
	for _, e := range t.Evidence {
		fmt.Fprintf(&b, "%s %s\n", e.Kind, e.Target)
	}
	b.WriteString("\nTeam comments\n")
	for _, a := range t.Annotations {
		fmt.Fprintf(&b, "%s %s\n%s\n", a.CreatedAt.UTC().Format(time.RFC3339), a.AuthorID, quoted(a.Content))
	}
	return b.String()
}
