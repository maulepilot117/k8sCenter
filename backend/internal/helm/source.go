package helm

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"helm.sh/helm/v4/pkg/chart"
)

var (
	// errRepoGone: a repository link whose admin repository was deleted.
	// Links carry no foreign key, so a dangling one is possible.
	errRepoGone      = errors.New("the linked repository was removed")
	errNoArtifactHub = errors.New("artifact hub is not available")
)

// repoGetter loads an admin repository and its credentials; *RepoStore is one.
type repoGetter interface {
	Get(ctx context.Context, id int64) (*Repository, *RepoCredentials, error)
}

// resolvedSource is where a link's charts come from: an http(s) repository,
// an OCI repository or Artifact Hub. Only an admin repository carries creds.
type resolvedSource struct {
	kind  SourceKind // SourceArtifactHub, SourceRepo or SourceOCI
	url   string     // repository URL; for SourceOCI the chart's own reference unless ociBase
	creds *RepoCredentials
	// ociBase: url is a registry namespace, and the chart name is appended.
	ociBase bool
	ah      artifactHub
	ahRef   string
}

// resolveSource turns a link into a source. repos and ah may be nil.
func resolveSource(ctx context.Context, repos repoGetter, ah artifactHub, kind SourceKind, ref string) (*resolvedSource, error) {
	switch kind {
	case SourceArtifactHub:
		return &resolvedSource{kind: kind, ah: ah, ahRef: ref}, nil
	case SourceRepo, SourceOCI:
		return &resolvedSource{kind: kind, url: ref}, nil
	case SourceRepository:
		id, err := strconv.ParseInt(ref, 10, 64)
		if err != nil || repos == nil {
			return nil, errRepoGone
		}
		r, creds, err := repos.Get(ctx, id)
		if errors.Is(err, ErrRepoNotFound) {
			return nil, errRepoGone
		} else if err != nil {
			return nil, err
		}
		if creds != nil && creds.Username == "" && creds.Password == "" {
			creds = nil
		}
		if r.Kind == RepoOCI {
			return &resolvedSource{kind: SourceOCI, url: r.URL, creds: creds, ociBase: true}, nil
		}
		return &resolvedSource{kind: SourceRepo, url: r.URL, creds: creds}, nil
	default:
		return nil, fmt.Errorf("unknown source kind %q", kind)
	}
}

// resolve resolves a link with h's repository store and Artifact Hub client.
func (h *Handler) resolve(ctx context.Context, kind SourceKind, ref string) (*resolvedSource, error) {
	return resolveSource(ctx, h.repos, h.ah, kind, ref)
}

// SetRepoStore wires the admin repositories; nil leaves none.
func (h *Handler) SetRepoStore(r *RepoStore) {
	if r != nil { // a typed nil in an interface is not nil
		h.repos, h.repoAdmin = r, r
	}
}

func (s *resolvedSource) ociRef(chart string) string {
	if s.ociBase {
		return strings.TrimRight(s.url, "/") + "/" + chart
	}
	return s.url
}

// versions lists the versions of chart the source publishes.
func (s *resolvedSource) versions(ctx context.Context, chart string) ([]string, error) {
	switch s.kind {
	case SourceArtifactHub:
		if s.ah == nil {
			return nil, errNoArtifactHub
		}
		p, err := s.ah.Package(ctx, s.ahRef)
		if err != nil {
			return nil, err
		}
		return p.Versions, nil
	case SourceOCI:
		return OCIVersions(ctx, s.ociRef(chart), s.creds)
	default:
		return RepoVersions(ctx, s.url, chart, s.creds)
	}
}

// chart downloads chart at version and returns it with its archive's sha256.
func (s *resolvedSource) chart(ctx context.Context, name, version string) (chart.Charter, string, error) {
	switch s.kind {
	case SourceArtifactHub:
		if s.ah == nil {
			return nil, "", errNoArtifactHub
		}
		u, err := s.ah.ChartURL(ctx, s.ahRef, version)
		if err != nil {
			return nil, "", err
		}
		return FetchChart(ctx, u, name, version, nil)
	case SourceOCI:
		return FetchOCIChart(ctx, s.ociRef(name), name, version, s.creds)
	default:
		u, err := RepoChartURL(ctx, s.url, name, version, s.creds)
		if err != nil {
			return nil, "", err
		}
		return FetchChart(ctx, u, name, version, credsFor(u, s.url, s.creds))
	}
}

// credsFor returns creds only when chartURL is on repoURL's scheme, host and port.
func credsFor(chartURL, repoURL string, creds *RepoCredentials) *RepoCredentials {
	c, err1 := url.Parse(chartURL)
	r, err2 := url.Parse(repoURL)
	if creds == nil || err1 != nil || err2 != nil || !sameOrigin(c, r) {
		return nil
	}
	return creds
}
