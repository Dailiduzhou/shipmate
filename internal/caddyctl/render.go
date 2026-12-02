// Package caddyctl renders the fixed host route template without changing live traffic.
package caddyctl

import (
	"bytes"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"text/template"
)

// Route is populated from the local host profile, not the release manifest.
type Route struct {
	ActivePort     int
	TLSMode        string
	CorsMode       string
	ServerName     string
	AllowedOrigins []string
	AdminAddr      string // Caddy admin 监听（默认 localhost:2019）
	ListenAddr     string // Caddy 站点监听（默认 :80）
}

var dnsName = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9.-]*[A-Za-z0-9])?$`)

// Render renders a fixed, trusted template using validated profile fields.
func Render(templatePath string, route Route) ([]byte, error) {
	if route.AdminAddr == "" {
		route.AdminAddr = "localhost:2019"
	}
	if route.ListenAddr == "" {
		route.ListenAddr = ":80"
	}
	if route.ActivePort < 1024 || route.ActivePort > 65535 {
		return nil, fmt.Errorf("unknown slot port %d", route.ActivePort)
	}
	switch route.TLSMode {
	case "http", "internal":
	case "auto":
		if !dnsName.MatchString(route.ServerName) {
			return nil, fmt.Errorf("tls_mode=auto requires a DNS name")
		}
	default:
		return nil, fmt.Errorf("invalid tls_mode")
	}
	var allowedOriginPattern string
	switch route.CorsMode {
	case "open":
	case "allowlist":
		if len(route.AllowedOrigins) == 0 {
			return nil, fmt.Errorf("cors_mode=allowlist requires origins")
		}
		parts := make([]string, 0, len(route.AllowedOrigins))
		for _, origin := range route.AllowedOrigins {
			if !validOrigin(origin) {
				return nil, fmt.Errorf("allowed_origins must contain HTTP(S) origins")
			}
			parts = append(parts, regexp.QuoteMeta(origin))
		}
		allowedOriginPattern = "^(?:" + strings.Join(parts, "|") + ")$"
	default:
		return nil, fmt.Errorf("invalid cors_mode")
	}
	tpl, err := template.ParseFiles(templatePath)
	if err != nil {
		return nil, fmt.Errorf("parse Caddy template: %w", err)
	}
	var out bytes.Buffer
	data := struct {
		Route
		AllowedOriginPattern string
	}{route, allowedOriginPattern}
	if err := tpl.Execute(&out, data); err != nil {
		return nil, fmt.Errorf("render Caddy template: %w", err)
	}
	if err := checkRendered(out.Bytes(), route.ActivePort); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func validOrigin(value string) bool {
	u, err := url.Parse(value)
	if err != nil || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") ||
		value != u.Scheme+"://"+u.Host || strings.HasSuffix(u.Host, ":") {
		return false
	}
	host := u.Hostname()
	return dnsName.MatchString(host) || net.ParseIP(host) != nil
}

// 渲染产物不变量：内部探针硬封禁与单一回环上游一旦缺位即拒绝切流
// （Fail-Closed：宁可不切流，不可漏封 /internal 或写入第二个上游）。
var (
	reverseProxyLine = regexp.MustCompile(`(?m)^\s*reverse_proxy\s+127\.0\.0\.1:(\d+)\s*$`)
	internalMatcher  = regexp.MustCompile(`(?m)^\s*@internal\s+path\s+/internal\s+/internal/\*\s*$`)
	internalDeny     = regexp.MustCompile(`(?m)^\s*respond\s+@internal\s+403\s*$`)
)

// checkRendered 校验渲染产物的三条硬不变量。
func checkRendered(rendered []byte, activePort int) error {
	matches := reverseProxyLine.FindAllStringSubmatch(string(rendered), -1)
	if len(matches) != 1 {
		return fmt.Errorf("rendered Caddyfile must contain exactly one reverse_proxy 127.0.0.1:<port> line, got %d", len(matches))
	}
	if matches[0][1] != strconv.Itoa(activePort) {
		return fmt.Errorf("rendered upstream %s != active port %d", matches[0][1], activePort)
	}
	if !internalMatcher.MatchString(string(rendered)) {
		return fmt.Errorf("rendered Caddyfile missing '@internal path /internal /internal/*' matcher")
	}
	if !internalDeny.MatchString(string(rendered)) {
		return fmt.Errorf("rendered Caddyfile missing 'respond @internal 403'")
	}
	return nil
}

// upstreamPortRe 用于读取现有 Caddyfile 的实际上游端口。
var upstreamPortRe = regexp.MustCompile(`(?m)^\s*reverse_proxy\s+127\.0\.0\.1:(\d+)\s*$`)

// CurrentUpstream 返回现行 Caddyfile 的 reverse_proxy 本地上游端口。
// 文件缺失或无 reverse_proxy 行 → (0,false,nil)（初始未部署状态）。
func CurrentUpstream(caddyfilePath string) (int, bool, error) {
	raw, err := os.ReadFile(caddyfilePath)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, false, nil
		}
		return 0, false, fmt.Errorf("read caddyfile: %w", err)
	}
	m := upstreamPortRe.FindSubmatch(raw)
	if m == nil {
		return 0, false, nil
	}
	port, err := strconv.Atoi(string(m[1]))
	if err != nil {
		return 0, false, fmt.Errorf("parse upstream port: %w", err)
	}
	return port, true, nil
}
