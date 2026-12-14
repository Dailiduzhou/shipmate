package builder

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// EgressProxyConfig 是受信调度方给定的预下载出口边界。
type EgressProxyConfig struct {
	AllowedHosts     []string
	MaxResponseBytes int64
	Timeout          time.Duration
	// AllowHTTP 仅供本地无秘密回环测试；生产预下载使用 HTTPS。
	AllowHTTP bool
	// ForwardAuthorization 仅用于受信 Registry 流程生成的 Bearer token。
	ForwardAuthorization bool
	// FollowRedirects 仅允许跳转到 AllowedHosts 中的 HTTPS 主机，默认关闭。
	FollowRedirects bool
	// Transport 可由离线测试替换；生产为空时使用 RestrictedTransport。
	Transport http.RoundTripper
}

// EgressProxy 是独立预下载阶段的受限正向代理。
type EgressProxy struct {
	allowed         map[string]struct{}
	max             int64
	http            bool
	forwardAuth     bool
	followRedirects bool
	client          *http.Client
}

func NewEgressProxy(cfg EgressProxyConfig) (*EgressProxy, error) {
	if cfg.MaxResponseBytes <= 0 {
		return nil, fmt.Errorf("%w: MaxResponseBytes must be positive", ErrInvalidSpec)
	}
	if len(cfg.AllowedHosts) == 0 {
		return nil, fmt.Errorf("%w: AllowedHosts is required", ErrInvalidSpec)
	}
	allowed := make(map[string]struct{}, len(cfg.AllowedHosts))
	for _, host := range cfg.AllowedHosts {
		host = strings.ToLower(strings.TrimSpace(host))
		if host == "" || strings.ContainsAny(host, "/:@") {
			return nil, fmt.Errorf("%w: invalid allowed host %q", ErrInvalidSpec, host)
		}
		allowed[host] = struct{}{}
	}
	transport := cfg.Transport
	if transport == nil {
		transport = RestrictedTransport()
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 30 * time.Second
	}
	proxy := &EgressProxy{
		allowed:         allowed,
		max:             cfg.MaxResponseBytes,
		http:            cfg.AllowHTTP,
		forwardAuth:     cfg.ForwardAuthorization,
		followRedirects: cfg.FollowRedirects,
	}
	proxy.client = &http.Client{
		Transport: transport,
		Timeout:   cfg.Timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if !proxy.followRedirects {
				return http.ErrUseLastResponse
			}
			if len(via) > 3 || req.URL.User != nil {
				return fmt.Errorf("redirect limit or userinfo rejected")
			}
			if _, ok := proxy.allowed[strings.ToLower(req.URL.Hostname())]; !ok {
				return fmt.Errorf("redirect host is not allowlisted")
			}
			if req.URL.Scheme != "https" && !proxy.http {
				return fmt.Errorf("redirect scheme is not HTTPS")
			}
			return nil
		},
	}
	return proxy, nil
}

func (p *EgressProxy) ForwardAuthorizationEnabled() bool { return p.forwardAuth }
func (p *EgressProxy) FollowRedirectsEnabled() bool      { return p.followRedirects }

func (p *EgressProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// CONNECT 仅用于沙箱 shell 经代理访问白名单 HTTPS 源的标准形态
	// （curl 对 https:// 目标走 CONNECT 隧道）；宿主侧完成白名单校验与拨号
	// （DenyDialControl 仍阻断私网/回环/链路本地/云元数据），沙箱内无 DNS。
	if r.Method == http.MethodConnect {
		p.serveConnect(w, r)
		return
	}
	if err := p.serveRequest(w, r); err != nil {
		// 响应头已发送，断开连接以标记传输中断。
		panic(http.ErrAbortHandler)
	}
}

