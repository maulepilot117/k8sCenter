package ai

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

var errDestination = errors.New("AI destination rejected")

type ModelTimeouts struct {
	Connect, FirstResponse, Idle time.Duration
}

type modelRequestKey struct{}

// WithModelRequest selects the installation's timeouts for investigation
// model calls. It carries no caller-supplied durations or authorization.
func WithModelRequest(ctx context.Context) context.Context {
	return context.WithValue(ctx, modelRequestKey{}, true)
}

// DestinationPolicy is installation-owned and immutable after publication.
// Internal keys include the complete normalized base path and port.
type DestinationPolicy struct {
	ModelTimeouts ModelTimeouts

	PrivateOnly  bool
	Internal     map[string]InternalService
	BlockedIPs   []netip.Addr
	BlockedHosts []string
	// ControlPlanes reads the current remote API server hostnames. The
	// transport checks them along with the local host at resolution and dial.
	ControlPlanes func(context.Context) ([]string, error)

	lookup func(context.Context, string, string) ([]netip.Addr, error)
	dial   func(context.Context, string, string) (net.Conn, error)
}

type InternalService struct {
	Addresses []netip.Addr
	Roots     *x509.CertPool
}

var (
	endpointLabel = regexp.MustCompile("^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$")
	endpointPath  = regexp.MustCompile("^[/a-zA-Z0-9._~-]*$")
)

// NormalizeEndpoint uses a narrow ASCII grammar so the credential binding,
// TLS server name and HTTP request all have one interpretation.
func NormalizeEndpoint(raw string) (string, error) {
	if len(raw) > 2048 || strings.ContainsAny(raw, "%?#\\") {
		return "", errDestination
	}
	for _, ch := range raw {
		if ch > 127 {
			return "", errDestination
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" || strings.HasSuffix(u.Host, ":") || !endpointPath.MatchString(u.Path) {
		return "", errDestination
	}
	host := strings.ToLower(u.Hostname())
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Is4In6() || ip.Is6() != strings.HasPrefix(u.Host, "[") {
			return "", errDestination
		}
		host = ip.String()
		if ip.Is6() {
			host = "[" + host + "]"
		}
	} else if strings.HasPrefix(u.Host, "[") || !validEndpointHost(host) {
		return "", errDestination
	}
	port := u.Port()
	if port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
			return "", errDestination
		}
		if n != 443 {
			host += ":" + port
		}
	}
	base := strings.TrimSuffix(u.Path, "/")
	if base != "" && (path.Clean(base) != base || strings.Contains(u.Path, "//")) {
		return "", errDestination
	}
	return "https://" + host + base, nil
}

func validEndpointHost(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	labels := strings.Split(host, ".")
	for _, label := range labels {
		if !endpointLabel.MatchString(label) {
			return false
		}
	}
	// Reject legacy numeric and hexadecimal IP spellings.
	last := labels[len(labels)-1]
	return last[0] >= 'a' && last[0] <= 'z'
}

// Validate checks the canonical identity without making network requests.
// DNS answers are checked separately on route resolution and again at dial.
func (p *DestinationPolicy) Validate(endpoint, trustRef string) error {
	normalized, err := NormalizeEndpoint(endpoint)
	if p == nil || err != nil || normalized != endpoint {
		return errDestination
	}
	u, _ := url.Parse(endpoint)
	host := u.Hostname()
	service, internal := p.Internal[endpoint]
	if service.Roots != nil && trustRef != "internal" {
		return errDestination
	}
	if (p.PrivateOnly && !internal) || (trustRef != "" && (trustRef != "internal" || !internal)) || (internal && len(service.Addresses) == 0) {
		return errDestination
	}
	switch u.Port() {
	case "":
	case "2379", "2380", "6443", "8080", "10250", "10255", "10257", "10259":
		return errDestination
	default:
		port, _ := strconv.Atoi(u.Port())
		if port < 1024 || !internal {
			return errDestination
		}
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		host == "kubernetes" || host == "kubernetes.default" || strings.HasPrefix(host, "kubernetes.default.") ||
		host == "metadata" || strings.HasPrefix(host, "metadata.") ||
		strings.EqualFold(host, os.Getenv("KUBERNETES_SERVICE_HOST")) {
		return errDestination
	}
	for _, blocked := range p.BlockedHosts {
		if strings.EqualFold(host, strings.TrimSuffix(blocked, ".")) {
			return errDestination
		}
	}
	for _, ip := range service.Addresses {
		if p.checkIP(ip, service) != nil {
			return errDestination
		}
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return p.checkIP(ip, service)
	}
	if !internal && (!strings.Contains(host, ".") || strings.HasSuffix(host, ".internal") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".svc")) {
		return errDestination
	}
	return nil
}

