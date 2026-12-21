package helm

import (
	"context"
	"errors"
	"testing"
)

func certManagerSnap() Snapshot {
	return Snapshot{
		Release: "cert-manager", Chart: "cert-manager", ChartVersion: "v1.14.0",
		Match: MatchMeta{
			Home:        "http://www.cert-manager.io/",
			Sources:     []string{"https://github.com/cert-manager/cert-manager/"},
			Maintainers: []string{"cert-manager-maintainers"},
		},
	}
}

func TestMatch_ClearWinnerAutoLinks(t *testing.T) {
	_, ah := newFakeAH(t, "cert-manager", 0,
		fxPkg{repo: "mirror", name: "cert-manager", home: "https://example.com", versions: []string{"1.14.0"}},
		fxPkg{repo: "cert-manager", name: "cert-manager", home: "https://cert-manager.io",
			source: "https://github.com/cert-manager/cert-manager", maintainer: "cert-manager-maintainers",
			verified: true, versions: []string{"1.22.0", "1.14.0"}},
	)
	link, cands, err := Match(context.Background(), ah, certManagerSnap())
	if err != nil {
		t.Fatal(err)
	}
	if link == nil {
		t.Fatalf("no link; candidates %+v", cands)
	}
	if link.Kind != SourceArtifactHub || link.Ref != "cert-manager/cert-manager" || link.Chart != "cert-manager" || link.Method != LinkMatched {
		t.Fatalf("link = %+v", link)
	}
}

// Review Focus 1: two postgresql packages publish 15.2.0 and nothing in the
// chart metadata separates them, so nothing is linked.
func TestMatch_TwoEqualCandidatesAmbiguous(t *testing.T) {
	_, ah := newFakeAH(t, "postgresql", 0,
		fxPkg{repo: "bitnami", name: "postgresql", home: "https://bitnami.com", verified: true, versions: []string{"15.2.0"}},
		fxPkg{repo: "cetic", name: "postgresql", home: "https://cetic.be", versions: []string{"15.2.0"}},
	)
	snap := Snapshot{Chart: "postgresql", ChartVersion: "15.2.0", Match: MatchMeta{Home: "https://postgresql.org"}}
	link, cands, err := Match(context.Background(), ah, snap)
	if err != nil {
		t.Fatal(err)
	}
	if link != nil || len(cands) != 2 {
		t.Fatalf("link = %+v, candidates = %+v; want no link and 2 candidates", link, cands)
	}
	if cands[0].Ref != "bitnami/postgresql" || !cands[0].Verified || cands[0].DisplayName != "bitnami charts" || cands[0].Publisher != "bitnami-org" {
		t.Fatalf("candidate 0 = %+v", cands[0])
	}
}

// A near-equal score is not a clear winner either.
func TestMatch_CloseScoresAmbiguous(t *testing.T) {
	_, ah := newFakeAH(t, "cert-manager", 0,
		fxPkg{repo: "cert-manager", name: "cert-manager", home: "https://cert-manager.io", maintainer: "cert-manager-maintainers", versions: []string{"1.14.0"}},
		fxPkg{repo: "fork", name: "cert-manager", home: "https://cert-manager.io", versions: []string{"1.14.0"}},
	)
	snap := certManagerSnap()
	snap.Match.Sources = nil
	link, cands, err := Match(context.Background(), ah, snap)
	if err != nil || link != nil || len(cands) != 2 {
		t.Fatalf("link = %+v, cands = %+v, err = %v; want ambiguous", link, cands, err)
	}
}

func TestMatch_ExactVersionRequired(t *testing.T) {
	_, ah := newFakeAH(t, "cert-manager", 0,
		// Matches every piece of metadata but never published the deployed version.
		fxPkg{repo: "cert-manager", name: "cert-manager", home: "https://cert-manager.io",
			source: "https://github.com/cert-manager/cert-manager", maintainer: "cert-manager-maintainers",
			verified: true, versions: []string{"1.14.1"}},
		fxPkg{repo: "mirror", name: "cert-manager", home: "https://cert-manager.io", versions: []string{"1.14.0"}},
	)
	link, _, err := Match(context.Background(), ah, certManagerSnap())
	if err != nil {
		t.Fatal(err)
	}
	if link == nil || link.Ref != "mirror/cert-manager" {
		t.Fatalf("link = %+v; want mirror/cert-manager, the only one with 1.14.0", link)
	}
}

func TestMatch_NoCandidates(t *testing.T) {
	_, ah := newFakeAH(t, "cert-manager", 0,
		fxPkg{repo: "other", name: "cert-manager-csi", versions: []string{"1.14.0"}},
		fxPkg{repo: "cert-manager", name: "cert-manager", versions: []string{"1.13.0"}},
	)
	link, cands, err := Match(context.Background(), ah, certManagerSnap())
	if err != nil || link != nil || len(cands) != 0 {
		t.Fatalf("link = %+v, cands = %+v, err = %v; want none", link, cands, err)
	}
}

