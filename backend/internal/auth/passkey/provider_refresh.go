package passkey

// provider_refresh.go — keeps ProviderNames current from FIDO C-MDS
// (passkey plan U9b, KTD15).
//
// Every replica runs a ProviderRefresher. Each tick it first installs any
// newer copy another replica stored, then, when fetching is on and it wins
// the store's refresh lease, fetches C-MDS with localCopySerial. So at most
// one replica fetches per lease, and the copy reaches every replica through
// PostgreSQL. A fetch that fails leaves the cached names in place and is
// retried after ProviderRetryAfter.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/kubecenter/kubecenter/internal/recoverutil"
)

const (
	// ProviderRefreshAfter is how long a stored or unchanged copy is kept
	// before the next fetch. C-MDS asks clients not to fetch more than daily.
	ProviderRefreshAfter = 24 * time.Hour
	// ProviderRetryAfter is the wait after a failed fetch, and how long a
	// claimed lease holds off other replicas.
	ProviderRetryAfter = time.Hour
	// ProviderTickInterval is how often each replica checks.
	ProviderTickInterval = 10 * time.Minute
	// providerFetchTimeout bounds one fetch, body included.
	providerFetchTimeout = time.Minute
)

// ProviderMetadataStore is the cached C-MDS copy; *store.PasskeyStore
// implements it.
type ProviderMetadataStore interface {
	ClaimProviderMetadataRefresh(ctx context.Context, retryAfter time.Duration) (serial int64, claimed bool, err error)
	SaveProviderMetadata(ctx context.Context, serial int64, names map[string]string, refreshAfter time.Duration) (saved bool, err error)
	RecordProviderMetadataAttempt(ctx context.Context, retryAfter time.Duration, failure string) error
	ProviderMetadataSerial(ctx context.Context) (int64, error)
	LoadProviderMetadata(ctx context.Context) (int64, map[string]string, error)
}

// ProviderRefresher fetches C-MDS into the store and installs stored copies
// into Names.
type ProviderRefresher struct {
	names  *ProviderNames
	store  ProviderMetadataStore
	url    string
	client *http.Client
	logger *slog.Logger
	// hosts, when set, holds fetching off until a passkey hostname is in
	// force, so an install that has not set passkeys up never contacts C-MDS.
	hosts *Hostnames

	// failing is the last fetch failure logged, so a lasting outage logs one
	// warning rather than one per attempt. Only Run's goroutine touches it.
	failing string
}

// NewProviderRefresher returns a refresher. An empty metadataURL never
// fetches but still installs copies other replicas store.
func NewProviderRefresher(names *ProviderNames, store ProviderMetadataStore, metadataURL string, logger *slog.Logger) *ProviderRefresher {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	return &ProviderRefresher{
		names:  names,
		store:  store,
		url:    metadataURL,
		logger: logger,
		client: &http.Client{
			Transport: transport,
			Timeout:   providerFetchTimeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New("too many redirects")
				}
				if via[0].URL.Scheme == "https" && req.URL.Scheme != "https" {
					return fmt.Errorf("refusing a redirect from https to %s", req.URL.Scheme)
				}
				return nil
			},
		},
	}
}

// FetchWhileConfigured holds fetching off while hosts has no hostname in
// force; stored copies are still installed. It returns r.
func (r *ProviderRefresher) FetchWhileConfigured(hosts *Hostnames) *ProviderRefresher {
	r.hosts = hosts
	return r
}

