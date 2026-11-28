package builder

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
)

func testProxy(t *testing.T, max int64) *EgressProxy {
	t.Helper()
	transport := RestrictedTransport()
	transport.DialContext = (&net.Dialer{}).DialContext
	p, err := NewEgressProxy(EgressProxyConfig{
		AllowedHosts: []string{"127.0.0.1"}, MaxResponseBytes: max,
		AllowHTTP: true, Transport: transport,
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestEgressProxyAllowlistAndHeaderBoundary(t *testing.T) {
	var upstream *httptest.Server
	upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/pkg" || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Errorf("unexpected upstream request: %s auth=%q cookie=%q", r.URL.Path,
				r.Header.Get("Authorization"), r.Header.Get("Cookie"))
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("ok"))
	}))
	defer upstream.Close()
	p := testProxy(t, 1024)
	req := httptest.NewRequest(http.MethodGet, upstream.URL+"/pkg", nil)
	req.Header.Set("Authorization", "Bearer fixture-secret")
	req.Header.Set("Cookie", "session=fixture-secret")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Body.String() != "ok" {
		t.Fatalf("allowlisted GET failed: code=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestEgressProxyRejectsMethodHostAndPlainHTTP(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
	}))
	defer upstream.Close()
	p := testProxy(t, 1024)
	for name, req := range map[string]*http.Request{
		"method": httptest.NewRequest(http.MethodPost, upstream.URL, nil),
		"host":   httptest.NewRequest(http.MethodGet, "https://example.com/pkg", nil),
	} {
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		if rec.Code == 200 {
			t.Fatalf("%s was not rejected", name)
		}
	}
	p.http = false
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, upstream.URL, nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("plain HTTP must be rejected without explicit test mode: %d", rec.Code)
	}
	if calls.Load() != 0 {
		t.Fatalf("rejected requests reached upstream %d times", calls.Load())
	}
}

func TestEgressProxyFollowsOnlyAllowlistedRedirects(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/final":
			_, _ = w.Write([]byte("ok"))
		case "/evil":
			w.Header().Set("Location", "https://example.com/secret")
			w.WriteHeader(http.StatusTemporaryRedirect)
		default:
			http.Redirect(w, r, "/final", http.StatusFound)
		}
	}))
	defer upstream.Close()
	p := testProxy(t, 1024)
	p.followRedirects = true
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, upstream.URL+"/redirect", nil))
	if rec.Code != 200 || rec.Body.String() != "ok" {
		t.Fatalf("allowlisted redirect failed: %d %q", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, upstream.URL+"/evil", nil))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("cross-host redirect was allowed: %d", rec.Code)
	}
}

func TestEgressProxyRejectsRedirectWithoutFollowing(t *testing.T) {
	var finalCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/final" {
			finalCalls.Add(1)
			return
		}
		http.Redirect(w, r, "/final", http.StatusFound)
	}))
	defer upstream.Close()
	p := testProxy(t, 1024)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, upstream.URL+"/redirect", nil))
	if rec.Code != http.StatusBadGateway || finalCalls.Load() != 0 {
		t.Fatalf("redirect was followed or misclassified: code=%d final=%d", rec.Code, finalCalls.Load())
	}
}

func TestEgressProxyHeadPreservesContentLength(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "5")
	}))
	defer upstream.Close()
	p := testProxy(t, 1024)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, upstream.URL, nil))
	if rec.Code != 200 || rec.Header().Get("Content-Length") != "5" || rec.Body.Len() != 0 {
		t.Fatalf("HEAD metadata mismatch: code=%d length=%q body=%q",
			rec.Code, rec.Header().Get("Content-Length"), rec.Body.String())
	}
}

func TestEgressProxyResponseHeaderLimit(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Oversize", strings.Repeat("a", 128<<10))
	}))
	defer upstream.Close()
	p := testProxy(t, 1024)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, upstream.URL, nil))
	if rec.Code != http.StatusBadGateway || rec.Body.String() != "ERR_EGRESS_UPSTREAM\n" {
		t.Fatalf("oversize response headers not rejected: code=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestEgressProxyResponseLimit(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("12345"))
	}))
	defer upstream.Close()
	p := testProxy(t, 4)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, upstream.URL, nil))
	if rec.Code != http.StatusBadGateway || rec.Body.String() != "ERR_EGRESS_TOO_LARGE\n" {
		t.Fatalf("oversize response not rejected: code=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestDeniedIPBoundaries(t *testing.T) {
	for _, tc := range []struct {
		ip     string
		denied bool
	}{
		{"0.0.0.0", true}, {"127.0.0.1", true}, {"169.254.169.254", true}, {"100.64.1.2", true},
		{"::", true}, {"::1", true}, {"::1%lo", true}, {"fe80::1%eth0", true},
		{"fc00::1%eth0", true}, {"::ffff:0.0.0.0", true}, {"::ffff:127.0.0.1", true},
		{"8.8.8.8", false}, {"2606:4700:4700::1111", false},
	} {
		if got := DeniedIP(netip.MustParseAddr(tc.ip)); got != tc.denied {
			t.Errorf("DeniedIP(%s)=%v, want %v", tc.ip, got, tc.denied)
		}
	}
}