func (p *EgressProxy) serveRequest(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "ERR_EGRESS_METHOD", http.StatusMethodNotAllowed)
		return nil
	}
	if _, ok := p.allowed[strings.ToLower(r.URL.Hostname())]; !ok {
		http.Error(w, "ERR_EGRESS_DENIED", http.StatusForbidden)
		return nil
	}
	if r.URL.User != nil || (r.URL.Scheme != "https" && !(p.http && r.URL.Scheme == "http")) {
		http.Error(w, "ERR_EGRESS_DENIED", http.StatusForbidden)
		return nil
	}
	out, err := http.NewRequestWithContext(r.Context(), r.Method, r.URL.String(), nil)
	if err != nil {
		http.Error(w, "ERR_EGRESS_UPSTREAM", http.StatusBadGateway)
		return nil
	}
	out.Header.Set("User-Agent", "shipmate-predownloader/1.0")
	if p.forwardAuth {
		out.Header.Set("Authorization", r.Header.Get("Authorization"))
	}
	resp, err := p.client.Do(out)
	if err != nil {
		http.Error(w, "ERR_EGRESS_UPSTREAM", http.StatusBadGateway)
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		http.Error(w, "ERR_EGRESS_REDIRECT", http.StatusBadGateway)
		return nil
	}
	if resp.ContentLength > p.max {
		http.Error(w, "ERR_EGRESS_TOO_LARGE", http.StatusBadGateway)
		return nil
	}
	if r.Method == http.MethodHead {
		copyEndToEndHeaders(w.Header(), resp.Header)
		w.WriteHeader(resp.StatusCode)
		return nil
	}
	if resp.ContentLength >= 0 {
		copyEndToEndHeaders(w.Header(), resp.Header)
		w.Header().Set("Content-Length", fmt.Sprint(resp.ContentLength))
		w.WriteHeader(resp.StatusCode)
		n, err := io.Copy(w, io.LimitReader(resp.Body, resp.ContentLength))
		if err == nil && n != resp.ContentLength {
			return io.ErrUnexpectedEOF
		}
		return err
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, p.max+1))
	if err != nil {
		http.Error(w, "ERR_EGRESS_UPSTREAM", http.StatusBadGateway)
		return nil
	}
	if int64(len(body)) > p.max {
		http.Error(w, "ERR_EGRESS_TOO_LARGE", http.StatusBadGateway)
		return nil
	}
	copyEndToEndHeaders(w.Header(), resp.Header)
	w.Header().Set("Content-Length", fmt.Sprint(len(body)))
	w.WriteHeader(resp.StatusCode)
	_, err = w.Write(body)
	return err
}

// serveConnect 实现白名单 CONNECT 隧道：仅允许目标主机名在 allowlist 内、
// 无 userinfo 且端口明确的请求；上游拨号必须携带端口，因此非 443 端口也会
// 被显式要求（由请求 authority 给出）。隧道字节流双向透传，不解析内容。
func (p *EgressProxy) serveConnect(w http.ResponseWriter, r *http.Request) {
	authority := r.URL.Host
	if authority == "" {
		authority = r.Host
	}
	host, port, err := net.SplitHostPort(authority)
	if err != nil || host == "" || port == "" || r.URL.User != nil {
		http.Error(w, "ERR_EGRESS_DENIED", http.StatusForbidden)
		return
	}
	if _, ok := p.allowed[strings.ToLower(host)]; !ok {
		http.Error(w, "ERR_EGRESS_DENIED", http.StatusForbidden)
		return
	}
	transport, ok := p.client.Transport.(*http.Transport)
	if !ok {
		http.Error(w, "ERR_EGRESS_UPSTREAM", http.StatusBadGateway)
		return
	}
	upstream, err := transport.DialContext(r.Context(), "tcp", net.JoinHostPort(host, port))
	if err != nil {
		http.Error(w, "ERR_EGRESS_UPSTREAM", http.StatusBadGateway)
		return
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		_ = upstream.Close()
		http.Error(w, "ERR_EGRESS_UPSTREAM", http.StatusInternalServerError)
		return
	}
	client, _, err := hijacker.Hijack()
	if err != nil {
		_ = upstream.Close()
		http.Error(w, "ERR_EGRESS_UPSTREAM", http.StatusBadGateway)
		return
	}
	defer client.Close()
	defer upstream.Close()
	if _, err := client.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n")); err != nil {
		return
	}
	done := make(chan struct{}, 2)
	go func() {
		defer func() { done <- struct{}{} }()
		_, _ = io.Copy(client, upstream)
		_ = client.Close()
	}()
	go func() {
		defer func() { done <- struct{}{} }()
		_, _ = io.Copy(upstream, client)
		_ = upstream.Close()
	}()
	<-done
	<-done
}

func copyEndToEndHeaders(dst, src http.Header) {
	hop := map[string]bool{
		"Connection": true, "Proxy-Connection": true, "Keep-Alive": true,
		"Proxy-Authenticate": true, "Proxy-Authorization": true,
		"Te": true, "Trailer": true, "Transfer-Encoding": true, "Upgrade": true,
	}
	for key, values := range src {
		if !hop[http.CanonicalHeaderKey(key)] {
			for _, value := range values {
				dst.Add(key, value)
			}
		}
	}
}
