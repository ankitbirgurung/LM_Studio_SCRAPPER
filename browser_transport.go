package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	utls "github.com/refraction-networking/utls"
	"golang.org/x/net/http2"
)

var errNoH2ALPN = errors.New("server did not negotiate HTTP/2")

// clientHelloForProfile maps a named profile to one fixed Chrome ClientHello.
// No random values are mixed into the fingerprint.
func clientHelloForProfile(name string) utls.ClientHelloID {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "chrome-120":
		return utls.HelloChrome_120
	case "chrome-133", "chrome":
		return utls.HelloChrome_133
	default:
		return utls.HelloChrome_133
	}
}

// isPublicIP reports whether an address is safe for outbound requests.
func isPublicIP(ip net.IP) bool {
	if ip == nil || ip.IsUnspecified() || ip.IsLoopback() || ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() ||
		ip.IsInterfaceLocalMulticast() {
		return false
	}
	for _, cidr := range []string{
		"169.254.0.0/16", "100.64.0.0/10", "192.0.0.0/24", "198.18.0.0/15",
		"0.0.0.0/8", "::ffff:0:0/96", "64:ff9b:1::/48",
	} {
		if _, block, err := net.ParseCIDR(cidr); err == nil && block.Contains(ip) {
			return false
		}
	}
	return true
}

// resolveSafe resolves a host and validates every returned address. This binds
// the request to a vetted IP, preventing DNS rebinding between check and dial.
func resolveSafe(ctx context.Context, host string, allowLocal bool) ([]net.IP, error) {
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("resolve %s: %w", host, err)
	}
	var out []net.IP
	for _, ea := range ips {
		ip := ea.IP
		if ip.To4() != nil {
			ip = ip.To4()
		}
		if !allowLocal && !isPublicIP(ip) {
			continue
		}
		out = append(out, ip)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("host %q resolves only to disallowed addresses (SSRF protection)", host)
	}
	return out, nil
}

func splitHostPort(addr string) (string, string, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", "", err
	}
	if host == "" {
		return "", "", fmt.Errorf("empty host in %q", addr)
	}
	return host, port, nil
}

// dialPinned resolves and connects to a pre-validated IP, never re-resolving.
func dialPinned(ctx context.Context, addr string, profile BrowserProfile) (net.Conn, string, error) {
	host, port, err := splitHostPort(addr)
	if err != nil {
		return nil, "", err
	}
	ips, err := resolveSafe(ctx, host, profile.AllowLocal)
	if err != nil {
		return nil, "", err
	}
	d := &net.Dialer{Timeout: profile.Timeout, KeepAlive: 30 * time.Second}
	var lastErr error
	for _, ip := range ips {
		conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, host, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no address available for %s", host)
	}
	return nil, "", lastErr
}

func dialTLSWithALPN(ctx context.Context, addr string, profile BrowserProfile, protos []string, requireH2 bool, cache utls.ClientSessionCache) (net.Conn, error) {
	raw, host, err := dialPinned(ctx, addr, profile)
	if err != nil {
		return nil, err
	}
	roots := profile.RootCAs
	if roots == nil {
		roots, err = x509.SystemCertPool()
		if err != nil || roots == nil {
			roots = x509.NewCertPool()
		}
	}
	cfg := &utls.Config{
		ServerName:             host,
		InsecureSkipVerify:     false, // certificate verification is always on
		RootCAs:                roots,
		NextProtos:             protos,
		ClientSessionCache:     cache,
		SessionTicketsDisabled: false,
		MinVersion:             tls.VersionTLS12,
	}
	conn := utls.UClient(raw, cfg, clientHelloForProfile(profile.TLS))
	if err := conn.HandshakeContext(ctx); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("TLS handshake with %s failed: %w", host, err)
	}
	negotiated := conn.ConnectionState().NegotiatedProtocol
	if requireH2 && negotiated != "h2" {
		_ = conn.Close()
		return nil, fmt.Errorf("%w (got %q)", errNoH2ALPN, negotiated)
	}
	return conn, nil
}

// browserTransport routes HTTP/2 via an explicit http2.Transport (uTLS dial)
// and falls back to HTTP/1.1 when ALPN h2 is unavailable.
type browserTransport struct {
	h1 *http.Transport
	h2 *http2.Transport
}

func (t *browserTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme == "https" {
		resp, err := t.h2.RoundTrip(req)
		if err == nil {
			return resp, nil
		}
		if !errors.Is(err, errNoH2ALPN) {
			return nil, err
		}
		return t.h1.RoundTrip(req)
	}
	return t.h1.RoundTrip(req)
}

func (t *browserTransport) CloseIdleConnections() {
	t.h1.CloseIdleConnections()
	t.h2.CloseIdleConnections()
}

func buildTransport(profile BrowserProfile, baseHost string) http.RoundTripper {
	_ = baseHost
	sessionCache := utls.NewLRUClientSessionCache(64)
	h1 := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       45 * time.Second,
		TLSHandshakeTimeout:   profile.Timeout,
		ExpectContinueTimeout: time.Second,
	}
	h1.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, _, err := dialPinned(ctx, addr, profile)
		return c, err
	}
	h1.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return dialTLSWithALPN(ctx, addr, profile, []string{"http/1.1"}, false, sessionCache)
	}
	h2 := &http2.Transport{
		AllowHTTP: false,
		DialTLSContext: func(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
			return dialTLSWithALPN(ctx, addr, profile, []string{"h2"}, true, sessionCache)
		},
	}
	return &browserTransport{h1: h1, h2: h2}
}