// IsGlobalUnicast includes special-purpose ranges. Never permit these, even
// via an explicit internal service entry.
var reservedDestinations = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("168.63.129.16/32"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
	netip.MustParsePrefix("fd00:ec2::254/128"),
}

func (p *DestinationPolicy) checkIP(ip netip.Addr, service InternalService) error {
	if !ip.IsGlobalUnicast() || ip.Is4In6() || ip.Zone() != "" || (ip.Is6() && !ip.IsPrivate() && !netip.MustParsePrefix("2000::/3").Contains(ip)) {
		return errDestination
	}
	for _, prefix := range reservedDestinations {
		if prefix.Contains(ip) {
			return errDestination
		}
	}
	if kube, err := netip.ParseAddr(os.Getenv("KUBERNETES_SERVICE_HOST")); err == nil && kube.Unmap() == ip {
		return errDestination
	}
	for _, blocked := range p.BlockedIPs {
		if ip == blocked.Unmap() {
			return errDestination
		}
	}
	if len(service.Addresses) > 0 {
		if !ip.IsPrivate() || !slices.Contains(service.Addresses, ip) {
			return errDestination
		}
	} else if ip.IsPrivate() {
		return errDestination
	}
	return nil
}

func (p *DestinationPolicy) resolve(ctx context.Context, u *url.URL) ([]netip.Addr, error) {
	lookupHost := func(host string) ([]netip.Addr, error) {
		if ip, err := netip.ParseAddr(host); err == nil {
			return []netip.Addr{ip}, nil
		}
		lookup := p.lookup
		if lookup == nil {
			lookup = net.DefaultResolver.LookupNetIP
		}
		// Absolute query prevents search suffix expansion in a Kubernetes pod.
		return lookup(ctx, "ip", strings.TrimSuffix(host, ".")+".")
	}
	ips, err := lookupHost(u.Hostname())
	if err != nil || len(ips) == 0 {
		return nil, errDestination
	}
	blocked := p.BlockedHosts
	if p.ControlPlanes != nil {
		hosts, err := p.ControlPlanes(ctx)
		if err != nil {
			return nil, errDestination
		}
		blocked = slices.Concat(blocked, hosts)
	}
	for _, host := range blocked {
		if host == "" || strings.EqualFold(host, u.Hostname()) {
			return nil, errDestination
		}
		addrs, err := lookupHost(host)
		if err != nil || len(addrs) == 0 {
			return nil, errDestination
		}
		for _, addr := range addrs {
			if slices.ContainsFunc(ips, func(ip netip.Addr) bool { return ip.Unmap() == addr.Unmap() }) {
				return nil, errDestination
			}
		}
	}
	service := p.Internal[u.String()]
	ips = slices.Clone(ips)
	for i, ip := range ips {
		ips[i] = ip.Unmap()
		if p.checkIP(ips[i], service) != nil {
			return nil, errDestination
		}
	}
	return ips, nil
}

func (p *DestinationPolicy) transport(ctx context.Context, endpoint, trustRef string) (http.RoundTripper, error) {
	return p.newTransport(ctx, endpoint, trustRef, nil)
}

func (p *DestinationPolicy) newTransport(ctx context.Context, endpoint, trustRef string, model *ModelTimeouts) (http.RoundTripper, error) {
	if err := p.Validate(endpoint, trustRef); err != nil {
		return nil, err
	}
	connect, header := 10*time.Second, 30*time.Second
	if model != nil {
		if model.Connect <= 0 || model.FirstResponse <= 0 || model.Idle <= 0 {
			return nil, errDestination
		}
		// Bound preflight DNS independently from the pinned dial. The
		// verified socket's deadline covers headers AND the first body byte.
		connect, header = model.Connect, 0
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, connect)
		defer cancel()
	}
	u, _ := url.Parse(endpoint)
	ips, err := p.resolve(ctx, u)
	if err != nil {
		return nil, err
	}
	pinned := ips[0]
	port := u.Port()
	if port == "" {
		port = "443"
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: u.Hostname()}
	if trustRef == "internal" {
		cfg.RootCAs = p.Internal[endpoint].Roots
	}
	dial := p.dial
	if dial == nil {
		dial = (&net.Dialer{Timeout: connect}).DialContext
	}
	tr := &http.Transport{
		DisableKeepAlives:      true,
		DisableCompression:     true,
		TLSClientConfig:        cfg,
		TLSHandshakeTimeout:    connect,
		ResponseHeaderTimeout:  header,
		MaxResponseHeaderBytes: 64 << 10,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if network != "tcp" || addr != net.JoinHostPort(u.Hostname(), port) {
				return nil, errDestination
			}
			current, err := p.resolve(ctx, u)
			if err != nil || !slices.Contains(current, pinned) {
				return nil, errDestination
			}
			return dial(ctx, "tcp", net.JoinHostPort(pinned.String(), port))
		},
	}
	return &boundTransport{endpoint: *u, transport: tr, model: model}, nil
}

