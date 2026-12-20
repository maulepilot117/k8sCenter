package helm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/kubecenter/kubecenter/internal/k8s"
)

const (
	maxIndexBytes  = 4 << 20 // yaml.v3 allocates ~24x the input (10 MiB measured 241 MiB)
	indexTimeout   = 10 * time.Second
	maxIndexRedirs = 3
	indexUserAgent = "k8sCenter"
)

var errIndexTooLarge = errors.New("repository index too large; link its Artifact Hub package instead")

// Swapped by tests so a loopback server is reachable; production never skips them.
var (
	validateURL = k8s.ValidateRemoteURLContext
	dialContext = k8s.SafeDialContext
)

// ValidateRepoURL checks the shape and the address of a user-typed repo URL.
func ValidateRepoURL(ctx context.Context, raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid repository URL: %w", err)
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return errors.New("repository URL must be http or https")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
		return errors.New("repository URL must not carry credentials, a query or a fragment")
	}
	if err := validateURL(ctx, raw); err != nil {
		return fmt.Errorf("repository URL not allowed: %w", err)
	}
	return nil
}

// RepoVersions returns the versions of chart listed in <repoURL>/index.yaml.
func RepoVersions(ctx context.Context, repoURL, chart string) ([]string, error) {
	if err := ValidateRepoURL(ctx, repoURL); err != nil {
		return nil, err
	}
	client := &http.Client{
		Timeout:   indexTimeout,
		Transport: &http.Transport{DialContext: dialContext, Proxy: nil},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxIndexRedirs {
				return errors.New("too many redirects")
			}
			return validateURL(req.Context(), req.URL.String())
		},
	}
	defer client.CloseIdleConnections()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(repoURL, "/")+"/index.yaml", nil)
	if err != nil {
		return nil, fmt.Errorf("building index request: %w", err)
	}
	req.Header.Set("User-Agent", indexUserAgent)
	res, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: fetching index: %w", ErrUnreachable, err)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusTooManyRequests || res.StatusCode >= 500 {
		return nil, fmt.Errorf("%w: HTTP %d", ErrUnreachable, res.StatusCode)
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("repository index returned HTTP %d", res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxIndexBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: reading index: %w", ErrUnreachable, err)
	}
	if len(body) > maxIndexBytes {
		return nil, errIndexTooLarge
	}
	return parseIndex(body, chart)
}

// parseIndex decodes only entries[chart][].version; empty versions are dropped.
func parseIndex(body []byte, chart string) ([]string, error) {
	var idx struct {
		Entries map[string][]struct {
			Version string `yaml:"version"`
		} `yaml:"entries"`
	}
	if err := yaml.Unmarshal(body, &idx); err != nil {
		return nil, fmt.Errorf("parsing repository index: %w", err)
	}
	var out []string
	for _, e := range idx.Entries[chart] {
		if e.Version != "" {
			out = append(out, e.Version)
		}
	}
	return out, nil
}
