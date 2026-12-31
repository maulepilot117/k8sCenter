package helm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/Masterminds/semver/v3"
	"helm.sh/helm/v4/pkg/chart"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/errdef"
	"oras.land/oras-go/v2/registry"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/errcode"
)

const (
	ociChartLayerType   = "application/vnd.cncf.helm.chart.content.v1.tar+gzip"
	maxOCIManifestBytes = 64 << 10
	maxOCITags          = 10000
)

// ociPlainHTTP is a test seam so a loopback httptest registry is reachable;
// production never sets it, so every registry is reached over HTTPS.
var ociPlainHTTP = false

var errTooManyTags = errors.New("the registry lists too many tags")

// newOCIRepo opens ref (oci://host[:port]/path, any tag ignored) through
// safeClient, with creds for that registry host only.
func newOCIRepo(ctx context.Context, ref string, creds *RepoCredentials) (*remote.Repository, error) {
	rest, ok := strings.CutPrefix(ref, "oci://")
	if !ok {
		return nil, fmt.Errorf("%w: not an oci:// reference", errChartUnreadable)
	}
	r, err := registry.ParseReference(rest)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid OCI reference: %w", errChartUnreadable, err)
	}
	r.Reference = ""
	if err := checkAddr(ctx, "https://"+r.Registry); err != nil {
		return nil, err
	}
	client := &auth.Client{Client: safeClient(maxChartRedirs, chartTimeout), Header: http.Header{"User-Agent": {indexUserAgent}}}
	if creds != nil {
		client.Credential = auth.StaticCredential(r.Registry, auth.Credential{Username: creds.Username, Password: creds.Password})
	}
	return &remote.Repository{Client: client, Reference: r, PlainHTTP: ociPlainHTTP, MaxMetadataBytes: maxOCIManifestBytes}, nil
}

// ociErr classifies a registry failure like the http fetch path does.
func ociErr(ctx context.Context, what string, err error) error {
	var ue *url.Error
	var re *errcode.ErrorResponse
	switch {
	case errors.Is(err, errPlainHTTPAuth):
		return fmt.Errorf("%w: %s: %w", errChartUnreadable, what, err)
	case errors.Is(err, errRedirectBlocked) || ctx.Err() != nil:
		return fmt.Errorf("%s: %w", what, err)
	case errors.Is(err, errdef.ErrNotFound), errors.As(err, &re) && re.StatusCode == http.StatusNotFound:
		return fmt.Errorf("%w: %s: %w", errChartNotInSource, what, err)
	case errors.As(err, &re) && (re.StatusCode == http.StatusTooManyRequests || re.StatusCode >= 500):
		return fmt.Errorf("%w: %s: %w", ErrUnreachable, what, err)
	case errors.As(err, &ue):
		return fmt.Errorf("%w: %s: %w", ErrUnreachable, what, err)
	}
	return fmt.Errorf("%w: %s: %w", errChartUnreadable, what, err)
}

// OCIVersions lists the strict-semver tags of the chart at ref, with Helm's
// "_" turned back into "+", newest first.
func OCIVersions(ctx context.Context, ref string, creds *RepoCredentials) ([]string, error) {
	repo, err := newOCIRepo(ctx, ref, creds)
	if err != nil {
		return nil, err
	}
	defer closeIdle(repo)
	var vs []*semver.Version
	n := 0
	err = repo.Tags(ctx, "", func(tags []string) error {
		if n += len(tags); n > maxOCITags {
			return errTooManyTags
		}
		for _, t := range tags {
			if v, err := semver.StrictNewVersion(strings.ReplaceAll(t, "_", "+")); err == nil {
				vs = append(vs, v)
			}
		}
		return nil
	})
	if errors.Is(err, errTooManyTags) {
		return nil, fmt.Errorf("%w: %w", errChartUnreadable, err)
	} else if err != nil {
		return nil, ociErr(ctx, "listing tags", err)
	}
	sort.Sort(sort.Reverse(semver.Collection(vs)))
	out := make([]string, len(vs))
	for i, v := range vs {
		out[i] = v.Original()
	}
	return out, nil
}

// FetchOCIChart downloads the chart layer of ref at wantVersion, verifies its
// size and digest, and loads it as FetchChart does. It also returns the
// sha256 (hex) of the layer bytes.
func FetchOCIChart(ctx context.Context, ref, wantName, wantVersion string, creds *RepoCredentials) (chart.Charter, string, error) {
	repo, err := newOCIRepo(ctx, ref, creds)
	if err != nil {
		return nil, "", err
	}
	defer closeIdle(repo)
	mdesc, rc, err := repo.FetchReference(ctx, strings.ReplaceAll(wantVersion, "+", "_"))
	if err != nil {
		return nil, "", ociErr(ctx, "fetching manifest", err)
	}
	defer rc.Close()
	if mdesc.Size > maxOCIManifestBytes {
		return nil, "", fmt.Errorf("%w: manifest of %d bytes", errChartUnreadable, mdesc.Size)
	}
	raw, err := content.ReadAll(rc, mdesc) // bounded by the size, checked against the digest
	if err != nil {
		return nil, "", ociErr(ctx, "reading manifest", err)
	}
	var m struct {
		Layers []struct {
			MediaType string `json:"mediaType"`
			Digest    string `json:"digest"`
			Size      int64  `json:"size"`
		} `json:"layers"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, "", fmt.Errorf("%w: manifest: %w", errChartUnreadable, err)
	}
	found := -1
	for i, l := range m.Layers {
		if l.MediaType == ociChartLayerType {
			if found >= 0 {
				return nil, "", fmt.Errorf("%w: more than one chart layer", errChartUnreadable)
			}
			found = i
		}
	}
	if found < 0 {
		return nil, "", fmt.Errorf("%w: no chart layer", errChartUnreadable)
	}
	layer := m.Layers[found]
	switch {
	case layer.Size > maxChartBytes:
		return nil, "", errChartTooLarge
	case layer.Size < 0 || !strings.HasPrefix(layer.Digest, "sha256:"):
		return nil, "", fmt.Errorf("%w: bad chart layer descriptor", errChartUnreadable)
	}
	if err := chartWork.Acquire(ctx, chartWorkBytes); err != nil {
		return nil, "", err
	}
	defer chartWork.Release(chartWorkBytes)
	bdesc, brc, err := repo.Blobs().FetchReference(ctx, layer.Digest)
	if err != nil {
		return nil, "", ociErr(ctx, "fetching chart layer", err)
	}
	defer brc.Close()
	bdesc.Size = layer.Size // the manifest's size, not the server's, bounds the read
	body, err := content.ReadAll(brc, bdesc)
	if err != nil {
		return nil, "", ociErr(ctx, "reading chart layer", err)
	}
	return loadChart(body, wantName, wantVersion)
}

func closeIdle(repo *remote.Repository) {
	if c, ok := repo.Client.(*auth.Client); ok {
		c.Client.CloseIdleConnections()
	}
}
