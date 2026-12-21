package helm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// ArtifactHubAPI is Artifact Hub's public API root.
const ArtifactHubAPI = "https://artifacthub.io/api/v1"

const (
	maxAHBody      = 4 << 20 // 4 MiB
	ahTimeout      = 10 * time.Second
	ahCacheTTL     = time.Hour
	ahCacheEntries = 500
	ahSearchLimit  = 60
	ahImageBase    = "https://artifacthub.io/image/"
)

// ErrUnreachable covers network errors, 429 and 5xx from Artifact Hub, and a
// rate-limit wait that cannot finish before the deadline.
var ErrUnreachable = errors.New("artifact hub unreachable")

// AHPackage is a Helm package on Artifact Hub.
type AHPackage struct {
	Ref, Name, Version, HomeURL, Icon string // Ref is repo.name + "/" + name
	Links                             []string
	Maintainers                       []string // names
	Versions                          []string
	Repo                              struct {
		Name, DisplayName, URL, Org string
		Verified, Official          bool
	}
}

// ArtifactHub is a rate-limited, caching client for Artifact Hub's anonymous
// API. It never sends credentials or cookies.
type ArtifactHub struct {
	base    string
	http    *http.Client
	limiter *rate.Limiter
	cache   *ttlCache
}

func NewArtifactHub(base string) *ArtifactHub {
	return &ArtifactHub{
		base:    strings.TrimRight(base, "/"),
		http:    &http.Client{Timeout: ahTimeout},
		limiter: rate.NewLimiter(1, 5),
		cache:   newTTLCache(ahCacheTTL, ahCacheEntries),
	}
}

// Search returns the packages named exactly chart.
func (a *ArtifactHub) Search(ctx context.Context, chart string) ([]AHPackage, error) {
	pkgs, _, err := a.search(ctx, chart)
	return pkgs, err
}

// search also reports whether the result holds every match Artifact Hub has.
func (a *ArtifactHub) search(ctx context.Context, chart string) ([]AHPackage, bool, error) {
	q := url.Values{"ts_query_web": {chart}, "kind": {"0"}, "limit": {strconv.Itoa(ahSearchLimit)}}
	resp, err := a.get(ctx, "/packages/search?"+q.Encode())
	if err != nil {
		return nil, false, err
	}
	if resp.status != http.StatusOK {
		return nil, false, fmt.Errorf("artifact hub search: HTTP %d", resp.status)
	}
	pkgs, returned, err := parseSearch(resp.body, chart)
	if err != nil {
		return nil, false, err
	}
	// Without Pagination-Total-Count the result may be partial.
	return pkgs, resp.total >= 0 && resp.total <= returned, nil
}

// Package returns a package at its latest version.
func (a *ArtifactHub) Package(ctx context.Context, ref string) (*AHPackage, error) {
	path, err := refPath(ref)
	if err != nil {
		return nil, err
	}
	resp, err := a.get(ctx, path)
	if err != nil {
		return nil, err
	}
	if resp.status != http.StatusOK {
		return nil, fmt.Errorf("artifact hub package %s: HTTP %d", ref, resp.status)
	}
	return parsePackage(resp.body)
}

// HasVersion reports whether the package published version.
func (a *ArtifactHub) HasVersion(ctx context.Context, ref, version string) (bool, error) {
	p, err := a.packageVersion(ctx, ref, version)
	return p != nil, err
}

// packageVersion returns the package as published at version, or nil when
// that version does not exist.
func (a *ArtifactHub) packageVersion(ctx context.Context, ref, version string) (*AHPackage, error) {
	path, err := refPath(ref)
	if err != nil {
		return nil, err
	}
	version = ahVersion(version)
	// Release metadata is attacker-writable: "..", "." or "/" would let a
	// path-cleaning hop answer with another version (a version without a digit
	// covers "." and "..").
	if !strings.ContainsAny(version, "0123456789") || strings.ContainsAny(version, "/\\?#") {
		return nil, nil
	}
	resp, err := a.get(ctx, path+"/"+url.PathEscape(version))
	if err != nil {
		return nil, err
	}
	switch resp.status {
	case http.StatusOK:
		p, err := parsePackage(resp.body)
		if err != nil || ahVersion(p.Version) != version {
			return nil, err // a body for another version is not this version
		}
		return p, nil
	case http.StatusNotFound:
		return nil, nil
	}
	return nil, fmt.Errorf("artifact hub package %s %s: HTTP %d", ref, version, resp.status)
}

// ahVersion drops the "v" a chart version may carry: Artifact Hub stores
// versions as parsed semver, so "v1.14.0" is served only as "1.14.0".
func ahVersion(v string) string {
	if len(v) > 1 && v[0] == 'v' && v[1] >= '0' && v[1] <= '9' {
		return v[1:]
	}
	return v
}

func refPath(ref string) (string, error) {
	repo, name, ok := strings.Cut(ref, "/")
	if !ok || !validRefPart(repo) || !validRefPart(name) {
		return "", fmt.Errorf("invalid artifact hub ref %q", ref)
	}
	return "/packages/helm/" + url.PathEscape(repo) + "/" + url.PathEscape(name), nil
}

func validRefPart(s string) bool { return s != "" && !strings.ContainsAny(s, "/?#") }

type ahResponse struct {
	status int
	body   []byte
	total  int // Pagination-Total-Count, -1 when absent
}

