package caddyctl

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testTemplate 对齐 student-ops/templates/Caddyfile.tmpl 的变量契约。
const testTemplate = `# managed by student-deployer (rendered from Caddyfile.tmpl)
{
	admin {{.AdminAddr}}
	tls {{.TLSMode}}
}

{{if eq .TLSMode "auto"}}{{.ServerName}}{{else}}{{.TLSMode}}{{end}} {
	@internal path /internal /internal/*
	respond @internal 403

	{{if eq .CorsMode "allowlist"}}header_regexp Origin "{{.AllowedOriginPattern}}"{{end}}
	reverse_proxy 127.0.0.1:{{.ActivePort}}
}
`

func writeFile(t *testing.T, content, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLoadProfileStrict(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "profile.conf")
	writeFile(t, "tls_mode=auto\ncors_mode=allowlist\nexternal_url=https://student.example.com\ncors_origins=https://console.example.com, https://dashboard.example.com\n", path)
	prof, err := LoadProfile(path)
	if err != nil {
		t.Fatal(err)
	}
	if prof.TLSMode != "auto" || prof.CORSMode != "allowlist" || prof.ExternalURL != "https://student.example.com" {
		t.Fatalf("profile parse wrong: %+v", prof)
	}
	if len(prof.CORSOrigins) != 2 || prof.CORSOrigins[1] != "https://dashboard.example.com" {
		t.Fatalf("cors origins not parsed: %+v", prof.CORSOrigins)
	}

	for _, tc := range []struct{ name, content string }{
		{"unknown_key", "tls_mode=http\ncors_mode=open\nsecret=ghp_x\n"},
		{"unknown_tls_mode", "tls_mode=mtls\ncors_mode=open\n"},
		{"unknown_cors_mode", "tls_mode=http\ncors_mode=*\n"},
		{"missing_cors_mode", "tls_mode=http\n"},
		{"duplicate_key", "tls_mode=http\ntls_mode=auto\ncors_mode=open\n"},
		{"malformed_line", "tls_mode\nhttp\n"},
	} {
		p := filepath.Join(dir, tc.name+".conf")
		writeFile(t, tc.content, p)
		if _, err := LoadProfile(p); err == nil {
			t.Fatalf("%s must fail closed", tc.name)
		}
	}
	if _, err := LoadProfile(filepath.Join(dir, "absent.conf")); err == nil {
		t.Fatal("missing profile.conf must fail closed")
	}
}

func TestProfileIgnoresCommentsAndBlanks(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "profile.conf")
	writeFile(t, "# managed\n\ntls_mode=http\n  cors_mode=open  \n", p)
	prof, err := LoadProfile(p)
	if err != nil {
		t.Fatal(err)
	}
	if prof.TLSMode != "http" || prof.CORSMode != "open" {
		t.Fatalf("profile parse wrong: %+v", prof)
	}
}

func TestProfileRouteDerivation(t *testing.T) {
	auto, err := Profile{TLSMode: "auto", CORSMode: "open", ExternalURL: "https://student.example.com"}.Route(18081)
	if err != nil {
		t.Fatal(err)
	}
	if auto.ServerName != "student.example.com" || len(auto.AllowedOrigins) != 0 {
		t.Fatalf("auto route wrong: %+v", auto)
	}
	allow, err := Profile{TLSMode: "http", CORSMode: "allowlist", CORSOrigins: []string{"https://console.example.com"}}.Route(18080)
	if err != nil {
		t.Fatal(err)
	}
	if allow.ActivePort != 18080 || allow.AllowedOrigins[0] != "https://console.example.com" {
		t.Fatalf("allowlist route wrong: %+v", allow)
	}
	for _, bad := range []Profile{
		{TLSMode: "auto", CORSMode: "open"},
		{TLSMode: "auto", CORSMode: "open", ExternalURL: "not-a-url"},
		{TLSMode: "http", CORSMode: "allowlist"},
	} {
		if _, err := bad.Route(18080); err == nil {
			t.Fatalf("incomplete profile must fail closed: %+v", bad)
		}
	}
}

func TestRenderRejectsBrokenInvariants(t *testing.T) {
	dir := t.TempDir()
	tpl := filepath.Join(dir, "Caddyfile.tmpl")
	route, err := Profile{TLSMode: "http", CORSMode: "open"}.Route(18081)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, template string }{
		{"missing_internal_ban", "https://x {\n\treverse_proxy 127.0.0.1:{{.ActivePort}}\n}\n"},
		{"missing_respond", "https://x {\n\t@internal path /internal /internal/*\n\treverse_proxy 127.0.0.1:{{.ActivePort}}\n}\n"},
		{"second_upstream", "https://x {\n\t@internal path /internal /internal/*\n\trespond @internal 403\n\treverse_proxy 127.0.0.1:{{.ActivePort}}\n\treverse_proxy 127.0.0.1:18080\n}\n"},
	} {
		writeFile(t, tc.template, tpl)
		if out, err := Render(tpl, route); err == nil || len(out) != 0 {
			t.Fatalf("%s must fail closed, got %q", tc.name, out)
		}
	}
}

