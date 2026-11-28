package main

import (
	"context"
	"crypto/x509"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"time"
)

// BrowserProfile is a single, internally consistent browser compatibility
// profile. Values are chosen once and reused by TLS, HTTP, and JavaScript so
// the client does not advertise contradictory signals.
type BrowserProfile struct {
	Name     string
	TLS      string // Chrome profile name for uTLS
	Brand    string
	Version  string
	Mobile   bool
	Platform string // navigator.platform + Sec-CH-UA-Platform

	UserAgent      string
	AcceptLanguage string
	Language       string

	ScreenWidth         int
	ScreenHeight        int
	ColorDepth          int
	DevicePixelRatio    int
	HardwareConcurrency int

	Timeout          time.Duration
	MaxResponseBytes int64
	MaxRedirects     int
	MaxScripts       int
	MaxScriptBytes   int64
	MaxTimers        int
	MaxJS            time.Duration

	Headers    map[string]string // extra headers; sensitive ones are same-origin only
	RootCAs    *x509.CertPool    // nil = system roots
	AllowLocal bool              // for local fixture tests only
}

// DefaultBrowserProfile describes Chrome 120 on Win32. It is deliberately
// conservative and consistent with the static userAgent used by the MCP.
func DefaultBrowserProfile() BrowserProfile {
	return BrowserProfile{
		Name:                "chrome-120",
		TLS:                 "chrome-120",
		Brand:               "Chromium",
		Version:             "120",
		Mobile:              false,
		Platform:            "Win32",
		UserAgent:           userAgent,
		AcceptLanguage:      "en-US,en;q=0.9",
		Language:            "en-US",
		ScreenWidth:         1366,
		ScreenHeight:        768,
		ColorDepth:          24,
		DevicePixelRatio:    1,
		HardwareConcurrency: 8,
		Timeout:             20 * time.Second,
		MaxResponseBytes:    8 * 1024 * 1024,
		MaxRedirects:        5,
		MaxScripts:          40,
		MaxScriptBytes:      2 * 1024 * 1024,
		MaxTimers:           200,
		MaxJS:               3 * time.Second,
		Headers:             map[string]string{},
	}
}

func resolveReference(base, ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" || strings.HasPrefix(ref, "#") || strings.HasPrefix(ref, "data:") || strings.HasPrefix(ref, "javascript:") {
		return ref
	}
	b, err := url.Parse(base)
	if err != nil || base == "" {
		return ref
	}
	r, err := url.Parse(ref)
	if err != nil {
		return ref
	}
	return b.ResolveReference(r).String()
}

// BrowserSession carries cookies, TLS session cache, headers, and storage for
// one page and its subresources.
type BrowserSession struct {
	client    *http.Client
	transport http.RoundTripper
	base      *string
	baseHost  string
	profile   BrowserProfile
	sensitive map[string]string
	storage   map[string]map[string]string
	lastProto string
	log       []string
}

func newBrowserSession(profile BrowserProfile) (*BrowserSession, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, fmt.Errorf("cookie jar: %w", err)
	}
	s := &BrowserSession{
		profile:   profile,
		sensitive: map[string]string{},
		storage: map[string]map[string]string{
			"local":   {},
			"session": {},
		},
	}
	for k, v := range profile.Headers {
		lk := strings.ToLower(k)
		if lk == "authorization" || lk == "proxy-authorization" || lk == "cookie" ||
			strings.HasPrefix(lk, "x-api") || strings.HasPrefix(lk, "x-auth") {
			s.sensitive[lk] = v
		}
	}
	s.transport = buildTransport(profile, "")
	s.client = &http.Client{
		Jar:       jar,
		Transport: s.transport,
		Timeout:   profile.Timeout,
	}
	s.client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= profile.MaxRedirects {
			return fmt.Errorf("too many redirects (%d)", profile.MaxRedirects)
		}
		host := req.URL.Hostname()
		if host == "" {
			return fmt.Errorf("redirect to empty host")
		}
		if _, err := resolveSafe(req.Context(), host, profile.AllowLocal); err != nil {
			return err
		}
		return nil
	}
	return s, nil
}

func (s *BrowserSession) setBase(rawURL string) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return
	}
	v := u.String()
	s.base = &v
	s.baseHost = strings.ToLower(u.Hostname())
}

func (s *BrowserSession) resolve(ref string) string {
	base := ""
	if s.base != nil {
		base = *s.base
	}
	return resolveReference(base, ref)
}

