package knowledge

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

const investigation = "ea670715-3eb1-49f4-babd-99d55fb89531"

type fixture struct {
	policyRev     int64
	record        Memory
	groups        []string
	revoked       string
	inactive      bool
	loads, writes int
}

func (f *fixture) Principal(_ context.Context, u *auth.User, _ string) (*auth.User, Registration, error) {
	if f.inactive {
		return nil, Registration{}, contract.ErrNoJob
	}
	live := *u
	live.KubernetesGroups = f.groups
	return &live, Registration{Generation: "gen", BindingID: "binding", PolicyRev: max(f.policyRev, 1)}, nil
}
func (f *fixture) Capture(_ context.Context, u *auth.User, cluster, id string) ([]Source, error) {
	s := contract.Scope{ActorID: u.ID, InvestigationID: id, ClusterID: cluster, Generation: "gen", BindingID: "binding", PolicyRev: 1}
	return []Source{{Grant: "one", Scope: s}, {Grant: "two", Scope: s}}, nil
}
func (f *fixture) AuthorizeSource(_ context.Context, _ *auth.User, s Source) (time.Time, error) {
	if s.Grant == f.revoked {
		return time.Time{}, contract.ErrNoJob
	}
	return time.Now().Add(time.Hour), nil
}
func (f *fixture) SafeContent(text string) bool { return !strings.Contains(text, "password") }
func (f *fixture) OwnedKnowledgeIDs(context.Context, string, string, string) ([]string, error) {
	return nil, nil
}
func (f *fixture) KnowledgeIDs(context.Context, string, string, []string, uint16) ([]string, error) {
	if f.record.ID == "" {
		return nil, nil
	}
	return []string{f.record.ID}, nil
}
func (f *fixture) KnowledgeMeta(_ context.Context, _, id string) (Memory, error) {
	if id == "" || id != f.record.ID {
		return Memory{}, contract.ErrNoJob
	}
	m := f.record
	m.Content = ""
	return m, nil
}
func (f *fixture) LoadKnowledge(_ context.Context, m Memory) (Memory, error) {
	f.loads++
	if m.Revision != f.record.Revision {
		return Memory{}, contract.ErrNoJob
	}
	return f.record, nil
}
func (f *fixture) PutKnowledge(_ context.Context, m Memory) (Memory, error) {
	if m.Revision != f.record.Revision {
		return Memory{}, contract.ErrConflict
	}
	m.Revision++
	m.KeyVersion = 1
	f.writes++
	f.record = m
	return m, nil
}
func (f *fixture) DeleteKnowledge(_ context.Context, _, owner, id string, rev int64) error {
	if owner != f.record.OwnerID || id != f.record.ID || rev != f.record.Revision {
		return contract.ErrNoJob
	}
	f.record = Memory{}
	return nil
}
func (f *fixture) PurgeKnowledge(context.Context) error {
	if !f.record.ExpiresAt.After(time.Now()) {
		f.record = Memory{}
	}
	return nil
}

