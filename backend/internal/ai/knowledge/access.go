package knowledge

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

const (
	retention     = 90 * 24 * time.Hour
	maxSources    = 64
	maxCandidates = 50
)

func canonicalID(id string) bool {
	v, err := uuid.Parse(id)
	return err == nil && v != uuid.Nil && v.String() == id
}

func validNames(names []string) bool {
	for i, name := range names {
		if name == "" || len(name) > 256 || !utf8.ValidString(name) || strings.TrimSpace(name) != name || strings.IndexFunc(name, unicode.IsControl) >= 0 || slices.Contains(names[:i], name) {
			return false
		}
	}
	return true
}

func validScope(kind string, a Audience, ids []string) bool {
	count := len(a.Users) + len(a.Groups)
	if count > 32 || !validNames(a.Users) || !validNames(a.Groups) || len(ids) > 8 {
		return false
	}
	for i, id := range ids {
		if !canonicalID(id) || slices.Contains(ids[:i], id) {
			return false
		}
	}
	switch kind {
	case "preference":
		return count == 0 && len(ids) == 0
	case "runbook":
		return true
	case "fact":
		return len(ids) > 0
	case "share":
		return count > 0 && len(ids) == 1
	}
	return false
}

func (k *Knowledge) principal(ctx context.Context, actor *auth.User) (*auth.User, Registration, error) {
	if k == nil || k.Authority == nil || k.Store == nil || k.Cluster == "" || actor == nil || actor.ID == "" || ctx.Err() != nil {
		return nil, Registration{}, contract.ErrNoJob
	}
	u, reg, err := k.Authority.Principal(ctx, actor, k.Cluster)
	if err != nil || u == nil || u.ID != actor.ID || reg.Generation == "" || reg.BindingID == "" || len(u.KubernetesGroups) > 256 {
		return nil, Registration{}, contract.ErrNoJob
	}
	return u, reg, nil
}

func (m Memory) currentPolicy(rev int64) bool {
	for _, src := range m.Sources {
		if rev < 1 || src.Scope.PolicyRev != rev {
			return false
		}
	}
	return true
}

// MatchesCreate checks a retry against an authorized item. A later correction
// never matches, even when the replacement text is identical.
func (m Memory) MatchesCreate(owner string, in Input) bool {
	expiry := in.ExpiresAt.UTC().Truncate(time.Microsecond)
	if expiry.IsZero() {
		expiry = m.ObservedAt.Add(retention)
	}
	return m.OwnerID == owner && m.Revision == 1 && m.Kind == in.Kind && m.Content == in.Content &&
		slices.Equal(m.SourceIDs, in.SourceIDs) && slices.Equal(m.Audience.Users, in.Audience.Users) &&
		slices.Equal(m.Audience.Groups, in.Audience.Groups) && expiry.Equal(m.ExpiresAt)
}

func (m Memory) includes(u *auth.User) bool {
	if u.ID == m.OwnerID || slices.Contains(m.Audience.Users, u.ID) {
		return true
	}
	for _, group := range m.Audience.Groups {
		if slices.Contains(u.KubernetesGroups, group) {
			return true
		}
	}
	return false
}