// A lone candidate with no metadata match links only when Artifact Hub has
// no other package of that name, which needs the whole search result.
func TestMatch_LoneUnmatchedCandidate(t *testing.T) {
	pkg := fxPkg{repo: "solo", name: "widget", versions: []string{"1.0.0"}}
	snap := Snapshot{Chart: "widget", ChartVersion: "1.0.0"}

	_, ah := newFakeAH(t, "widget", 0, pkg)
	link, _, err := Match(context.Background(), ah, snap)
	if err != nil || link == nil || link.Ref != "solo/widget" {
		t.Fatalf("complete search: link = %+v, err = %v; want solo/widget", link, err)
	}

	// More results exist than were returned, so another "widget" may exist.
	_, ah = newFakeAH(t, "widget", 200, pkg)
	link, cands, err := Match(context.Background(), ah, snap)
	if err != nil || link != nil || len(cands) != 1 {
		t.Fatalf("partial search: link = %+v, cands = %+v, err = %v; want ambiguous", link, cands, err)
	}

	// Another "widget" exists without the deployed version.
	_, ah = newFakeAH(t, "widget", 0, pkg, fxPkg{repo: "other", name: "widget", versions: []string{"2.0.0"}})
	link, cands, err = Match(context.Background(), ah, snap)
	if err != nil || link != nil || len(cands) != 1 {
		t.Fatalf("two same-name packages: link = %+v, cands = %+v, err = %v; want ambiguous", link, cands, err)
	}
}

func TestMatch_ChecksAtMostTenPreferringVerified(t *testing.T) {
	var pkgs []fxPkg
	for i := 0; i < 11; i++ {
		pkgs = append(pkgs, fxPkg{repo: "r" + string(rune('a'+i)), name: "app", versions: []string{"1.0.0"}})
	}
	pkgs = append(pkgs, fxPkg{repo: "zverified", name: "app", home: "https://app.io", verified: true, versions: []string{"1.0.0"}})
	f, ah := newFakeAH(t, "app", 0, pkgs...)
	link, _, err := Match(context.Background(), ah, Snapshot{Chart: "app", ChartVersion: "1.0.0", Match: MatchMeta{Home: "https://app.io"}})
	if err != nil {
		t.Fatal(err)
	}
	if link == nil || link.Ref != "zverified/app" {
		t.Fatalf("link = %+v; want the verified package checked first", link)
	}
	if n := f.requests.Load(); n != 11 {
		t.Fatalf("requests = %d, want 1 search + 10 version checks", n)
	}
}

func TestMatch_UnreachablePropagates(t *testing.T) {
	ah := statusServer(t, 503)
	if _, _, err := Match(context.Background(), ah, certManagerSnap()); !errors.Is(err, ErrUnreachable) {
		t.Fatalf("err = %v, want ErrUnreachable", err)
	}
}

func TestNormURL(t *testing.T) {
	for _, tc := range [][2]string{
		{"https://www.Cert-Manager.io/", "cert-manager.io"},
		{"http://cert-manager.io", "cert-manager.io"},
		{" https://github.com/a/b// ", "github.com/a/b"},
		{"", ""},
	} {
		if got := normURL(tc[0]); got != tc[1] {
			t.Errorf("normURL(%q) = %q, want %q", tc[0], got, tc[1])
		}
	}
}

// fakeVersions answers versions per repository id; an error string fails it.
func fakeVersions(byRef map[string]any) sourceVersions {
	return func(_ context.Context, l *Link) ([]string, error) {
		switch v := byRef[l.Ref].(type) {
		case []string:
			return v, nil
		case error:
			return nil, v
		}
		return nil, nil
	}
}

var twoRepos = []Repository{{ID: 1, Name: "internal"}, {ID: 2, Name: "mirror"}}

func TestMatchRepositories_OneCarrierWins(t *testing.T) {
	snap := Snapshot{Chart: "nginx", ChartVersion: "1.2.3"}
	link, cands, err := matchRepositories(t.Context(), fakeVersions(map[string]any{
		"1": []string{"1.3.0", "1.2.3"},
		"2": []string{"1.2.3-rc1"}, // exact only
	}), twoRepos, snap)
	if err != nil || cands != nil {
		t.Fatalf("err %v cands %+v", err, cands)
	}
	if link == nil || link.Kind != SourceRepository || link.Ref != "1" || link.Chart != "nginx" || link.Method != LinkMatched {
		t.Fatalf("link = %+v", link)
	}
}

func TestMatchRepositories_TwoCarriersAmbiguous(t *testing.T) {
	snap := Snapshot{Chart: "nginx", ChartVersion: "1.2.3"}
	link, cands, err := matchRepositories(t.Context(), fakeVersions(map[string]any{
		"1": []string{"1.2.3"}, "2": []string{"1.2.3"},
	}), twoRepos, snap)
	if err != nil || link != nil || len(cands) != 2 {
		t.Fatalf("link %+v cands %+v err %v", link, cands, err)
	}
	if cands[0] != (Candidate{Kind: SourceRepository, Ref: "1", DisplayName: "internal"}) || cands[1].DisplayName != "mirror" {
		t.Fatalf("cands = %+v", cands)
	}
}

func TestMatchRepositories_NoneFallsToArtifactHub(t *testing.T) {
	snap := Snapshot{Chart: "nginx", ChartVersion: "1.2.3"}
	// No carrier; a failing repository and one without the chart are skipped.
	link, cands, err := matchRepositories(t.Context(), fakeVersions(map[string]any{
		"1": ErrUnreachable, "2": errChartNotInSource,
	}), twoRepos, snap)
	if link != nil || cands != nil || err != nil {
		t.Fatalf("link %+v cands %+v err %v, want nothing", link, cands, err)
	}
	if link, cands, err = matchRepositories(t.Context(), nil, nil, snap); link != nil || cands != nil || err != nil {
		t.Fatalf("no repositories: %+v %+v %v", link, cands, err)
	}
	// Every repository failing is reported, for "unreachable" when Artifact Hub has nothing either.
	_, _, err = matchRepositories(t.Context(), fakeVersions(map[string]any{"1": ErrUnreachable, "2": ErrUnreachable}), twoRepos, snap)
	if !errors.Is(err, ErrUnreachable) {
		t.Fatalf("all failing: err %v", err)
	}
}
