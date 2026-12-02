package caddyctl

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const hostTemplate = "../../student-ops/templates/Caddyfile.tmpl"

// 防止 AdminAddr/ListenAddr 为空回退到 2019/:80 的静默降级（历史 503 根因）。
func TestRenderEmitsConfiguredAdminAndListen(t *testing.T) {
	out, err := Render(hostTemplate, Route{
		ActivePort: 28081, TLSMode: "http", CorsMode: "open",
		AdminAddr: "localhost:2099", ListenAddr: ":19080",
	})
	if err != nil {
		t.Fatal(err)
	}
	route := string(out)
	if !strings.Contains(route, "admin localhost:2099") {
		t.Fatalf("rendered Caddyfile missing configured admin line: %s", route)
	}
	if !strings.Contains(route, ":19080 {") {
		t.Fatalf("rendered Caddyfile missing configured listen address: %s", route)
	}
}

func TestRenderHostTemplate(t *testing.T) {
	for i, tls := range []string{"http", "internal", "auto"} {
		cors := "allowlist"
		if tls == "http" {
			cors = "open"
		}
		t.Run(tls, func(t *testing.T) {
			out, err := Render(hostTemplate, Route{
				ActivePort: 18080 + i%2, TLSMode: tls, CorsMode: cors, ServerName: "student.example",
				AllowedOrigins: []string{"https://student.example", "https://dashboard.example"},
			})
			if err != nil {
				t.Fatal(err)
			}
			route := string(out)
			matcher := strings.Index(route, "@internal path /internal /internal/*")
			deny := strings.Index(route, "respond @internal 403")
			options := strings.Index(route, "respond @cors_preflight 204")
			proxy := strings.Index(route, "reverse_proxy 127.0.0.1:")
			if !strings.Contains(route, "route {") || !(0 <= matcher && matcher < deny && deny < options && options < proxy) {
				t.Fatalf("internal rejection must precede OPTIONS and reverse proxy: %s", route)
			}
			if caddy, err := exec.LookPath("caddy"); err == nil {
				path := filepath.Join(t.TempDir(), "Caddyfile")
				if err := os.WriteFile(path, out, 0o600); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if adapted, err := exec.CommandContext(ctx, caddy, "adapt", "--adapter", "caddyfile", "--config", path).CombinedOutput(); err != nil {
					t.Fatalf("adapt Caddyfile: %v\n%s", err, adapted)
				}
			}
		})
	}
}

func TestRenderRejectsInvalidProfile(t *testing.T) {
	for _, route := range []Route{
		{ActivePort: 80, TLSMode: "http", CorsMode: "open"},
		{ActivePort: 18080, TLSMode: "unknown", CorsMode: "open"},
		{ActivePort: 18080, TLSMode: "auto", CorsMode: "open", ServerName: "student.example\nextra"},
		{ActivePort: 18080, TLSMode: "http", CorsMode: "unknown"},
		{ActivePort: 18080, TLSMode: "http", CorsMode: "allowlist"},
		{ActivePort: 18080, TLSMode: "http", CorsMode: "allowlist", AllowedOrigins: []string{"https://*.example"}},
		{ActivePort: 18080, TLSMode: "http", CorsMode: "allowlist", AllowedOrigins: []string{"https://student.example/tasks"}},
	} {
		if out, err := Render(hostTemplate, route); err == nil || len(out) != 0 {
			t.Fatalf("invalid profile returned a rendered config: %+v", route)
		}
	}
}