// The only lineage edges are to investigations. Capture expands every step at
// save time. Check both directions so a missing or unrelated root fails closed.
func (k *Knowledge) authorize(ctx context.Context, actor *auth.User, m *Memory) error {
	u, reg, err := k.principal(ctx, actor)
	if err != nil || m.OwnerID == "" || m.ClusterID != k.Cluster || m.Generation != reg.Generation || m.BindingID != reg.BindingID ||
		!validScope(m.Kind, m.Audience, m.SourceIDs) || !m.includes(u) || len(m.Sources) > maxSources ||
		m.ObservedAt.IsZero() || !m.ExpiresAt.After(time.Now()) {
		return contract.ErrNoJob
	}
	m.ValidUntil = m.ExpiresAt
	seen := make(map[string]bool)
	for _, src := range m.Sources {
		s := src.Scope
		grant := src.Grant != "" && s.AccessID == "" && s.AccessRev == 0 && s.ReadPrincipal == ""
		selection := src.Grant == "" && s.AssignmentID == "" && canonicalID(s.AccessID) && s.AccessRev > 0 && s.ReadPrincipal != ""
		if !grant && !selection || s.ActorID != m.OwnerID || s.ClusterID != m.ClusterID || s.Generation != reg.Generation || s.BindingID != reg.BindingID ||
			!slices.Contains(m.SourceIDs, s.InvestigationID) {
			return contract.ErrNoJob
		}
		deadline, err := k.Authority.AuthorizeSource(ctx, u, src)
		if err != nil || !deadline.After(time.Now()) {
			return contract.ErrNoJob
		}
		if deadline.Before(m.ValidUntil) {
			m.ValidUntil = deadline
		}
		seen[s.InvestigationID] = true
	}
	if len(m.Sources) > 0 {
		// Source checks can involve remote calls. Discard decisions made using
		// a principal or cluster registration that changed during those calls.
		live, current, err := k.principal(ctx, actor)
		if err != nil || current != reg || !m.currentPolicy(current.PolicyRev) || live.KubernetesUsername != u.KubernetesUsername ||
			!slices.Equal(live.KubernetesGroups, u.KubernetesGroups) || !m.includes(live) {
			return contract.ErrNoJob
		}
	}
	if len(seen) != len(m.SourceIDs) || ctx.Err() != nil || !m.ValidUntil.After(time.Now()) {
		return contract.ErrNoJob
	}
	return nil
}

func (k *Knowledge) metadata(ctx context.Context, actor *auth.User, id string) (Memory, error) {
	if !canonicalID(id) || k == nil || k.Store == nil {
		return Memory{}, contract.ErrNoJob
	}
	m, err := k.Store.KnowledgeMeta(ctx, k.Cluster, id)
	if err != nil {
		return Memory{}, err
	}
	if m.ID != id || m.Revision <= 0 || k.authorize(ctx, actor, &m) != nil {
		return Memory{}, contract.ErrNoJob
	}
	return m, nil
}

func (k *Knowledge) safe(text string) bool {
	return len(text) <= 8192 && utf8.ValidString(text) && strings.TrimSpace(text) != "" && k.Authority.SafeContent(text)
}

func (k *Knowledge) Read(ctx context.Context, actor *auth.User, id string) (Memory, error) {
	m, err := k.readWithAnnotations(ctx, actor, id)
	m.Annotations = nil
	return m, err
}

func (k *Knowledge) readWithAnnotations(ctx context.Context, actor *auth.User, id string) (Memory, error) {
	meta, err := k.metadata(ctx, actor, id)
	if err != nil {
		return Memory{}, err
	}
	loadCtx, cancel := context.WithDeadline(ctx, meta.ValidUntil)
	defer cancel()
	m, err := k.Store.LoadKnowledge(loadCtx, meta)
	if !meta.ValidUntil.After(time.Now()) {
		return Memory{}, contract.ErrNoJob
	}
	if err != nil {
		return Memory{}, err
	}
	if m.ID != id || m.Revision != meta.Revision || !k.safe(m.Content) || ctx.Err() != nil || !meta.ValidUntil.After(time.Now()) {
		return Memory{}, contract.ErrNoJob
	}
	m.ValidUntil = meta.ValidUntil
	return m, nil
}

func (k *Knowledge) Export(ctx context.Context, u *auth.User, id string) (Memory, error) {
	return k.Read(ctx, u, id)
}
func (k *Knowledge) Resume(ctx context.Context, u *auth.User, id string) (Memory, error) {
	return k.Read(ctx, u, id)
}
func (k *Knowledge) ForModel(ctx context.Context, u *auth.User, id string) (Memory, error) {
	return k.Read(ctx, u, id)
}