type fakeRunner struct {
	validateErr   error
	reloadErr     error
	validateCalls int
	reloadCalls   int
}

func (f *fakeRunner) Validate(context.Context, string) error {
	f.validateCalls++
	return f.validateErr
}

func (f *fakeRunner) Reload(context.Context, string) error {
	f.reloadCalls++
	return f.reloadErr
}

func newManager(t *testing.T, runner Runner) (*Manager, string) {
	t.Helper()
	dir := t.TempDir()
	tpl := filepath.Join(dir, "templates", "Caddyfile.tmpl")
	writeFile(t, testTemplate, tpl)
	caddyfile := filepath.Join(dir, "etc", "caddy", "Caddyfile")
	m := NewManager(tpl, caddyfile, caddyfile+".prev", caddyfile+".next", runner,
		Profile{TLSMode: "http", CORSMode: "open"})
	return m, caddyfile
}

func TestSwitchFlowAtomicLifecycle(t *testing.T) {
	runner := &fakeRunner{}
	m, caddyfile := newManager(t, runner)
	ctx := context.Background()

	if cur, ok, err := CurrentUpstream(caddyfile); err != nil || ok || cur != 0 {
		t.Fatalf("initial state must be unset, got %d %v %v", cur, ok, err)
	}
	if err := m.Switch(ctx, 18080); err != nil {
		t.Fatal(err)
	}
	if cur, ok, err := CurrentUpstream(caddyfile); err != nil || !ok || cur != 18080 {
		t.Fatalf("switch to 18080 failed: %d %v %v", cur, ok, err)
	}
	if runner.validateCalls != 1 || runner.reloadCalls != 1 {
		t.Fatalf("validate/reload calls = %d/%d", runner.validateCalls, runner.reloadCalls)
	}
	if err := m.Switch(ctx, 18081); err != nil {
		t.Fatal(err)
	}
	if cur, _, _ := CurrentUpstream(caddyfile); cur != 18081 {
		t.Fatalf("second switch must move upstream, got %d", cur)
	}
	if !m.HasPrevious() {
		t.Fatal("switch must leave a prev anchor")
	}
	if err := m.Restore(ctx); err != nil {
		t.Fatal(err)
	}
	if cur, _, _ := CurrentUpstream(caddyfile); cur != 18080 {
		t.Fatalf("restore must return to the previous upstream, got %d", cur)
	}
	if _, err := os.Stat(m.CaddyfileNext); !os.IsNotExist(err) {
		t.Fatal("staged next file must not survive a completed switch")
	}
}

func TestSwitchValidateFailureKeepsLiveIntact(t *testing.T) {
	runner := &fakeRunner{}
	m, caddyfile := newManager(t, runner)
	ctx := context.Background()
	if err := m.Switch(ctx, 18080); err != nil {
		t.Fatal(err)
	}
	live, err := os.ReadFile(caddyfile)
	if err != nil {
		t.Fatal(err)
	}
	runner.validateErr = errors.New("bad config")
	if err := m.Switch(ctx, 18081); err == nil {
		t.Fatal("validate failure must abort the switch")
	}
	after, err := os.ReadFile(caddyfile)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(live) {
		t.Fatal("failed switch must not touch the live Caddyfile")
	}
	if _, err := os.Stat(m.CaddyfileNext); !os.IsNotExist(err) {
		t.Fatal("rejected candidate must be removed")
	}
}

func TestSwitchReloadFailureReportsError(t *testing.T) {
	runner := &fakeRunner{reloadErr: errors.New("admin api down")}
	m, _ := newManager(t, runner)
	if err := m.Switch(context.Background(), 18080); err == nil {
		t.Fatal("reload failure must surface")
	}
}

func TestRestoreWithoutPreviousFailsClosed(t *testing.T) {
	m, _ := newManager(t, &fakeRunner{})
	if err := m.Restore(context.Background()); !errors.Is(err, ErrNoPrevious) {
		t.Fatalf("want ErrNoPrevious, got %v", err)
	}
}

func TestSwitchRejectsNonSlotPort(t *testing.T) {
	m, _ := newManager(t, &fakeRunner{})
	if err := m.Switch(context.Background(), 8080); err == nil {
		t.Fatal("non-slot port must be rejected before writing")
	}
	if !strings.Contains(m.Caddyfile, "Caddyfile") {
		t.Fatal("sanity")
	}
}

func TestCurrentUpstreamDetection(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "Caddyfile")
	writeFile(t, "https://x {\n\t@internal path /internal /internal/*\n\trespond @internal 403\n\treverse_proxy 127.0.0.1:18081\n}\n", path)
	port, ok, err := CurrentUpstream(path)
	if err != nil || !ok || port != 18081 {
		t.Fatalf("detect failed: %d %v %v", port, ok, err)
	}
	writeFile(t, "https://x {\n\trespond 200\n}\n", path)
	if _, ok, err := CurrentUpstream(path); err != nil || ok {
		t.Fatalf("file without upstream must report unset: %v %v", ok, err)
	}
}