func (s *BrowserSession) sameOrigin(rawURL string) bool {
	if s.baseHost == "" {
		return true
	}
	u, err := url.Parse(s.resolve(rawURL))
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Hostname(), s.baseHost)
}

// clientHints returns UA-CH values derived from the profile, not random data.
func (s *BrowserSession) clientHints() string {
	p := s.profile
	return fmt.Sprintf(`"%s";v="%s", "Google Chrome";v="%s", "Not?A_Brand";v="8"`, p.Brand, p.Version, p.Version)
}

func (s *BrowserSession) request(method, rawURL string, body io.Reader, headers map[string]string, referer string, document bool) ([]byte, int, string, error) {
	if rawURL == "" {
		return nil, 0, "", fmt.Errorf("empty URL")
	}
	if s.base == nil {
		s.setBase(rawURL)
	}
	u := s.resolve(rawURL)
	host := ""
	if parsed, err := url.Parse(u); err == nil {
		host = parsed.Hostname()
	}
	if host == "" {
		return nil, 0, u, fmt.Errorf("invalid URL %q", u)
	}
	if !s.profile.AllowLocal {
		if _, err := resolveSafe(context.Background(), host, false); err != nil {
			return nil, 0, u, err
		}
	}
	req, err := http.NewRequest(method, u, body)
	if err != nil {
		return nil, 0, u, err
	}
	p := s.profile
	req.Header.Set("User-Agent", p.UserAgent)
	req.Header.Set("Accept-Language", p.AcceptLanguage)
	req.Header.Set("Sec-CH-UA", s.clientHints())
	req.Header.Set("Sec-CH-UA-Mobile", boolString(p.Mobile))
	req.Header.Set("Sec-CH-UA-Platform", quote(p.Platform))
	req.Header.Set("Upgrade-Insecure-Requests", "1")
	if document {
		req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,*/*;q=0.8")
		req.Header.Set("Sec-Fetch-Dest", "document")
		req.Header.Set("Sec-Fetch-Mode", "navigate")
		req.Header.Set("Sec-Fetch-Site", "none")
	} else {
		req.Header.Set("Accept", "*/*")
		req.Header.Set("Sec-Fetch-Dest", "empty")
		req.Header.Set("Sec-Fetch-Mode", "cors")
		req.Header.Set("Sec-Fetch-Site", secFetchSite(host, s.baseHost))
	}
	if referer != "" {
		req.Header.Set("Referer", referer)
	}
	for k, v := range p.Headers {
		req.Header.Set(k, v)
	}
	for k, v := range s.sensitive {
		if s.sameOrigin(u) {
			req.Header.Set(k, v)
		}
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, 0, u, err
	}
	defer resp.Body.Close()
	s.lastProto = resp.Proto
	data, err := io.ReadAll(io.LimitReader(resp.Body, p.MaxResponseBytes))
	if err != nil {
		return nil, resp.StatusCode, u, err
	}
	if int64(len(data)) >= p.MaxResponseBytes {
		return nil, resp.StatusCode, u, fmt.Errorf("response exceeded %d byte limit", p.MaxResponseBytes)
	}
	return data, resp.StatusCode, resp.Request.URL.String(), nil
}

func (s *BrowserSession) get(rawURL, referer string) ([]byte, int, string, error) {
	return s.request(http.MethodGet, rawURL, nil, nil, referer, true)
}

func (s *BrowserSession) resource(rawURL, referer string) ([]byte, int, string, error) {
	return s.request(http.MethodGet, rawURL, nil, nil, referer, false)
}

func boolString(b bool) string {
	if b {
		return "?1"
	}
	return "?0"
}

func quote(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
}

// secFetchSite mirrors Chrome's basic same-origin/same-site/cross-site logic
// using a small registrable-domain approximation (no PSL dependency).
func secFetchSite(host, baseHost string) string {
	if baseHost == "" || host == "" {
		return "none"
	}
	if strings.EqualFold(host, baseHost) {
		return "same-origin"
	}
	registrable := baseHost
	parts := strings.Split(baseHost, ".")
	if len(parts) >= 2 {
		registrable = strings.Join(parts[len(parts)-2:], ".")
	}
	if strings.EqualFold(host, registrable) || strings.HasSuffix(strings.ToLower(host), "."+strings.ToLower(registrable)) {
		return "same-site"
	}
	return "cross-site"
}