// StillVisible reauthorizes a prior result after a delay such as an audit write.
func (k *Knowledge) StillVisible(ctx context.Context, u *auth.User, m Memory) bool {
	visible, err := k.Visible(ctx, u, []Memory{m})
	return err == nil && len(visible) == 1
}

// Notification never needs plaintext.
func (k *Knowledge) Notification(ctx context.Context, u *auth.User, id string) (string, error) {
	m, err := k.metadata(ctx, u, id)
	if err != nil {
		return "", err
	}
	current, err := k.Store.CurrentKnowledge(ctx, k.Cluster, []string{id})
	if err != nil {
		return "", err
	}
	if current[id] != m.Revision || !m.ValidUntil.After(time.Now()) || ctx.Err() != nil {
		return "", contract.ErrNoJob
	}
	return m.ID, nil
}

func (k *Knowledge) Search(ctx context.Context, actor *auth.User, query string) ([]Memory, error) {
	return k.SearchPage(ctx, actor, query, 0)
}

// Page the candidates, never exposing the IDs or scores of rejected items.
func (k *Knowledge) SearchPage(ctx context.Context, actor *auth.User, query string, page uint16) ([]Memory, error) {
	u, _, err := k.principal(ctx, actor)
	if err != nil {
		return nil, err
	}
	if len(query) > 256 || query != "" && !k.safe(query) {
		return nil, contract.ErrInvalidJob
	}
	ids, err := k.Store.KnowledgeIDs(ctx, k.Cluster, u.ID, u.KubernetesGroups, page)
	if err != nil {
		return nil, err
	}
	query = strings.ToLower(query)
	hits := []Memory{}
	for _, id := range ids[:min(len(ids), maxCandidates)] {
		m, err := k.Read(ctx, actor, id)
		if errors.Is(err, contract.ErrNoJob) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if strings.Contains(strings.ToLower(m.Content), query) {
			hits = append(hits, m)
		}
	}
	return k.Visible(ctx, actor, hits)
}

