// Package egress is the outbound HTTP guard for provider calls. It enforces an
// allowlist of provider hostnames, refuses redirects, and (unless explicitly
// allowed for development) blocks loopback, private, link-local and metadata
// addresses after DNS resolution, so a mis-configured or compromised provider
// row cannot be used for SSRF.
package egress

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Guard builds HTTP clients bound to an allowlist.
type Guard struct {
	allowPrivate bool

	mu    sync.RWMutex
	hosts map[string]struct{}

	transport *http.Transport
	client    *http.Client
}

// New creates a Guard. headerTimeout bounds the wait for upstream response
// headers (streaming bodies may continue afterwards).
func New(allowPrivate bool, headerTimeout time.Duration) *Guard {
	g := &Guard{allowPrivate: allowPrivate, hosts: make(map[string]struct{})}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           g.dialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          200,
		MaxIdleConnsPerHost:   50,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: headerTimeout,
		ExpectContinueTimeout: time.Second,
	}
	g.transport = transport
	g.client = &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return g
}

// SetProxy routes provider calls through an outbound HTTP(S)/SOCKS5 proxy. It
// is meant for networks that cannot reach provider APIs directly (regional
// blocks, corporate egress gateways). The proxy is operator-configured; when
// it is set, target DNS resolution and IP checks happen at the proxy, so the
// DNS/IP pinning protection no longer applies, while the provider hostname
// allowlist, HTTPS requirement and redirect ban still do. Call it before the
// server starts serving requests.
func (g *Guard) SetProxy(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("egress: invalid proxy url %q", raw)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
	default:
		return fmt.Errorf("egress: proxy scheme %q is not supported", u.Scheme)
	}
	g.transport.Proxy = http.ProxyURL(u)
	g.transport.DialContext = (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	return nil
}

// Client returns the guarded HTTP client.
func (g *Guard) Client() *http.Client { return g.client }

// SetAllowedBaseURLs replaces the hostname allowlist from provider base URLs.
func (g *Guard) SetAllowedBaseURLs(baseURLs []string) error {
	hosts := make(map[string]struct{}, len(baseURLs))
	for _, raw := range baseURLs {
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" {
			return fmt.Errorf("egress: invalid provider base url %q", raw)
		}
		hosts[strings.ToLower(u.Hostname())] = struct{}{}
	}
	g.mu.Lock()
	g.hosts = hosts
	g.mu.Unlock()
	return nil
}

// CheckURL validates scheme and host against the allowlist.
func (g *Guard) CheckURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return errors.New("egress: invalid upstream url")
	}
	if u.Scheme != "https" && !(g.allowPrivate && u.Scheme == "http") {
		return fmt.Errorf("egress: scheme %q is not allowed", u.Scheme)
	}
	if u.User != nil {
		return errors.New("egress: credentials in upstream url are not allowed")
	}
	host := strings.ToLower(u.Hostname())
	g.mu.RLock()
	_, ok := g.hosts[host]
	g.mu.RUnlock()
	if !ok {
		return fmt.Errorf("egress: host %q is not in the provider allowlist", host)
	}
	return nil
}

// ValidateCustomBaseURL validates an administrator-supplied provider base URL
// and returns it normalized (no trailing slash) plus its lowercase hostname.
// Provider base URLs must use HTTPS; plain HTTP is accepted only when the guard
// runs in allow-private (development) mode. Embedded credentials, query
// strings and fragments are rejected. IP-level blocking of private, loopback
// and metadata ranges is still enforced by the transport dialer when requests
// are actually sent.
func (g *Guard) ValidateCustomBaseURL(raw string) (string, string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", errors.New("egress: base url is required")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return "", "", errors.New("egress: invalid base url")
	}
	if u.User != nil {
		return "", "", errors.New("egress: credentials in url are not allowed")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", "", errors.New("egress: query strings and fragments are not allowed in base url")
	}
	if u.Scheme != "https" && !(g.allowPrivate && u.Scheme == "http") {
		return "", "", errors.New("egress: provider base URL must use https")
	}
	host := strings.ToLower(u.Hostname())
	base := u.Scheme + "://" + strings.ToLower(u.Host) + strings.TrimRight(u.Path, "/")
	return base, host, nil
}

func (g *Guard) dialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}

	if ip, err := netip.ParseAddr(host); err == nil {
		if !g.ipAllowed(ip) {
			return nil, fmt.Errorf("egress: address %s is blocked", ip)
		}
		return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
	}

	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	for _, candidate := range ips {
		ip, ok := netip.AddrFromSlice(candidate.IP)
		if !ok {
			continue
		}
		ip = ip.Unmap()
		if !g.ipAllowed(ip) {
			continue
		}
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
	}
	return nil, fmt.Errorf("egress: no allowed address for host %q", host)
}

func (g *Guard) ipAllowed(ip netip.Addr) bool {
	if g.allowPrivate {
		return true
	}
	ip = ip.Unmap()
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() {
		return false
	}
	if ip.Is4() {
		b := ip.As4()
		switch {
		case b[0] == 0: // 0.0.0.0/8
			return false
		case b[0] == 100 && b[1] >= 64 && b[1] <= 127: // CGNAT 100.64.0.0/10
			return false
		case b[0] == 192 && b[1] == 0 && b[2] == 0: // 192.0.0.0/24
			return false
		case b[0] == 198 && (b[1] == 18 || b[1] == 19): // benchmarking 198.18.0.0/15
			return false
		}
		return true
	}
	// IPv6 transition ranges that can embed an IPv4 address.
	if ip.Is6() {
		b := ip.As16()
		// 64:ff9b::/96 NAT64
		if b[0] == 0x00 && b[1] == 0x64 && b[2] == 0xff && b[3] == 0x9b {
			return false
		}
		// 2002::/16 6to4
		if b[0] == 0x20 && b[1] == 0x02 {
			return false
		}
	}
	return true
}
