package builder

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// EgressProxyConfig 是受信调度方给定的预下载出口边界。
type EgressProxyConfig struct {
	AllowedHosts     []string
	MaxResponseBytes int64
	// AllowHTTP 仅供本地无秘密回环测试；生产预下载使用 HTTPS。
	AllowHTTP bool
	// Transport 可由离线测试替换；生产为空时使用 RestrictedTransport。
	Transport http.RoundTripper
}

// EgressProxy 是独立预下载阶段的受限正向代理。
type EgressProxy struct {
	allowed map[string]struct{}
	max     int64
	http    bool
	client  *http.Client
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
	return &EgressProxy{
		allowed: allowed,
		max:     cfg.MaxResponseBytes,
		http:    cfg.AllowHTTP,
		client: &http.Client{
			Transport: transport,
			Timeout:   30 * time.Second,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

func (p *EgressProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "ERR_EGRESS_METHOD", http.StatusMethodNotAllowed)
		return
	}
	if _, ok := p.allowed[strings.ToLower(r.URL.Hostname())]; !ok {
		http.Error(w, "ERR_EGRESS_DENIED", http.StatusForbidden)
		return
	}
	if r.URL.User != nil || (r.URL.Scheme != "https" && !(p.http && r.URL.Scheme == "http")) {
		http.Error(w, "ERR_EGRESS_DENIED", http.StatusForbidden)
		return
	}
	out, err := http.NewRequestWithContext(r.Context(), r.Method, r.URL.String(), nil)
	if err != nil {
		http.Error(w, "ERR_EGRESS_UPSTREAM", http.StatusBadGateway)
		return
	}
	out.Header.Set("User-Agent", "shipmate-predownloader/1.0")
	resp, err := p.client.Do(out)
	if err != nil {
		http.Error(w, "ERR_EGRESS_UPSTREAM", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		http.Error(w, "ERR_EGRESS_REDIRECT", http.StatusBadGateway)
		return
	}
	if resp.ContentLength > p.max {
		http.Error(w, "ERR_EGRESS_TOO_LARGE", http.StatusBadGateway)
		return
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, p.max+1))
	if err != nil {
		http.Error(w, "ERR_EGRESS_UPSTREAM", http.StatusBadGateway)
		return
	}
	if int64(len(body)) > p.max {
		http.Error(w, "ERR_EGRESS_TOO_LARGE", http.StatusBadGateway)
		return
	}
	copyEndToEndHeaders(w.Header(), resp.Header)
	if r.Method == http.MethodGet {
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
	}
	w.WriteHeader(resp.StatusCode)
	if r.Method == http.MethodGet {
		_, _ = w.Write(body)
	}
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