// BindTransferCheck runs the final authorization on the verified TLS
// connection, after the dialer's second DNS lookup and before net/http can
// write headers or content. The router creates a private, single-use transport
// for every request. Recording adapters have no separate dial phase.
func BindTransferCheck(ctx context.Context, tr http.RoundTripper) error {
	b, ok := tr.(*boundTransport)
	if !ok {
		return BeforeTransfer(ctx)
	}
	t := b.transport
	if b.used.Load() || t.DialTLSContext != nil || t.DialContext == nil || t.TLSClientConfig == nil {
		return errDestination
	}
	// VerifyConnection can run before the last TLS 1.2 handshake flight.
	// Hold the socket until the full handshake AND authorization succeed.
	// net/http may detach its dial context. Keep the original attempt's
	// cancellation and deadline for both the pinned dial and the final gate.
	t.DialTLSContext = func(_ context.Context, network, addr string) (net.Conn, error) {
		dialCtx := ctx
		if b.model != nil {
			// One budget for DNS revalidation, TCP and TLS combined.
			var cancel context.CancelFunc
			dialCtx, cancel = context.WithTimeout(ctx, b.model.Connect)
			defer cancel()
		}
		raw, err := t.DialContext(dialCtx, network, addr)
		if err != nil {
			return nil, err
		}
		conn := tls.Client(raw, t.TLSClientConfig)
		handshake, cancel := context.WithTimeout(dialCtx, t.TLSHandshakeTimeout)
		err = conn.HandshakeContext(handshake)
		cancel()
		if err == nil {
			err = BeforeTransfer(ctx)
		}
		if err == nil && b.model != nil {
			err = conn.SetDeadline(time.Now().Add(b.model.FirstResponse))
			b.conn = conn
		}
		if err != nil {
			raw.Close()
			return nil, err
		}
		return conn, nil
	}
	return nil
}

// Each approved provider attempt gets a single-use transport. Reject 3xx
// before http.Client can interpret Location or forward credentials.
type boundTransport struct {
	model     *ModelTimeouts
	conn      net.Conn // One verified socket, published before RoundTrip returns a response.
	mcp       bool
	method    string
	endpoint  url.URL
	cloudKind string
	transport *http.Transport
	used      atomic.Bool
}

func (b *boundTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	reject := func() (*http.Response, error) {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, errDestination
	}
	if b.used.Swap(true) || req.URL == nil || *req.URL != b.endpoint ||
		(req.Host != "" && req.Host != b.endpoint.Host) || req.RequestURI != "" ||
		(req.Method != http.MethodPost && req.Method != http.MethodGet) ||
		len(req.Trailer) > 0 || len(req.TransferEncoding) > 0 {
		return reject()
	}
	if b.method != "" && req.Method != b.method || b.method == "" && b.cloudKind != "" && req.Method != http.MethodPost {
		return reject()
	}
	if b.model != nil && b.transport.DialTLSContext == nil {
		return reject()
	}
	for name := range req.Header {
		switch name {
		case "Accept", "Authorization", "Content-Type", "User-Agent":
		case "X-Api-Key":
			if b.mcp {
				return reject()
			}
		case "Mcp-Protocol-Version", "Mcp-Method", "Mcp-Name":
			if !b.mcp {
				return reject()
			}
		case "Anthropic-Version":
			if b.cloudKind != "anthropic" {
				return reject()
			}
		case "Api-Key":
			if b.cloudKind != "azure-openai" {
				return reject()
			}
		case "X-Goog-Api-Key":
			if b.cloudKind != "gemini" {
				return reject()
			}
		case "X-Amz-Date", "X-Amz-Security-Token", "X-Amz-Content-Sha256":
			if b.cloudKind != "bedrock" && b.cloudKind != "identity" {
				return reject()
			}
		case "Amz-Sdk-Invocation-Id", "Amz-Sdk-Request", "X-Amz-User-Agent", "Accept-Encoding":
			if b.cloudKind != "identity" {
				return reject()
			}
		default:
			return reject()
		}
	}
	resp, err := b.transport.RoundTrip(req)
	if err != nil {
		return nil, errDestination
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		resp.Body.Close()
		return nil, errDestination
	}
	if b.model != nil {
		resp.Body = &modelResponse{ReadCloser: resp.Body, conn: b.conn, idle: b.model.Idle}
	}
	return resp, nil
}

// Use the single-use socket's native deadline. No timer goroutine can outlive
// the response, and a partial frame counts as progress even before decoding.
type modelResponse struct {
	io.ReadCloser
	conn net.Conn
	idle time.Duration
}

func (r *modelResponse) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if n > 0 && err == nil {
		err = r.conn.SetReadDeadline(time.Now().Add(r.idle))
	}
	return n, err
}
