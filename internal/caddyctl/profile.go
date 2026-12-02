package caddyctl

import (
	"fmt"
	"net/url"
	"os"
	"strings"
)

// Package caddyctl 负责 Caddy 行内配置的渲染、校验、原子切换与恢复：
// 强制内部探针封禁（/internal → 403）、tls_mode/cors_mode 档位、
// prev 备份锚点与 reverse_proxy 上游探测。

// Profile 为 /etc/student-app/profile.conf 的解析产物（宿主受信文件）。
// 档位组合校验只在此处发生一次，渲染侧直接消费派生出的 Route。
type Profile struct {
	TLSMode     string   // http | internal | auto
	CORSMode    string   // open | allowlist
	ExternalURL string   // 真实外部入口基址（探活/ServerName 来源）
	CORSOrigins []string // cors_mode=allowlist 时的精确来源清单
	AdminAddr   string   // Caddy admin 监听（默认 localhost:2019）
	ListenAddr  string   // Caddy 站点监听（默认 :80）
}

// 支持的档位全集（Fail-Closed：未知档位直接报错，绝不猜测默认值）。
var validTLSModes = map[string]bool{"http": true, "internal": true, "auto": true}
var validCORSModes = map[string]bool{"open": true, "allowlist": true}

// profileMaxBytes 限制 profile.conf 体积（宿主只读小文件）。
const profileMaxBytes = 64 * 1024

// LoadProfile 解析宿主 profile.conf（KEY=VALUE 行；'#' 注释行忽略）。
// 未知键、缺失档位、非法值、超限体积一律报错。
func LoadProfile(path string) (Profile, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Profile{}, fmt.Errorf("read profile.conf: %w", err)
	}
	if len(raw) == 0 || len(raw) > profileMaxBytes {
		return Profile{}, fmt.Errorf("profile.conf size %d out of range (1..%d)", len(raw), profileMaxBytes)
	}
	prof := Profile{}
	seen := map[string]bool{}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		idx := strings.Index(line, "=")
		if idx <= 0 {
			return Profile{}, fmt.Errorf("profile.conf: malformed line %q", line)
		}
		key, val := strings.TrimSpace(line[:idx]), strings.TrimSpace(line[idx+1:])
		if seen[key] {
			return Profile{}, fmt.Errorf("profile.conf: duplicate key %q", key)
		}
		seen[key] = true
		switch key {
		case "tls_mode":
			if !validTLSModes[val] {
				return Profile{}, fmt.Errorf("profile.conf: tls_mode %q invalid (http|internal|auto)", val)
			}
			prof.TLSMode = val
		case "cors_mode":
			if !validCORSModes[val] {
				return Profile{}, fmt.Errorf("profile.conf: cors_mode %q invalid (open|allowlist)", val)
			}
			prof.CORSMode = val
		case "external_url":
			prof.ExternalURL = val
		case "cors_origins":
			if val != "" {
				for _, origin := range strings.Split(val, ",") {
					if origin = strings.TrimSpace(origin); origin != "" {
						prof.CORSOrigins = append(prof.CORSOrigins, origin)
					}
				}
			}
		case "admin_addr":
			prof.AdminAddr = val
		case "listen_addr":
			prof.ListenAddr = val
		default:
			return Profile{}, fmt.Errorf("profile.conf: unknown key %q", key)
		}
	}
	for _, key := range []string{"tls_mode", "cors_mode"} {
		if !seen[key] {
			return Profile{}, fmt.Errorf("profile.conf: required key %q missing", key)
		}
	}
	if prof.AdminAddr == "" {
		prof.AdminAddr = "localhost:2019"
	}
	if prof.ListenAddr == "" {
		prof.ListenAddr = ":80"
	}
	return prof, nil
}

// Route 由档位派生渲染输入：auto 档取 external_url 的主机名，
// allowlist 档取 cors_origins 精确来源清单。缺失即报错（Fail-Closed）。
func (p Profile) Route(activePort int) (Route, error) {
	route := Route{ActivePort: activePort, TLSMode: p.TLSMode, CorsMode: p.CORSMode,
		AdminAddr: p.AdminAddr, ListenAddr: p.ListenAddr}
	if p.TLSMode == "auto" {
		if p.ExternalURL == "" {
			return Route{}, fmt.Errorf("tls_mode=auto requires external_url in profile.conf")
		}
		u, err := url.Parse(p.ExternalURL)
		if err != nil || u.Hostname() == "" {
			return Route{}, fmt.Errorf("profile.conf: external_url %q is not an absolute URL", p.ExternalURL)
		}
		route.ServerName = u.Hostname()
	}
	if p.CORSMode == "allowlist" {
		if len(p.CORSOrigins) == 0 {
			return Route{}, fmt.Errorf("cors_mode=allowlist requires cors_origins in profile.conf")
		}
		route.AllowedOrigins = append([]string(nil), p.CORSOrigins...)
	}
	return route, nil
}
