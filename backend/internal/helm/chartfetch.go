package helm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"helm.sh/helm/v4/pkg/chart"
	"helm.sh/helm/v4/pkg/chart/loader/archive"
	c2load "helm.sh/helm/v4/pkg/chart/v2/loader"
)

const (
	maxChartBytes        = 20 << 20  // compressed archive
	maxChartDecompressed = 100 << 20 // everything the archive expands to
	maxChartRedirs       = 5
)

var (
	// ErrOCIUnsupported: the linked source publishes the chart only as an OCI artifact.
	ErrOCIUnsupported   = errors.New("charts in OCI registries are not supported yet")
	errChartNotInSource = errors.New("the linked source does not list that chart version")
	errChartMismatch    = errors.New("the downloaded chart is not the expected name and version")
	errChartTooLarge    = errors.New("chart archive too large")
)

// parseChartURL streams an index and returns the first urls item of
// entries[chart] at version, unresolved. It is "" when there is none.
func parseChartURL(r io.Reader, chart, version string) (string, error) {
	s := versionSink{want: version}
	if err := parseIndexInto(r, chart, &s); err != nil {
		return "", err
	}
	return s.found, nil
}

// RepoChartURL returns where repoURL's index says chart at version is
// published; a relative URL resolves against the repository.
func RepoChartURL(ctx context.Context, repoURL, chart, version string) (string, error) {
	s := versionSink{want: version}
	if err := streamIndex(ctx, repoURL, chart, &s); err != nil {
		return "", err
	}
	if s.found == "" {
		return "", errChartNotInSource
	}
	ref, err := url.Parse(s.found)
	if err != nil {
		return "", fmt.Errorf("%w: unreadable chart URL", errChartNotInSource)
	}
	base, err := url.Parse(strings.TrimRight(repoURL, "/") + "/")
	if err != nil {
		return "", err
	}
	return base.ResolveReference(ref).String(), nil
}

// FetchChart downloads and loads the chart archive at chartURL and checks it
// is wantName at wantVersion. The address is checked like a repository's.
func FetchChart(ctx context.Context, chartURL, wantName, wantVersion string) (chart.Charter, error) {
	u, err := url.Parse(chartURL)
	if err != nil {
		return nil, fmt.Errorf("invalid chart URL: %w", err)
	}
	switch {
	case u.Scheme == "oci":
		return nil, ErrOCIUnsupported
	case u.Scheme != "http" && u.Scheme != "https", u.User != nil:
		return nil, errors.New("chart URL must be http or https without credentials")
	}
	if err := validateURL(ctx, chartURL); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrRepoURLNotAllowed, err)
	}
	client := safeClient(maxChartRedirs)
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, chartURL, nil)
	if err != nil {
		return nil, fmt.Errorf("building chart request: %w", err)
	}
	req.Header.Set("User-Agent", indexUserAgent)
	res, err := client.Do(req)
	if err != nil {
		if errors.Is(err, errRedirectBlocked) || ctx.Err() != nil {
			return nil, fmt.Errorf("fetching chart: %w", err)
		}
		return nil, fmt.Errorf("%w: fetching chart: %w", ErrUnreachable, err)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusTooManyRequests || res.StatusCode >= 500 {
		return nil, fmt.Errorf("%w: HTTP %d", ErrUnreachable, res.StatusCode)
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("chart download returned HTTP %d", res.StatusCode)
	}
	if res.ContentLength > maxChartBytes {
		return nil, errChartTooLarge
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxChartBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("reading chart: %w", ctx.Err())
		}
		return nil, fmt.Errorf("%w: reading chart: %w", ErrUnreachable, err)
	}
	if len(body) > maxChartBytes {
		return nil, errChartTooLarge
	}
	// Per-call budget: the package-level limit is shared and never mutated here.
	budget := archive.NewBudgetedReader(maxChartDecompressed, archive.MaxChartTarEntryCount)
	files, err := archive.LoadArchiveFilesWithBudget(bytes.NewReader(body), budget)
	if err != nil {
		return nil, fmt.Errorf("unable to read chart archive: %w", err)
	}
	c, err := c2load.LoadFilesWithBudget(files, budget)
	if err != nil {
		return nil, fmt.Errorf("unable to load chart: %w", err)
	}
	if c.Metadata == nil || c.Metadata.Name != wantName || !sameVersion(c.Metadata.Version, wantVersion) {
		return nil, errChartMismatch
	}
	return c, nil
}

// chartFor downloads chartName at version from the release's linked source.
// chartName is the deployed chart, not a name the link carries.
func (h *Handler) chartFor(ctx context.Context, link *Link, chartName, version string) (chart.Charter, error) {
	var (
		u   string
		err error
	)
	switch link.Kind {
	case SourceArtifactHub:
		if h.ah == nil {
			return nil, errors.New("artifact hub is not available")
		}
		u, err = h.ah.ChartURL(ctx, link.Ref, version)
	case SourceRepo:
		u, err = RepoChartURL(ctx, link.Ref, chartName, version)
	default:
		return nil, fmt.Errorf("unknown source kind %q", link.Kind)
	}
	if err != nil {
		return nil, err
	}
	return FetchChart(ctx, u, chartName, version)
}
