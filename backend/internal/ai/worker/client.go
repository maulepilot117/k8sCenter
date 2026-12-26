package worker

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json/v2"
	"errors"
	"io"
	"mime"
	"net/http"
	"regexp"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

var (
	ErrStaleLease = contract.ErrLeaseLost
	errProtocol   = errors.New("invalid AI worker response")
	errRequest    = errors.New("AI worker request failed")
	serviceHost   = regexp.MustCompile("^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?[.]){2}svc$")
	podUID        = regexp.MustCompile("^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$")
)

type httpClient struct {
	base, workerID string
	client         *http.Client
}

// NewClient restricts the private API to the configured service. Only the
// mounted identity and roots are carried into the transport.
func NewClient(host, workerID string, cfg *tls.Config) (Client, error) {
	if !serviceHost.MatchString(host) || !podUID.MatchString(workerID) || workerID == "00000000-0000-0000-0000-000000000000" ||
		cfg == nil || cfg.InsecureSkipVerify || cfg.RootCAs == nil || len(cfg.RootCAs.Subjects()) == 0 ||
		len(cfg.Certificates) != 1 || len(cfg.Certificates[0].Certificate) == 0 || cfg.Certificates[0].PrivateKey == nil {
		return nil, errors.New("invalid AI worker identity or backend")
	}
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{
			MinVersion:   tls.VersionTLS13,
			ServerName:   host,
			RootCAs:      cfg.RootCAs.Clone(),
			Certificates: cfg.Certificates,
		},
		IdleConnTimeout:        30 * time.Second,
		MaxResponseHeaderBytes: 16 << 10,
		DisableCompression:     true,
	}
	return &httpClient{
		base:     "https://" + host + ":9443/worker/v1/",
		workerID: workerID,
		client: &http.Client{
			Transport:     transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func (c *httpClient) validGrant(g *contract.WorkerGrant, pool string) bool {
	return g != nil && g.Pool == pool && g.Token != "" && g.Lease.WorkerID == c.workerID &&
		g.Lease.JobID != "" && g.Lease.Epoch > 0 && g.Lease.ExpiresAt.After(time.Now())
}

func (c *httpClient) post(ctx context.Context, op string, in contract.WorkerRequest) (contract.WorkerResponse, error) {
	var out contract.WorkerResponse
	if !validPool(in.Pool) {
		return out, contract.ErrInvalidJob
	}
	if op != "claim" && !c.validGrant(in.Grant, in.Pool) {
		return out, ErrStaleLease
	}
	in.WorkerID = c.workerID
	timeout := 5 * time.Second
	if op == "dispatch" || op == "next" {
		// Allow the backend time to settle the attempt before returning.
		timeout = contract.ConsentLifetime + 15*time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	data, err := json.Marshal(in)
	if err != nil {
		return out, errRequest
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+op, bytes.NewReader(data))
	if err != nil {
		return out, errRequest
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := c.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return out, context.Cause(ctx)
		}
		return out, errRequest
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusNoContent:
		if op == "claim" {
			return out, nil
		}
		return out, errProtocol
	case http.StatusConflict:
		return out, ErrStaleLease
	case http.StatusPreconditionFailed:
		if op == "dispatch" {
			return out, contract.ErrConsentRequired
		}
		return out, errRequest
	case http.StatusOK:
	default:
		return out, errRequest
	}
	media, _, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		return out, errProtocol
	}
	const limit = 16 << 10
	raw, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || len(raw) > limit || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) ||
		json.Unmarshal(raw, &out, json.RejectUnknownMembers(true)) != nil {
		return contract.WorkerResponse{}, errProtocol
	}
	if (op == "claim" || op == "renew") && !c.validGrant(out.Grant, in.Pool) {
		return contract.WorkerResponse{}, errProtocol
	}
	if op == "event" && out.Sequence <= 0 {
		return contract.WorkerResponse{}, errProtocol
	}
	return out, nil
}

func (c *httpClient) Claim(ctx context.Context, pool string) (*contract.WorkerGrant, error) {
	out, err := c.post(ctx, "claim", contract.WorkerRequest{Pool: pool})
	return out.Grant, err
}

func (c *httpClient) Renew(ctx context.Context, g contract.WorkerGrant) (*contract.WorkerGrant, error) {
	out, err := c.post(ctx, "renew", contract.WorkerRequest{Pool: g.Pool, Grant: &g})
	return out.Grant, err
}

func (c *httpClient) Next(ctx context.Context, g contract.WorkerGrant) (string, error) {
	out, err := c.post(ctx, "next", contract.WorkerRequest{Pool: g.Pool, Grant: &g})
	return out.Action, err
}

func (c *httpClient) Dispatch(ctx context.Context, g contract.WorkerGrant) error {
	out, err := c.post(ctx, "dispatch", contract.WorkerRequest{Pool: g.Pool, Grant: &g})
	if err == nil && out != (contract.WorkerResponse{}) {
		return errProtocol
	}
	return err
}

func (c *httpClient) Event(ctx context.Context, g contract.WorkerGrant, e contract.Event) (int64, error) {
	out, err := c.post(ctx, "event", contract.WorkerRequest{Pool: g.Pool, Grant: &g, Event: &e})
	return out.Sequence, err
}

func (c *httpClient) Finish(ctx context.Context, g contract.WorkerGrant, status string) error {
	_, err := c.post(ctx, "finish", contract.WorkerRequest{Pool: g.Pool, Grant: &g, Status: status})
	return err
}