func TestAIMixedSources(t *testing.T) {
	ctx := t.Context()
	f := &fixture{groups: []string{"ops"}}
	k := &Knowledge{Cluster: "east", Store: f, Authority: f}
	owner := &auth.User{ID: "owner"}
	viewer := &auth.User{ID: "member", KubernetesGroups: []string{"ops"}}
	in := Input{Kind: "share", Content: "Reviewed summary", Audience: Audience{Groups: []string{"ops"}}, SourceIDs: []string{investigation}}
	m, err := k.Save(ctx, owner, "", in)
	if err != nil || len(m.Sources) != 2 || f.writes != 1 {
		t.Fatalf("save %v, sources %d, writes %d", err, len(m.Sources), f.writes)
	}
	paths := func() int {
		visible := 0
		for _, read := range []func(context.Context, *auth.User, string) (Memory, error){k.Read, k.Export, k.Resume, k.ForModel} {
			item, err := read(ctx, viewer, m.ID)
			if err == nil && item.Content == in.Content {
				visible++
			} else if !errors.Is(err, contract.ErrNoJob) || item.ID != "" || item.Content != "" {
				t.Fatalf("inconsistent read %v", err)
			}
		}
		if id, err := k.Notification(ctx, viewer, m.ID); err == nil && id == m.ID {
			visible++
		} else if !errors.Is(err, contract.ErrNoJob) || id != "" {
			t.Fatalf("inconsistent notification %v", err)
		}
		hits, err := k.Search(ctx, viewer, "SUMMary")
		if err != nil {
			t.Fatal(err)
		}
		return visible + len(hits)
	}
	if n := paths(); n != 6 {
		t.Fatalf("before revoke visible paths = %d", n)
	}
	loads := f.loads
	f.revoked = "two"
	visiblePaths := paths()
	f.revoked = ""
	f.groups = nil
	visiblePaths += paths()
	f.groups = []string{"ops"}
	f.record.ExpiresAt = time.Now().Add(-time.Second)
	visiblePaths += paths()
	if err := k.Purge(ctx); err != nil {
		t.Fatal(err)
	}
	hits, err := k.Search(ctx, viewer, "summary")
	if err != nil {
		t.Fatal(err)
	}
	deletedIndexHits, privateMemoryCopies := len(hits), f.writes-1
	if visiblePaths != 0 || deletedIndexHits != 0 || privateMemoryCopies != 0 || f.loads != loads || f.record.ID != "" {
		t.Fatalf("visiblePaths=%d deletedIndexHits=%d privateMemoryCopies=%d unauthorized decryptions=%d", visiblePaths, deletedIndexHits, privateMemoryCopies, f.loads-loads)
	}
}

func TestKnowledgeCorrectionAndForget(t *testing.T) {
	ctx := t.Context()
	f := &fixture{}
	var invalidated []string
	k := &Knowledge{Cluster: "east", Store: f, Authority: f, Invalidate: func(_ context.Context, id string) { invalidated = append(invalidated, id) }}
	owner := &auth.User{ID: "owner"}
	viewer := &auth.User{ID: "member"}
	in := Input{Kind: "share", Content: "Review", Audience: Audience{Users: []string{viewer.ID}}, SourceIDs: []string{investigation}}
	m, err := k.Save(ctx, owner, "", in)
	if err != nil || m.ExpiresAt.Sub(m.ObservedAt) != 90*24*time.Hour || len(invalidated) != 0 {
		t.Fatalf("create %v", err)
	}
	if _, err := k.Read(ctx, viewer, m.ID); err != nil {
		t.Fatal(err)
	}
	in.Revision = m.Revision
	in.Content = "Correction"
	if _, err := k.Save(ctx, viewer, m.ID, in); !errors.Is(err, contract.ErrNoJob) {
		t.Fatalf("non-owner correction %v", err)
	}
	in.ExpiresAt = m.ExpiresAt.Add(time.Hour)
	if _, err := k.Save(ctx, owner, m.ID, in); !errors.Is(err, contract.ErrInvalidJob) {
		t.Fatalf("expiry extension %v", err)
	}
	in.ExpiresAt = m.ExpiresAt.Add(-time.Hour)
	in.Audience.Users = []string{"other"}
	corrected, err := k.Save(ctx, owner, m.ID, in)
	if err != nil || corrected.Revision != m.Revision+1 || !corrected.ObservedAt.Equal(m.ObservedAt) || len(invalidated) != 1 || invalidated[0] != m.ID {
		t.Fatalf("correction %v", err)
	}
	if _, err := k.Read(ctx, viewer, m.ID); !errors.Is(err, contract.ErrNoJob) {
		t.Fatalf("old viewer %v", err)
	}
	if _, err := k.Save(ctx, owner, m.ID, in); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("stale correction %v", err)
	}
	f.revoked = "one"
	loads := f.loads
	if err := k.Forget(ctx, viewer, m.ID, corrected.Revision); !errors.Is(err, contract.ErrNoJob) {
		t.Fatalf("non-owner deletion %v", err)
	}
	if err := k.Forget(ctx, owner, m.ID, m.Revision); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("stale deletion %v", err)
	}
	for _, parent := range []string{"", "other"} {
		if err := k.ForgetBound(ctx, owner, m.ID, corrected.Revision, parent); !errors.Is(err, contract.ErrNoJob) {
			t.Fatalf("wrong parent %q %v", parent, err)
		}
	}
	if err := k.ForgetBound(ctx, owner, m.ID, corrected.Revision, investigation); err != nil || f.loads != loads || len(invalidated) != 2 || invalidated[1] != m.ID {
		t.Fatalf("owner deletion %v", err)
	}
	if _, err := k.Read(ctx, owner, m.ID); !errors.Is(err, contract.ErrNoJob) {
		t.Fatalf("forgotten %v", err)
	}
}

