package main

import (
	"bytes"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/sandbox"

	"github.com/Dailiduzhou/shipmate/internal/builder"
)

// kciTokenCanary 是假 token 值：任何日志/错误出现该子串即判泄露。
const kciTokenCanary = "kci-token-canary-7f3d9a1c"

// kciTestConfig 构造可启动的 kci 后端基线配置（token 0400、回环未监听地址）。
func kciTestConfig(t *testing.T) config {
	t.Helper()
	dir := t.TempDir()
	sessions := filepath.Join(dir, "sessions.json")
	if err := os.WriteFile(sessions, []byte(`{"sess-1":"token-agent-session-0001"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(dir, "kci-token")
	if err := os.WriteFile(tokenFile, []byte(kciTokenCanary+"\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(tokenFile, 0o400); err != nil {
		t.Fatal(err)
	}
	return config{
		socketPath: filepath.Join(dir, "s.sock"), stateDir: filepath.Join(dir, "state"),
		auditDir: filepath.Join(dir, "audit"), sessionsFile: sessions,
		presetName: "test", jobDeadline: time.Minute, reapInterval: time.Hour,
		preset: builder.Preset{
			Name: "test", Platform: "linux/amd64",
			PostgresRef:             "postgres:16@sha256:" + strings.Repeat("a", 64),
			AppPort:                 8080,
			ServeArgs:               []string{"/app/app", "serve"},
			MigrateArgs:             []string{"/app/app", "migrate"},
			ConfigYAML:              "db:\n  host: {{PG_HOST}}\n",
			MigrationsSHA256:        strings.Repeat("b", 64),
			MigrationsTargetVersion: 2,
			VersionFields:           []string{"app_id"},
			ReadyTimeout:            time.Second,
			GracePeriod:             time.Second,
		},
		sandbox: sandboxConfig{
			Backend:      "kci",
			RootDir:      filepath.Join(dir, "sandboxes"),
			KCIBaseURL:   closedLoopbackURL(t),
			KCITokenFile: tokenFile,
			KCITemplates: kciTemplateFlag{"default": {"devbox-standard"}},
		},
	}
}

// closedLoopbackURL 返回一个刚释放的回环端口地址：连接必然被拒。
func closedLoopbackURL(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	return "http://" + addr
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestSandboxBackendUnsupportedFailsStartup(t *testing.T) {
	cfg := kciTestConfig(t)
	cfg.sandbox.Backend = "bogus"
	_, err := newServer(cfg, discardLogger())
	if err == nil || !strings.Contains(err.Error(), "supported: local, kci") {
		t.Fatalf("backend bogus must fail startup naming supported backends, got %v", err)
	}
}

func TestKCIBackendRequiresFlags(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*config)
		want   string
	}{
		{"base-url", func(c *config) { c.sandbox.KCIBaseURL = "" }, "-kci-base-url"},
		{"token-file", func(c *config) { c.sandbox.KCITokenFile = "" }, "-kci-token-file"},
		{"template", func(c *config) { c.sandbox.KCITemplates = kciTemplateFlag{} }, "-kci-template"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := kciTestConfig(t)
			tc.mutate(&cfg)
			_, err := newServer(cfg, discardLogger())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("missing %s must fail startup naming %s, got %v", tc.name, tc.want, err)
			}
		})
	}
}

func TestKCITokenFileValidation(t *testing.T) {
	cases := []struct {
		name     string
		contents string
		perm     os.FileMode
		want     string
	}{
		{"perm", kciTokenCanary, 0o644, "0400"},
		{"empty", " \n\t", 0o400, "empty"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := kciTestConfig(t)
			path := filepath.Join(filepath.Dir(cfg.sessionsFile), "kci-token-"+tc.name)
			if err := os.WriteFile(path, []byte(tc.contents), tc.perm); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, tc.perm); err != nil {
				t.Fatal(err)
			}
			cfg.sandbox.KCITokenFile = path
			_, err := newServer(cfg, discardLogger())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("token file %s = %v, want error containing %q", tc.name, err, tc.want)
			}
		})
	}
}

func TestKCITokenFileOwnerMustBeRunUser(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("root required to construct a token file owned by another uid")
	}
	cfg := kciTestConfig(t)
	path := filepath.Join(filepath.Dir(cfg.sessionsFile), "kci-token-foreign")
	if err := os.WriteFile(path, []byte(kciTokenCanary), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(path, 65534, 65534); err != nil {
		t.Fatal(err)
	}
	cfg.sandbox.KCITokenFile = path
	_, err := newServer(cfg, discardLogger())
	if err == nil || !strings.Contains(err.Error(), "must be owned by the buildexecd user") {
		t.Fatalf("foreign-owned token file must fail startup, got %v", err)
	}
}

func TestKCIValidConfigStarts(t *testing.T) {
	cfg := kciTestConfig(t)
	var logs bytes.Buffer
	srv, err := newServer(cfg, slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatalf("valid kci config must start: %v", err)
	}
	defer srv.ledger.Close()
	if got := logs.String(); !strings.Contains(got, "no local idle reap; instance recycling is owned by the platform TTL") {
		t.Fatalf("kci startup must log the platform TTL ownership notice, got %q", got)
	}
	if strings.Contains(logs.String(), kciTokenCanary) {
		t.Fatalf("kci token value leaked into logs: %q", logs.String())
	}
	// KCI 无本地回收能力：stale/idle 均为 nil，reapIdle 为 no-op。
	if srv.sb.stale != nil || srv.sb.idle != nil {
		t.Fatalf("kci plane must not expose local reapers: stale=%v idle=%v", srv.sb.stale, srv.sb.idle)
	}
	rep, err := srv.sb.reapIdle(time.Now())
	if err != nil || len(rep.DestroyedInstanceIDs) != 0 {
		t.Fatalf("kci reapIdle must be a no-op, got %+v err %v", rep, err)
	}
}

func TestKCIPrewarmFailsClosed(t *testing.T) {
	cfg := kciTestConfig(t)
	cfg.sandbox.KCIPrewarm = 1
	_, err := newServer(cfg, discardLogger())
	if err == nil {
		t.Fatal("unreachable control plane with -kci-prewarm 1 must fail startup")
	}
	if strings.Contains(err.Error(), kciTokenCanary) {
		t.Fatalf("kci token value leaked into the startup error: %v", err)
	}
}

func TestKCITemplateFlagParsing(t *testing.T) {
	cfg, err := loadConfig([]string{
		"-kci-template", "default=devbox-a,devbox-b",
		"-kci-template", "alt=devbox-c",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := cfg.sandbox.kciTemplate("default"); !ok || got != "devbox-a" {
		t.Fatalf("kciTemplate(default) = %q/%v, want first allowed platform template", got, ok)
	}
	if _, ok := cfg.sandbox.kciTemplate("absent"); ok {
		t.Fatal("kciTemplate(absent) must not resolve")
	}
	if got := strings.Join(cfg.sandbox.kciAllowlist(), ","); got != "devbox-c,devbox-a,devbox-b" {
		t.Fatalf("kciAllowlist union = %q", got)
	}
	f := kciTemplateFlag{"b": {"y"}, "a": {"x1", "x2"}}
	if got := f.String(); got != "a=x1,x2;b=y" {
		t.Fatalf("kciTemplateFlag.String = %q", got)
	}
	for _, bad := range []string{"default", "=devbox", "default=", "default=a,,b"} {
		flag := kciTemplateFlag{}
		if err := flag.Set(bad); err == nil {
			t.Fatalf("kci-template %q must be rejected", bad)
		}
	}
	if _, err := loadConfig([]string{"-kci-template", "default"}); err == nil {
		t.Fatal("malformed -kci-template must fail flag parsing")
	}
}

func TestKCIEgressPolicyFlag(t *testing.T) {
	cfg, err := loadConfig(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.sandbox.KCIEgressPolicy != sandbox.EgressDenied {
		t.Fatalf("default egress policy = %q", cfg.sandbox.KCIEgressPolicy)
	}
	cfg, err = loadConfig([]string{"-kci-egress-policy", "allowed-by-design"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.sandbox.KCIEgressPolicy != sandbox.EgressAllowedByDesign {
		t.Fatalf("explicit egress policy = %q", cfg.sandbox.KCIEgressPolicy)
	}
}