// Run ticks at once, so a new replica shows cached names without waiting,
// then every ProviderTickInterval until ctx ends. Each tick recovers from a
// panic on its own.
func (r *ProviderRefresher) Run(ctx context.Context) {
	if r.url == "" {
		r.logger.Info("passkey provider name fetching is off; using cached and built-in names")
	}
	ticker := time.NewTicker(ProviderTickInterval)
	defer ticker.Stop()
	for {
		recoverutil.Tick(ctx, r.logger, "passkey provider names", func(ctx context.Context) {
			if err := r.Tick(ctx); err != nil && ctx.Err() == nil {
				r.logger.Warn("refreshing passkey provider names", "error", err)
			}
		})
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Tick installs a newer stored copy, then fetches when fetching is on and
// the lease is free. Store errors are returned; fetch failures are recorded
// in the store and logged instead.
func (r *ProviderRefresher) Tick(ctx context.Context) error {
	if err := r.sync(ctx); err != nil {
		return err
	}
	if r.url == "" {
		return nil
	}
	if r.hosts != nil {
		if _, err := r.hosts.Current(ctx); errors.Is(err, ErrNotConfigured) {
			return nil
		} else if err != nil {
			return err
		}
	}
	serial, claimed, err := r.store.ClaimProviderMetadataRefresh(ctx, ProviderRetryAfter)
	if err != nil || !claimed {
		return err
	}

	newSerial, names, modified, err := r.fetch(ctx, serial)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err() // shutting down; the lease lapses on its own
		}
		r.noteFailure(err)
		return r.store.RecordProviderMetadataAttempt(ctx, ProviderRetryAfter, err.Error())
	}
	r.noteSuccess()
	if !modified {
		return r.store.RecordProviderMetadataAttempt(ctx, ProviderRefreshAfter, "")
	}
	saved, err := r.store.SaveProviderMetadata(ctx, newSerial, names, ProviderRefreshAfter)
	if err != nil {
		return err
	}
	if saved {
		r.names.Replace(newSerial, names)
		r.logger.Info("passkey provider names updated", "serial", newSerial, "names", len(names))
	}
	return nil
}

// sync installs the stored copy when it is newer than the one in use.
func (r *ProviderRefresher) sync(ctx context.Context) error {
	stored, err := r.store.ProviderMetadataSerial(ctx)
	if err != nil || stored <= r.names.Serial() {
		return err
	}
	serial, names, err := r.store.LoadProviderMetadata(ctx)
	if err != nil {
		return err
	}
	r.names.Replace(serial, names)
	return nil
}

// fetch asks for a copy newer than serial. modified is false when the
// service answers 304 Not Modified.
func (r *ProviderRefresher) fetch(ctx context.Context, serial int64) (newSerial int64, names map[string]string, modified bool, err error) {
	u, err := url.Parse(r.url)
	if err != nil {
		return 0, nil, false, fmt.Errorf("provider metadata URL: %w", err)
	}
	if serial > 0 {
		q := u.Query()
		q.Set("localCopySerial", strconv.FormatInt(serial, 10))
		u.RawQuery = q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return 0, nil, false, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "k8sCenter")

	resp, err := r.client.Do(req)
	if err != nil {
		// *url.Error repeats the full URL, query included; a mirror may
		// carry a token there, and this text is logged and stored.
		if ue, ok := errors.AsType[*url.Error](err); ok {
			err = ue.Err
		}
		return 0, nil, false, fmt.Errorf("fetching provider metadata: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
	}()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotModified:
		return 0, nil, false, nil
	default:
		return 0, nil, false, fmt.Errorf("provider metadata service answered HTTP %d", resp.StatusCode)
	}
	newSerial, names, err = ParseConvenienceMetadata(resp.Body)
	if err != nil {
		return 0, nil, false, err
	}
	return newSerial, names, true, nil
}

func (r *ProviderRefresher) noteFailure(err error) {
	if msg := err.Error(); msg != r.failing {
		r.failing = msg
		r.logger.Warn("cannot fetch passkey provider names; using cached and built-in names until it succeeds",
			"url", logURL(r.url), "error", err, "retryAfter", ProviderRetryAfter)
	}
}

func (r *ProviderRefresher) noteSuccess() {
	if r.failing != "" {
		r.failing = ""
		r.logger.Info("passkey provider names reachable again", "url", logURL(r.url))
	}
}

// logURL drops the query, which a mirror may use for a token.
func logURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "(invalid URL)"
	}
	u.RawQuery, u.Fragment, u.User = "", "", nil
	return u.String()
}
