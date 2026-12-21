package helm

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
)

const maxMatchChecks = 10

// sourceVersions lists the versions link's source publishes. The checker
// passes its per-pass cached lookup, so a pass reads each repository's
// index once per chart.
type sourceVersions func(ctx context.Context, link *Link) ([]string, error)

// matchRepositories finds the admin repositories publishing snap's chart at
// exactly snap.ChartVersion: one is a link, several are candidates
// (ambiguous), none falls through to Artifact Hub. A repository that fails
// to answer is skipped; the error is returned only when every one failed.
func matchRepositories(ctx context.Context, versions sourceVersions, repos []Repository, snap Snapshot) (*Link, []Candidate, error) {
	var carriers []Repository
	failed := 0
	var lastErr error
	for _, r := range repos {
		ref := strconv.FormatInt(r.ID, 10)
		vs, err := versions(ctx, &Link{Kind: SourceRepository, Ref: ref, Chart: snap.Chart})
		switch {
		case errors.Is(err, errChartNotInSource): // answered: not here
		case err != nil:
			failed, lastErr = failed+1, err
		case slices.Contains(vs, snap.ChartVersion):
			carriers = append(carriers, r)
		}
	}
	switch len(carriers) {
	case 0:
		if failed > 0 && failed == len(repos) {
			return nil, nil, lastErr
		}
		return nil, nil, nil
	case 1:
		return &Link{Kind: SourceRepository, Ref: strconv.FormatInt(carriers[0].ID, 10), Chart: snap.Chart, Method: LinkMatched}, nil, nil
	}
	out := make([]Candidate, len(carriers))
	for i, r := range carriers {
		out[i] = Candidate{Kind: SourceRepository, Ref: strconv.FormatInt(r.ID, 10), DisplayName: r.Name}
	}
	return nil, out, nil
}

// Match finds the Artifact Hub package a release was installed from. It
// links only on a clear winner among packages that published the deployed
// version; otherwise it returns the candidates (ambiguous) or nothing (none).
// A wrong link means false update alerts, so ties never guess.
func Match(ctx context.Context, ah *ArtifactHub, snap Snapshot) (*Link, []Candidate, error) {
	found, complete, err := ah.search(ctx, snap.Chart)
	if err != nil {
		return nil, nil, err
	}
	sameName := len(found)
	slices.SortStableFunc(found, func(a, b AHPackage) int {
		return boolRank(b.Repo.Verified || b.Repo.Official) - boolRank(a.Repo.Verified || a.Repo.Official)
	})
	if len(found) > maxMatchChecks {
		found = found[:maxMatchChecks]
	}

	type scored struct {
		pkg   AHPackage
		score int
	}
	var cands []scored
	for _, f := range found {
		p, err := ah.packageVersion(ctx, f.Ref, snap.ChartVersion)
		if err != nil {
			return nil, nil, err
		}
		if p == nil {
			continue
		}
		cands = append(cands, scored{pkg: *p, score: matchScore(snap, p)})
	}
	if len(cands) == 0 {
		return nil, nil, nil
	}

	best := 0
	for i := range cands {
		if cands[i].score > cands[best].score {
			best = i
		}
	}
	clear := cands[best].score >= 3
	for i := range cands {
		if i != best && cands[best].score-cands[i].score < 2 {
			clear = false
		}
	}
	// A lone candidate links without metadata evidence only when Artifact Hub
	// has no other package by that name.
	if len(cands) == 1 && sameName == 1 && complete {
		clear = true
	}
	if clear {
		return &Link{Kind: SourceArtifactHub, Ref: cands[best].pkg.Ref, Chart: snap.Chart, Method: LinkMatched}, nil, nil
	}

	out := make([]Candidate, 0, len(cands))
	for _, c := range cands {
		r := c.pkg.Repo
		out = append(out, Candidate{
			Ref:         c.pkg.Ref,
			DisplayName: cmp.Or(r.DisplayName, r.Name),
			Publisher:   cmp.Or(r.Org, r.Name),
			Verified:    r.Verified || r.Official,
		})
	}
	return nil, out, nil
}

func matchScore(snap Snapshot, p *AHPackage) int {
	score := 0
	if h := normURL(snap.Match.Home); h != "" && h == normURL(p.HomeURL) {
		score += 3
	}
	if anyShared(snap.Match.Sources, p.Links, normURL) {
		score += 3
	}
	if anyShared(snap.Match.Maintainers, p.Maintainers, func(s string) string { return strings.ToLower(strings.TrimSpace(s)) }) {
		score++
	}
	if snap.Icon != "" && snap.Icon == p.Icon {
		score++
	}
	return score
}

// normURL drops scheme, "www." and trailing slashes, and lowercases.
func normURL(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	return strings.TrimRight(strings.TrimPrefix(s, "www."), "/")
}

func anyShared(a, b []string, norm func(string) string) bool {
	seen := make(map[string]bool, len(a))
	for _, s := range a {
		if n := norm(s); n != "" {
			seen[n] = true
		}
	}
	for _, s := range b {
		if seen[norm(s)] {
			return true
		}
	}
	return false
}

func boolRank(b bool) int {
	if b {
		return 1
	}
	return 0
}
