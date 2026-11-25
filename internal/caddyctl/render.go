// Package caddyctl renders the fixed host route template without changing live traffic.
package caddyctl

import (
	"bytes"
	"fmt"
	"net"
	"net/url"
	"regexp"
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
}

var dnsName = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9.-]*[A-Za-z0-9])?$`)

// Render renders a fixed, trusted template using validated profile fields.
func Render(templatePath string, route Route) ([]byte, error) {
	if route.ActivePort != 18080 && route.ActivePort != 18081 {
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