// Visible reauthorizes prior results after a delay, then checks all revisions
// together so a later external check cannot leave an earlier tombstone visible.
func (k *Knowledge) Visible(ctx context.Context, actor *auth.User, items []Memory) ([]Memory, error) {
	if len(items) > maxCandidates {
		return nil, contract.ErrInvalidJob
	}
	u, reg, err := k.principal(ctx, actor)
	if err != nil {
		return nil, err
	}
	pending := make([]Memory, 0, len(items))
	ids := make([]string, 0, len(items))
	for _, item := range items {
		meta, err := k.metadata(ctx, actor, item.ID)
		if errors.Is(err, contract.ErrNoJob) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if meta.Revision == item.Revision && meta.Generation == reg.Generation && meta.BindingID == reg.BindingID && meta.includes(u) {
			meta.Content = item.Content
			pending = append(pending, meta)
			ids = append(ids, meta.ID)
		}
	}
	live, final, err := k.principal(ctx, actor)
	if err != nil || reg.Generation != final.Generation || reg.BindingID != final.BindingID || live.KubernetesUsername != u.KubernetesUsername || !slices.Equal(live.KubernetesGroups, u.KubernetesGroups) {
		return nil, contract.ErrNoJob
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if len(ids) == 0 {
		return []Memory{}, nil
	}
	current, err := k.Store.CurrentKnowledge(ctx, k.Cluster, ids)
	if err != nil {
		return nil, err
	}
	visible := make([]Memory, 0, len(pending))
	now := time.Now()
	for _, m := range pending {
		if current[m.ID] == m.Revision && m.currentPolicy(final.PolicyRev) && m.ValidUntil.After(now) && m.ExpiresAt.After(now) && m.includes(live) {
			visible = append(visible, m)
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return visible, nil
}

func (k *Knowledge) captureSources(ctx context.Context, u *auth.User, roots []string) ([]Source, error) {
	var all []Source
	for _, root := range roots {
		sources, err := k.Authority.Capture(ctx, u, k.Cluster, root)
		if err != nil || len(sources) == 0 || len(sources) > maxSources-len(all) {
			return nil, contract.ErrNoJob
		}
		for _, src := range sources {
			if src.Scope.InvestigationID != root {
				return nil, contract.ErrNoJob
			}
		}
		all = append(all, sources...)
	}
	return all, nil
}

// A follow-up can add evidence (e.g. logs) under the same grant. The original
// snapshot can outlive its thread, but new text needs the same live sources.
func (k *Knowledge) checkCorrection(ctx context.Context, u *auth.User, m Memory, text string) error {
	if len(m.SourceIDs) == 0 {
		return nil
	}
	ctx, cancel := context.WithDeadline(ctx, m.ValidUntil)
	defer cancel()
	old, err := k.Store.LoadKnowledge(ctx, m)
	if err != nil {
		return err
	}
	if old.ID != m.ID || old.Revision != m.Revision || !m.ValidUntil.After(time.Now()) {
		return contract.ErrNoJob
	}
	if old.Content == text {
		return nil
	}
	current, err := k.captureSources(ctx, u, m.SourceIDs)
	if err != nil {
		return err
	}
	if !slices.EqualFunc(m.Sources, current, func(a, b Source) bool {
		return a.Grant == b.Grant && contract.SameScope(a.Scope, b.Scope) && slices.EqualFunc(a.Checks, b.Checks, Check.Equal)
	}) {
		return contract.ErrConflict
	}
	return nil
}

func (k *Knowledge) Save(ctx context.Context, actor *auth.User, id string, in Input) (Memory, error) {
	u, reg, err := k.principal(ctx, actor)
	if err != nil {
		return Memory{}, err
	}
	if !validScope(in.Kind, in.Audience, in.SourceIDs) || !k.safe(in.Content) ||
		(id == "" && in.Revision != 0) || (id != "" && (!canonicalID(id) || in.Revision <= 0)) {
		return Memory{}, contract.ErrInvalidJob
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	var m Memory
	if id == "" {
		m = Memory{ID: uuid.NewString(), Kind: in.Kind, OwnerID: u.ID, ClusterID: k.Cluster, Generation: reg.Generation, BindingID: reg.BindingID, ObservedAt: now, ExpiresAt: now.Add(retention), SourceIDs: in.SourceIDs}
		m.Sources, err = k.captureSources(ctx, u, in.SourceIDs)
		if err != nil {
			return Memory{}, err
		}
	} else {
		m, err = k.metadata(ctx, actor, id)
		if err != nil || m.OwnerID != u.ID {
			return Memory{}, contract.ErrNoJob
		}
		if m.Revision != in.Revision {
			return Memory{}, contract.ErrConflict
		}
		if m.Kind != in.Kind || !slices.Equal(m.SourceIDs, in.SourceIDs) {
			return Memory{}, contract.ErrInvalidJob
		}
		if err := k.checkCorrection(ctx, u, m, in.Content); err != nil {
			return Memory{}, err
		}
	}
	if !in.ExpiresAt.IsZero() {
		expiry := in.ExpiresAt.UTC().Truncate(time.Microsecond)
		if !expiry.After(now) || expiry.After(m.ExpiresAt) {
			return Memory{}, contract.ErrInvalidJob
		}
		m.ExpiresAt = expiry
	}
	m.Audience, m.Content = in.Audience, in.Content
	// Corrections establish a new snapshot, possibly with new readers.
	m.Annotations = nil
	if err := k.authorize(ctx, actor, &m); err != nil {
		return Memory{}, err
	}
	deadline := m.ValidUntil
	m.ValidUntil = time.Time{}
	saveCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	saved, err := k.Store.PutKnowledge(saveCtx, m)
	if err != nil {
		return Memory{}, err
	}
	if id != "" && k.Invalidate != nil {
		k.Invalidate(ctx, id)
	}
	if !deadline.After(time.Now()) || ctx.Err() != nil {
		return Memory{}, contract.ErrNoJob
	}
	saved.ValidUntil = deadline
	return saved, nil
}
