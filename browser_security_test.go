package main

import (
	"crypto/x509"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSSRFBlockedByDefault(t *testing.T) {
	opts := DefaultPageRenderOptions()
	_, _, _, err := RenderPage("http://127.0.0.1:9/", opts)
	if err == nil {
		t.Fatal("expected SSRF protection to block loopback")
	}
	if !strings.Contains(err.Error(), "disallowed") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestTLSProfileCertificateVerificationAndHTTP2(t *testing.T) {
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html><head><title>tls</title></head><body><p>ok</p></body></html>"))
	}))
	s.EnableHTTP2 = true
	s.StartTLS()
	defer s.Close()

	pool := x509.NewCertPool()
	pool.AddCert(s.Certificate())
	p := DefaultBrowserProfile()
	p.AllowLocal = true
	p.RootCAs = pool

	sess, err := newBrowserSession(p)
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	body, status, _, err := sess.get(s.URL, "")
	if err != nil {
		t.Fatalf("TLS request failed: %v", err)
	}
	if status != http.StatusOK || !strings.Contains(string(body), "<p>ok</p>") {
		t.Fatalf("unexpected response: %d %s", status, body)
	}
	if sess.lastProto != "HTTP/2.0" {
		t.Fatalf("expected ALPN/HTTP2, got %s", sess.lastProto)
	}
}

func TestJSBrowserDescriptors(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<!doctype html><html><head><title>js</title></head><body><script>
document.addEventListener('DOMContentLoaded', function(){
  var d = Object.getOwnPropertyDescriptor(navigator, 'userAgent');
  var w = Object.getOwnPropertyDescriptor(window, 'innerWidth');
  document.title = [typeof d.get, typeof w.get, navigator.platform, window.innerWidth, screen.colorDepth].join('|');
});
</script></body></html>`))
	}))
	defer s.Close()
	opts := DefaultPageRenderOptions()
	opts.Mode = "true"
	opts.Profile.AllowLocal = true
	body, _, _, err := RenderPage(s.URL, opts)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	want := fmt.Sprintf("function|function|%s|%d|%d", opts.Profile.Platform, opts.Profile.ScreenWidth, opts.Profile.ColorDepth)
	if !strings.Contains(body, want) {
		t.Fatalf("browser descriptor mismatch; want %q in %s", want, body)
	}
}