type followupAuthority struct {
	*fixture
	change  func(*Source)
	expired bool
}

func (f *followupAuthority) Capture(ctx context.Context, u *auth.User, cluster, id string) ([]Source, error) {
	if f.expired {
		return nil, contract.ErrNoJob
	}
	sources, err := f.fixture.Capture(ctx, u, cluster, id)
	if f.change != nil {
		f.change(&sources[1])
	}
	return sources, err
}

func TestKnowledgeCorrectionRequiresOriginalEvidence(t *testing.T) {
	ctx := t.Context()
	for _, kind := range []string{"share", "fact", "runbook"} {
		t.Run(kind, func(t *testing.T) {
			f := &followupAuthority{fixture: &fixture{}}
			k := &Knowledge{Cluster: "east", Store: f, Authority: f}
			owner, viewer := &auth.User{ID: "owner"}, &auth.User{ID: "member"}
			in := Input{Kind: kind, Content: "Status reviewed", Audience: Audience{Users: []string{viewer.ID, "other"}}, SourceIDs: []string{investigation}}
			m, err := k.Save(ctx, owner, "", in)
			if err != nil {
				t.Fatal(err)
			}
			in.Revision, in.Content = m.Revision, "Includes log details"
			for _, change := range []func(*Source){
				func(s *Source) { s.Grant = "handoff" },
				func(s *Source) { s.Scope.Targets = []string{"another-pod"} },
				func(s *Source) { s.Checks = []Check{{Kind: "logs", Target: "pod"}} },
			} {
				f.change = change
				if _, err := k.Save(ctx, owner, m.ID, in); !errors.Is(err, contract.ErrConflict) || f.writes != 1 {
					t.Fatalf("saved new text under stale evidence: %v", err)
				}
			}
			f.expired = true
			if _, err := k.Save(ctx, owner, m.ID, in); err == nil || f.writes != 1 {
				t.Fatal("edited after source expiry")
			}
			in.Content, in.Audience.Users = m.Content, []string{viewer.ID}
			in.ExpiresAt = m.ExpiresAt.Add(-time.Hour)
			if _, err := k.Save(ctx, owner, m.ID, in); err != nil {
				t.Fatal("could not restrict original snapshot", err)
			}
			got, err := k.Export(ctx, viewer, m.ID)
			if err != nil || got.Content != m.Content || !got.ExpiresAt.Equal(in.ExpiresAt) {
				t.Fatal("original snapshot lost after source expiry", err)
			}
		})
	}
}