// reload 前必须校验目标配置的 admin 行 == profile.admin_addr（fail-closed）：
// 渲染缺失 admin 行（旧模板/静默降级）时拒绝切换且绝不调用 reload。
func TestSwitchRejectsCaddyfileWithoutAdmin(t *testing.T) {
	runner := &fakeRunner{}
	dir := t.TempDir()
	tpl := filepath.Join(dir, "templates", "Caddyfile.tmpl")
	writeFile(t, "# no admin line\n:80 {\n\treverse_proxy 127.0.0.1:{{.ActivePort}}\n}\n", tpl)
	caddyfile := filepath.Join(dir, "etc", "caddy", "Caddyfile")
	m := NewManager(tpl, caddyfile, caddyfile+".prev", caddyfile+".next", runner,
		Profile{TLSMode: "http", CORSMode: "open", AdminAddr: "localhost:2099"})
	if err := m.Switch(context.Background(), 18080); err == nil {
		t.Fatal("caddyfile without admin line must be rejected before reload")
	}
	if runner.reloadCalls != 0 {
		t.Fatalf("reload must not be called without admin line, got %d", runner.reloadCalls)
	}
}

// 模板里写死的 admin 行与 profile 不一致时，必须在临时文件阶段拒绝：
// 不动现行配置、不留残件、错误信息同时点名期望值与实际值。
func TestSwitchRejectsMismatchedAdminBeforeActivation(t *testing.T) {
	runner := &fakeRunner{}
	dir := t.TempDir()
	// 模板把 admin 写死成 2019，profile 声明 2099：渲染结果与 profile 自相矛盾。
	tpl := filepath.Join(dir, "templates", "Caddyfile.tmpl")
	writeFile(t, `{
	admin localhost:2019
	tls {{.TLSMode}}
}

{{.TLSMode}} {
	@internal path /internal /internal/*
	respond @internal 403
	reverse_proxy 127.0.0.1:{{.ActivePort}}
}
`, tpl)
	caddyfile := filepath.Join(dir, "etc", "caddy", "Caddyfile")
	m := NewManager(tpl, caddyfile, caddyfile+".prev", caddyfile+".next", runner,
		Profile{TLSMode: "http", CORSMode: "open", AdminAddr: "localhost:2099"})
	ctx := context.Background()
	writeFile(t, "{\n\tadmin localhost:2099\n}\n", caddyfile)
	live, err := os.ReadFile(caddyfile)
	if err != nil {
		t.Fatal(err)
	}

	err = m.Switch(ctx, 18081)
	if err == nil {
		t.Fatal("admin mismatch must abort the switch")
	}
	msg := err.Error()
	if !strings.Contains(msg, "localhost:2099") || !strings.Contains(msg, "localhost:2019") {
		t.Fatalf("error must name both expected and actual admin, got %q", msg)
	}
	after, err := os.ReadFile(caddyfile)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(live) {
		t.Fatal("rejected switch must not touch the live Caddyfile")
	}
	if _, err := os.Stat(m.CaddyfileNext); !os.IsNotExist(err) {
		t.Fatal("rejected candidate must be removed at the staging step")
	}
	if runner.reloadCalls != 0 {
		t.Fatalf("reload must not run for a rejected candidate, calls=%d", runner.reloadCalls)
	}
}

// admin 行缺失同样要在临时文件阶段被拒（不是等到 reload 才炸）。
func TestSwitchRejectsMissingAdminBeforeActivation(t *testing.T) {
	runner := &fakeRunner{}
	dir := t.TempDir()
	tpl := filepath.Join(dir, "templates", "Caddyfile.tmpl")
	writeFile(t, `{
	tls {{.TLSMode}}
}

{{.TLSMode}} {
	@internal path /internal /internal/*
	respond @internal 403
	reverse_proxy 127.0.0.1:{{.ActivePort}}
}
`, tpl)
	caddyfile := filepath.Join(dir, "etc", "caddy", "Caddyfile")
	m := NewManager(tpl, caddyfile, caddyfile+".prev", caddyfile+".next", runner,
		Profile{TLSMode: "http", CORSMode: "open", AdminAddr: "localhost:2019"})

	err := m.Switch(context.Background(), 18080)
	if err == nil {
		t.Fatal("missing admin line must abort the switch")
	}
	if !strings.Contains(err.Error(), "exactly one admin line") {
		t.Fatalf("error must explain the admin-line contract, got %q", err.Error())
	}
	if _, statErr := os.Stat(caddyfile); !os.IsNotExist(statErr) {
		t.Fatal("no live Caddyfile may be created when the candidate is rejected")
	}
}
