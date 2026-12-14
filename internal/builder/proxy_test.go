package builder

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"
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

// TestEgressProxyConnectTunnelsAllowlisted：curl 经代理访问 https 白名单源的
// 标准形态（CONNECT 隧道），隧道建立后双向透传并拿到上游 200 正文。
func TestEgressProxyConnectTunnelsAllowlisted(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer upstream.Close()
	p := testProxy(t, 1024)
	proxy := httptest.NewServer(p)
	defer proxy.Close()

	conn, err := net.Dial("tcp", strings.TrimPrefix(proxy.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	target := strings.TrimPrefix(upstream.URL, "http://")
	_, _ = fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	br := bufio.NewReader(conn)
	status, err := br.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(status, "200") {
		t.Fatalf("CONNECT status = %q, want 200", status)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if line == "\r\n" {
			break
		}
	}
	_, _ = conn.Write([]byte("GET /t HTTP/1.0\r\n\r\n"))
	body, err := io.ReadAll(br)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "ok") {
		t.Fatalf("tunneled GET body = %q, want ok", body)
	}
}

// TestEgressProxyConnectRejectsNonAllowlisted：非白名单主机的 CONNECT 在拨号前
// 即被拒（403），隧道未建立。
func TestEgressProxyConnectRejectsNonAllowlisted(t *testing.T) {
	p := testProxy(t, 1024)
	proxy := httptest.NewServer(p)
	defer proxy.Close()
	conn, err := net.Dial("tcp", strings.TrimPrefix(proxy.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = conn.Write([]byte("CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n"))
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	// 代理拒绝后可能保持连接不关，不能依赖 EOF：读到超时为止，保留已读字节。
	body, err := io.ReadAll(conn)
	if err != nil {
		var ne net.Error
		if !errors.As(err, &ne) || !ne.Timeout() {
			t.Fatal(err)
		}
	}
	if !strings.Contains(string(body), "403") || !strings.Contains(string(body), "ERR_EGRESS_DENIED") {
		t.Fatalf("non-allowlisted CONNECT response = %q, want 403 ERR_EGRESS_DENIED", body)
	}
}

// TestEgressProxyConnectBlocksPrivateDial：白名单主机解析/直连到私网或链路本地
// 时由受控 Transport 的拨号层拦截（云元数据/私网拒绝，防 DNS 重绑定）。
func TestEgressProxyConnectBlocksPrivateDial(t *testing.T) {
	transport := RestrictedTransport()
	p, err := NewEgressProxy(EgressProxyConfig{
		AllowedHosts: []string{"169.254.169.254"}, MaxResponseBytes: 1024, Transport: transport,
	})
	if err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(p)
	defer proxy.Close()
	conn, err := net.Dial("tcp", strings.TrimPrefix(proxy.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = conn.Write([]byte("CONNECT 169.254.169.254:443 HTTP/1.1\r\nHost: 169.254.169.254:443\r\n\r\n"))
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(conn)
	if err != nil {
		var ne net.Error
		if !errors.As(err, &ne) || !ne.Timeout() {
			t.Fatal(err)
		}
	}
	if !strings.Contains(string(body), "502") || !strings.Contains(string(body), "ERR_EGRESS_UPSTREAM") {
		t.Fatalf("private-dial CONNECT response = %q, want 502 ERR_EGRESS_UPSTREAM", body)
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

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

type readFunc func([]byte) (int, error)

func (fn readFunc) Read(p []byte) (int, error) { return fn(p) }

func TestEgressProxyStreamsKnownLength(t *testing.T) {
	rec := httptest.NewRecorder()
	body := io.MultiReader(strings.NewReader("abc"), readFunc(func(p []byte) (int, error) {
		if rec.Body.String() != "abc" {
			t.Fatal("first chunk was buffered until the second read")
		}
		return copy(p, "def"), io.EOF
	}))
	proxy, err := NewEgressProxy(EgressProxyConfig{
		AllowedHosts: []string{"mirror.example"}, MaxResponseBytes: 6,
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusPartialContent, ContentLength: 6,
				Header: http.Header{"Etag": {"fixture"}}, Body: io.NopCloser(body),
			}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	proxy.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "https://mirror.example/blob", nil))
	if rec.Code != http.StatusPartialContent || rec.Header().Get("Content-Length") != "6" ||
		rec.Header().Get("Etag") != "fixture" || rec.Body.String() != "abcdef" {
		t.Fatalf("streamed response = %d %v %q", rec.Code, rec.Header(), rec.Body.String())
	}
}

func TestEgressProxyUnknownLengthLimit(t *testing.T) {
	proxy, err := NewEgressProxy(EgressProxyConfig{
		AllowedHosts: []string{"mirror.example"}, MaxResponseBytes: 4,
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			upstream := httptest.NewRecorder()
			upstream.Header().Set("Etag", "fixture")
			upstream.Flush()
			_, _ = upstream.WriteString("12345")
			return upstream.Result(), nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	proxy.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "https://mirror.example/blob", nil))
	if rec.Code != http.StatusBadGateway || rec.Body.String() != "ERR_EGRESS_TOO_LARGE\n" || rec.Header().Get("Etag") != "" {
		t.Fatalf("oversize response = %d %v %q", rec.Code, rec.Header(), rec.Body.String())
	}
}

func TestEgressProxyTimeout(t *testing.T) {
	for _, d := range []time.Duration{0, -time.Second, 25 * time.Millisecond} {
		proxy, err := NewEgressProxy(EgressProxyConfig{
			AllowedHosts: []string{"mirror.example"}, MaxResponseBytes: 1024, Timeout: d,
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				<-r.Context().Done()
				return nil, r.Context().Err()
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		if d <= 0 {
			if proxy.client.Timeout != 30*time.Second {
				t.Fatalf("default timeout = %s", proxy.client.Timeout)
			}
			continue
		}
		if proxy.client.Timeout != d {
			t.Fatalf("timeout = %s, want %s", proxy.client.Timeout, d)
		}
		rec := httptest.NewRecorder()
		proxy.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "https://mirror.example/slow", nil))
		if rec.Code != http.StatusBadGateway || rec.Body.String() != "ERR_EGRESS_UPSTREAM\n" {
			t.Fatalf("timeout response = %d %q", rec.Code, rec.Body.String())
		}
	}
}
