package k8s

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"k8s.io/client-go/rest"
)

// PrivateEndpoints is immutable after startup. Unlike outbound webhooks or
// monitoring destinations, only Kubernetes connections may use this policy.
type PrivateEndpoints struct {
	rules map[string]privateEndpoint
}

type privateEndpoint struct {
	authority string
	ca        [sha256.Size]byte
	cidrs     []netip.Prefix
}

func ParsePrivateEndpoints(raw string) (*PrivateEndpoints, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var entries []struct {
		URL   string   `json:"url"`
		CA    string   `json:"caSHA256"`
		CIDRs []string `json:"cidrs"`
	}
	d := json.NewDecoder(strings.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&entries) != nil || entries == nil || d.Decode(new(any)) != io.EOF {
		return nil, errors.New("privateEndpoints must be a JSON array of endpoint policies")
	}
	p := &PrivateEndpoints{rules: make(map[string]privateEndpoint)}
	for i, e := range entries {
		u, err := url.Parse(e.URL)
		if err != nil || !plainHTTPSOrigin(u) || u.Port() == "" {
			return nil, fmt.Errorf("privateEndpoints[%d] requires an HTTPS origin with explicit port", i)
		}
		authority := strings.ToLower(u.Host)
		port, err := strconv.ParseUint(u.Port(), 10, 16)
		if err != nil || port == 0 || strconv.FormatUint(port, 10) != u.Port() {
			return nil, fmt.Errorf("privateEndpoints[%d] invalid port", i)
		}
		if _, ok := p.rules[authority]; ok {
			return nil, fmt.Errorf("privateEndpoints[%d] duplicate authority", i)
		}
		hash, err := hex.DecodeString(e.CA)
		if err != nil || len(hash) != sha256.Size || e.CA != strings.ToLower(e.CA) || len(e.CIDRs) == 0 {
			return nil, fmt.Errorf("privateEndpoints[%d] requires lowercase caSHA256 and private cidrs", i)
		}
		rule := privateEndpoint{authority: authority, ca: [sha256.Size]byte(hash)}
		for _, rawPrefix := range e.CIDRs {
			prefix, err := netip.ParsePrefix(rawPrefix)
			if err != nil || prefix.Masked() != prefix || !prefix.Addr().IsPrivate() || prefix.Addr().Is4In6() || !containedInPrivateBlock(prefix) {
				return nil, fmt.Errorf("privateEndpoints[%d] requires canonical RFC1918 or ULA CIDRs", i)
			}
			rule.cidrs = append(rule.cidrs, prefix)
		}
		p.rules[authority] = rule
	}
	return p, nil
}

func containedInPrivateBlock(prefix netip.Prefix) bool {
	for _, raw := range []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "fc00::/7"} {
		b := netip.MustParsePrefix(raw)
		if b.Bits() <= prefix.Bits() && b.Contains(prefix.Addr()) {
			return true
		}
	}
	return false
}

func plainHTTPSOrigin(u *url.URL) bool {
	return u.Scheme == "https" && u.User == nil && u.Hostname() != "" && !strings.Contains(u.Hostname(), "%") && (u.EscapedPath() == "" || u.EscapedPath() == "/") && u.RawQuery == "" && !u.ForceQuery && u.Fragment == ""
}

func (p privateEndpoint) check(ip net.IP) error {
	if err := checkIPAlwaysBad(ip); err != nil {
		return err
	}
	addr, ok := netip.AddrFromSlice(ip)
	if ok {
		for _, prefix := range p.cidrs {
			if prefix.Contains(addr.Unmap()) {
				return nil
			}
		}
	}
	return errors.New("IP outside approved cluster address ranges")
}

func (p privateEndpoint) dial(ctx context.Context, network, address string) (net.Conn, error) {
	if !strings.EqualFold(address, p.authority) {
		return nil, errors.New("cluster authority changed during dial")
	}
	return dialContextWith(ctx, network, address, p.check)
}

func (p privateEndpoint) checkResolved(ips []net.IPAddr) error {
	if len(ips) == 0 {
		return errors.New("no addresses for private endpoint")
	}
	for _, ip := range ips {
		if err := p.check(ip.IP); err != nil {
			return err
		}
	}
	return nil
}

// Both validation and dialing must use the same rule. Resolve again on
// every connection and pin the actual connection to a checked IP.
func (p *PrivateEndpoints) remoteConfig(ctx context.Context, raw, token string, ca []byte, insecure bool) (*rest.Config, error) {
	ctx, cancel := context.WithTimeout(ctx, validateURLLookupTimeout)
	defer cancel()
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Hostname() == "" {
		return nil, errors.New("invalid API URL")
	}
	cfg := NewRemoteRESTConfig(raw, token, ca)
	if p != nil {
		authority := strings.ToLower(u.Host)
		if u.Port() == "" {
			authority = net.JoinHostPort(strings.ToLower(u.Hostname()), "443")
		}
		if rule, found := p.rules[authority]; found {
			if !plainHTTPSOrigin(u) || insecure || len(ca) == 0 || sha256.Sum256(ca) != rule.ca {
				return nil, errors.New("private endpoint requires matching HTTPS origin and pinned CA")
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, u.Hostname())
			if err != nil {
				return nil, errors.New("cannot resolve private endpoint")
			}
			if err := rule.checkResolved(ips); err != nil {
				return nil, err
			}
			cfg.Dial = rule.dial
			return cfg, nil
		}
	}
	if err := ValidateRemoteURLContext(ctx, raw); err != nil {
		return nil, err
	}
	return cfg, nil
}

// SetPrivateEndpoints must be called at startup before exposing clients.
func (cr *ClusterRouter) SetPrivateEndpoints(p *PrivateEndpoints)     { cr.privateEndpoints = p }
func (p *ClusterProber) SetPrivateEndpoints(policy *PrivateEndpoints) { p.privateEndpoints = policy }

// RegistrationConfig provides the same endpoint preflight and transport
// as probes and routed requests, including strict defaults in local-only tests.
func (cr *ClusterRouter) RegistrationConfig(ctx context.Context, raw, token string, ca []byte, insecure bool) (*rest.Config, error) {
	var p *PrivateEndpoints
	if cr != nil {
		p = cr.privateEndpoints
	}
	return p.remoteConfig(ctx, raw, token, ca, insecure)
}