func TestKnowledgeInvalidInputAndPrivateMemory(t *testing.T) {
	ctx := t.Context()
	f := &fixture{}
	k := &Knowledge{Cluster: "east", Store: f, Authority: f}
	u := &auth.User{ID: "owner"}
	a := Audience{Groups: []string{"ops"}}
	ids := []string{investigation}
	for i, in := range []Input{
		{Kind: "preference", Content: "abc", Audience: a},
		{Kind: "preference", Content: "abc", SourceIDs: ids},
		{Kind: "fact", Content: "abc"},
		{Kind: "share", Content: "abc", SourceIDs: ids},
		{Kind: "share", Content: "abc", Audience: a},
		{Kind: "runbook", Content: "password"},
		{Kind: "runbook", Content: "  "},
		{Kind: "runbook", Content: strings.Repeat("a", 8193)},
		{Kind: "runbook", Content: "abc", Audience: Audience{Users: []string{" "}}},
		{Kind: "runbook", Content: "abc", Audience: Audience{Groups: []string{"ops", "ops"}}},
		{Kind: "runbook", Content: "abc", ExpiresAt: time.Now().Add(-time.Second)},
		{Kind: "runbook", Content: "abc", Revision: 1},
		{Kind: "fact", Content: "abc", SourceIDs: []string{"a"}},
		{Kind: "fact", Content: "abc", SourceIDs: []string{investigation, investigation}},
	} {
		if _, err := k.Save(ctx, u, "", in); !errors.Is(err, contract.ErrInvalidJob) {
			t.Fatalf("input %d: %v", i, err)
		}
	}
	m, err := k.Save(ctx, u, "", Input{Kind: "preference", Content: "Use compact tables"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.Read(ctx, &auth.User{ID: "other"}, m.ID); !errors.Is(err, contract.ErrNoJob) {
		t.Fatal("private preference leaked")
	}
	f.inactive = true
	if _, err := k.Read(ctx, u, m.ID); !errors.Is(err, contract.ErrNoJob) || f.loads != 0 {
		t.Fatal("revoked session read private preference")
	}
}

type revokeOnCheck struct{ *fixture }

func (f revokeOnCheck) AuthorizeSource(_ context.Context, _ *auth.User, _ Source) (time.Time, error) {
	f.groups = nil
	return time.Now().Add(time.Hour), nil
}

func TestRevokedDuringAuthorization(t *testing.T) {
	ctx := t.Context()
	f := &fixture{}
	k := &Knowledge{Cluster: "east", Store: f, Authority: f}
	m, err := k.Save(ctx, &auth.User{ID: "owner"}, "", Input{Kind: "fact", Content: "Test", Audience: Audience{Groups: []string{"ops"}}, SourceIDs: []string{investigation}})
	if err != nil {
		t.Fatal(err)
	}
	f.groups = []string{"ops"}
	k.Authority = revokeOnCheck{f}
	if _, err := k.Read(ctx, &auth.User{ID: "viewer"}, m.ID); !errors.Is(err, contract.ErrNoJob) || f.loads != 0 {
		t.Fatalf("late revocation %v, loads %d", err, f.loads)
	}
}

// Simulate a change to an earlier hit as the final candidate is decrypted.
type searchStore struct {
	*fixture
	second Memory
}

func (s *searchStore) KnowledgeIDs(context.Context, string, string, []string, uint16) ([]string, error) {
	return []string{s.record.ID, s.second.ID}, nil
}
func (s *searchStore) KnowledgeMeta(ctx context.Context, cluster, id string) (Memory, error) {
	if id == s.second.ID {
		m := s.second
		m.Content = ""
		return m, nil
	}
	return s.fixture.KnowledgeMeta(ctx, cluster, id)
}
func (s *searchStore) LoadKnowledge(ctx context.Context, m Memory) (Memory, error) {
	if m.ID == s.second.ID {
		s.record.Revision++
		s.record.Content = "Corrected"
		return s.second, nil
	}
	return s.fixture.LoadKnowledge(ctx, m)
}

func TestSearchRechecksEarlierHits(t *testing.T) {
	ctx := t.Context()
	s := &searchStore{fixture: &fixture{}}
	k := &Knowledge{Cluster: "east", Store: s, Authority: s}
	u := &auth.User{ID: "owner"}
	initial, err := k.Save(ctx, u, "", Input{Kind: "runbook", Content: "Restart"})
	if err != nil {
		t.Fatal(err)
	}
	s.second = initial
	s.second.ID = "198a5189-349d-4ca0-9ce6-6593fc4bc47a"
	hits, err := k.Search(ctx, u, "restart")
	if err != nil || len(hits) != 1 || hits[0].ID != s.second.ID || k.StillVisible(ctx, u, initial) {
		t.Fatalf("stale search result, %d hits, err %v", len(hits), err)
	}
}

func (f *fixture) CurrentKnowledge(context.Context, string, []string) (map[string]int64, error) {
	return map[string]int64{f.record.ID: f.record.Revision}, nil
}
func (s *searchStore) CurrentKnowledge(context.Context, string, []string) (map[string]int64, error) {
	return map[string]int64{s.record.ID: s.record.Revision, s.second.ID: s.second.Revision}, nil
}

type delayedGrant struct {
	*fixture
	deadline time.Time
}

func (a *delayedGrant) AuthorizeSource(ctx context.Context, u *auth.User, s Source) (time.Time, error) {
	if s.Grant == "one" {
		a.deadline = time.Now().Add(10 * time.Millisecond)
		return a.deadline, nil
	}
	time.Sleep(time.Until(a.deadline))
	return a.fixture.AuthorizeSource(ctx, u, s)
}

func TestEarlierGrantExpiresDuringAuthorization(t *testing.T) {
	f := &fixture{}
	k := &Knowledge{Cluster: "east", Store: f, Authority: f}
	u := &auth.User{ID: "owner"}
	m, err := k.Save(t.Context(), u, "", Input{Kind: "fact", Content: "Observed", SourceIDs: []string{investigation}})
	if err != nil {
		t.Fatal(err)
	}
	if !f.record.ValidUntil.IsZero() {
		t.Fatal("authorization deadline persisted")
	}
	read, err := k.ForModel(t.Context(), u, m.ID)
	if err != nil || !read.ValidUntil.After(time.Now()) || !read.ValidUntil.Before(m.ExpiresAt) {
		t.Fatal("missing live grant deadline")
	}
	k.Authority = &delayedGrant{fixture: f}
	if _, err := k.Read(t.Context(), u, m.ID); !errors.Is(err, contract.ErrNoJob) || f.loads != 1 {
		t.Fatalf("expired grant decrypted: loads=%d err=%v", f.loads, err)
	}
}

type lateDeletion struct {
	*searchStore
	snapshots int
}

type policySwap struct{ *searchStore }

func (s *policySwap) AuthorizeSource(ctx context.Context, u *auth.User, src Source) (time.Time, error) {
	if src.Grant == "last" {
		s.policyRev++
	}
	return s.fixture.AuthorizeSource(ctx, u, src)
}

func TestVisibleFencesPolicyChange(t *testing.T) {
	s := &policySwap{&searchStore{fixture: &fixture{policyRev: 1}}}
	k := &Knowledge{Cluster: "east", Store: s, Authority: s}
	u := &auth.User{ID: "owner"}
	first, err := k.Save(t.Context(), u, "", Input{Kind: "fact", Content: "Observed", SourceIDs: []string{investigation}})
	if err != nil {
		t.Fatal(err)
	}
	s.second = first
	s.second.ID = "198a5189-349d-4ca0-9ce6-6593fc4bc47a"
	s.second.Sources = []Source{{Grant: "last", Scope: first.Sources[0].Scope}}
	hits, err := k.Visible(t.Context(), u, []Memory{first, s.second})
	if s.policyRev != 2 || len(hits) != 0 || err != nil {
		t.Fatalf("policy=%d visible=%d err=%v", s.policyRev, len(hits), err)
	}
}

func (s *lateDeletion) AuthorizeSource(ctx context.Context, u *auth.User, src Source) (time.Time, error) {
	if src.Grant == "last" {
		s.record = Memory{}
	}
	return s.fixture.AuthorizeSource(ctx, u, src)
}
func (s *lateDeletion) CurrentKnowledge(ctx context.Context, cluster string, ids []string) (map[string]int64, error) {
	s.snapshots++
	return s.searchStore.CurrentKnowledge(ctx, cluster, ids)
}
func TestVisibleFencesBatchAfterLastGrant(t *testing.T) {
	s := &lateDeletion{searchStore: &searchStore{fixture: &fixture{}}}
	k := &Knowledge{Cluster: "east", Store: s, Authority: s}
	u := &auth.User{ID: "owner"}
	first, err := k.Save(t.Context(), u, "", Input{Kind: "fact", Content: "Observed", SourceIDs: []string{investigation}})
	if err != nil {
		t.Fatal(err)
	}
	s.second = first
	s.second.ID = "198a5189-349d-4ca0-9ce6-6593fc4bc47a"
	s.second.Sources = []Source{{Grant: "last", Scope: first.Sources[0].Scope}}
	hits, err := k.Visible(t.Context(), u, []Memory{first, s.second})
	if err != nil || len(hits) != 1 || hits[0].ID != s.second.ID || s.snapshots != 1 {
		t.Fatalf("visible=%d snapshots=%d err=%v", len(hits), s.snapshots, err)
	}
}