// get fetches path, serving 200 and 404 answers from the cache.
func (a *ArtifactHub) get(ctx context.Context, path string) (ahResponse, error) {
	u := a.base + path
	if r, ok := a.cache.get(u); ok {
		return r, nil
	}
	if err := a.limiter.Wait(ctx); err != nil {
		if ctx.Err() != nil {
			return ahResponse{}, ctx.Err()
		}
		return ahResponse{}, fmt.Errorf("%w: rate limit: %w", ErrUnreachable, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return ahResponse{}, fmt.Errorf("artifact hub request: %w", err)
	}
	req.Header.Set("User-Agent", "k8sCenter")
	req.Header.Set("Accept", "application/json")
	res, err := a.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ahResponse{}, ctx.Err()
		}
		return ahResponse{}, fmt.Errorf("%w: %w", ErrUnreachable, err)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusTooManyRequests || res.StatusCode >= 500 {
		return ahResponse{}, fmt.Errorf("%w: HTTP %d", ErrUnreachable, res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxAHBody+1))
	if err != nil {
		if ctx.Err() != nil {
			return ahResponse{}, ctx.Err()
		}
		return ahResponse{}, fmt.Errorf("%w: reading body: %w", ErrUnreachable, err)
	}
	if len(body) > maxAHBody {
		return ahResponse{}, fmt.Errorf("artifact hub response over %d bytes", maxAHBody)
	}
	r := ahResponse{status: res.StatusCode, body: body, total: -1}
	if n, err := strconv.Atoi(res.Header.Get("Pagination-Total-Count")); err == nil {
		r.total = n
	}
	if r.status == http.StatusOK || r.status == http.StatusNotFound {
		a.cache.put(u, r)
	}
	return r, nil
}

// Wire shapes, per https://artifacthub.io/docs/api/openapi.yaml.
type ahRepoJSON struct {
	Name              string `json:"name"`
	DisplayName       string `json:"display_name"`
	URL               string `json:"url"`
	OrganizationName  string `json:"organization_name"`
	VerifiedPublisher bool   `json:"verified_publisher"`
	Official          bool   `json:"official"`
}

type ahPackageJSON struct {
	Name        string      `json:"name"`
	Version     string      `json:"version"`
	HomeURL     string      `json:"home_url"`
	LogoImageID string      `json:"logo_image_id"`
	Official    bool        `json:"official"`
	Repository  *ahRepoJSON `json:"repository"`
	Links       []struct {
		URL string `json:"url"`
	} `json:"links"`
	Maintainers []struct {
		Name string `json:"name"`
	} `json:"maintainers"`
	AvailableVersions []struct {
		Version string `json:"version"`
	} `json:"available_versions"`
}

func (j *ahPackageJSON) toPackage() (*AHPackage, bool) {
	if j.Repository == nil || !validRefPart(j.Repository.Name) || !validRefPart(j.Name) {
		return nil, false
	}
	p := &AHPackage{
		Ref: j.Repository.Name + "/" + j.Name, Name: j.Name, Version: j.Version, HomeURL: j.HomeURL,
	}
	if j.LogoImageID != "" {
		p.Icon = ahImageBase + j.LogoImageID
	}
	for _, l := range j.Links {
		if l.URL != "" {
			p.Links = append(p.Links, l.URL)
		}
	}
	for _, m := range j.Maintainers {
		if m.Name != "" {
			p.Maintainers = append(p.Maintainers, m.Name)
		}
	}
	for _, v := range j.AvailableVersions {
		if v.Version != "" {
			p.Versions = append(p.Versions, v.Version)
		}
	}
	r := j.Repository
	p.Repo.Name, p.Repo.DisplayName, p.Repo.URL, p.Repo.Org = r.Name, r.DisplayName, r.URL, r.OrganizationName
	p.Repo.Verified = r.VerifiedPublisher
	p.Repo.Official = r.Official || j.Official // either flag is Artifact Hub's "official" badge
	return p, true
}

// parseSearch returns the packages named exactly chart, and how many
// packages the response held in all.
func parseSearch(body []byte, chart string) ([]AHPackage, int, error) {
	var res struct {
		Packages []ahPackageJSON `json:"packages"`
	}
	if err := json.Unmarshal(body, &res); err != nil {
		return nil, 0, fmt.Errorf("artifact hub search: %w", err)
	}
	var out []AHPackage
	for i := range res.Packages {
		if res.Packages[i].Name != chart {
			continue
		}
		if p, ok := res.Packages[i].toPackage(); ok {
			out = append(out, *p)
		}
	}
	return out, len(res.Packages), nil
}

func parsePackage(body []byte) (*AHPackage, error) {
	var j ahPackageJSON
	if err := json.Unmarshal(body, &j); err != nil {
		return nil, fmt.Errorf("artifact hub package: %w", err)
	}
	p, ok := j.toPackage()
	if !ok {
		return nil, errors.New("artifact hub package: missing name or repository")
	}
	return p, nil
}

// ttlCache is a small mutex-guarded map with expiry and an entry cap.
type ttlCache struct {
	mu  sync.Mutex
	ttl time.Duration
	max int
	m   map[string]ttlEntry
}

type ttlEntry struct {
	r   ahResponse
	exp time.Time
}

func newTTLCache(ttl time.Duration, max int) *ttlCache {
	return &ttlCache{ttl: ttl, max: max, m: make(map[string]ttlEntry)}
}

func (c *ttlCache) get(k string) (ahResponse, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[k]
	if !ok || time.Now().After(e.exp) {
		delete(c.m, k)
		return ahResponse{}, false
	}
	return e.r, true
}

func (c *ttlCache) put(k string, r ahResponse) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if _, ok := c.m[k]; !ok && len(c.m) >= c.max {
		for key, e := range c.m {
			if now.After(e.exp) {
				delete(c.m, key)
			}
		}
		for key := range c.m { // still full: drop arbitrary entries
			if len(c.m) < c.max {
				break
			}
			delete(c.m, key)
		}
	}
	c.m[k] = ttlEntry{r: r, exp: now.Add(c.ttl)}
}
