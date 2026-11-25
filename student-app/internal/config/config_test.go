package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const goodYAML = `
db:
  host: localhost
  port: 5432
  name: student_app
  sslmode: disable
  serve_user: app_rw
  migrate_user: app_migrator
`

func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadGoodConfig(t *testing.T) {
	p := writeFile(t, t.TempDir(), "app.yaml", goodYAML)
	c, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.DB.Host != "localhost" || c.DB.Port != 5432 || c.DB.ServeUser != "app_rw" || c.DB.MigrateUser != "app_migrator" {
		t.Fatalf("config = %+v", c)
	}
	if c.DB.SSLMode != "disable" {
		t.Fatalf("sslmode = %q", c.DB.SSLMode)
	}
}

func TestLoadRejectsUnknownFields(t *testing.T) {
	p := writeFile(t, t.TempDir(), "app.yaml", goodYAML+"\n  turbo: true\n")
	if _, err := Load(p); err == nil {
		t.Fatal("unknown field must be rejected (KnownFields)")
	}
}

func TestLoadRejectsMissingFile(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "nope.yaml")); err == nil {
		t.Fatal("missing config must fail")
	}
}

func TestLoadMissingRequiredFields(t *testing.T) {
	base := `
db:
  port: 5432
  name: demo
  serve_user: app_rw
  migrate_user: app_migrator
`
	p := writeFile(t, t.TempDir(), "app.yaml", base) // 缺 host
	if _, err := Load(p); err == nil || !strings.Contains(err.Error(), "host") {
		t.Fatalf("want host validation error, got %v", err)
	}
	badPort := strings.Replace(base, "port: 5432", "port: 70000", 1)
	p2 := writeFile(t, t.TempDir(), "app.yaml", badPort)
	if _, err := Load(p2); err == nil || !strings.Contains(err.Error(), "port") {
		t.Fatalf("want port validation error, got %v", err)
	}
	ssl := strings.Replace(base, "port: 5432", "port: 5432\n  sslmode: bogus", 1)
	p3 := writeFile(t, t.TempDir(), "app.yaml", ssl)
	if _, err := Load(p3); err == nil || !strings.Contains(err.Error(), "sslmode") {
		t.Fatalf("want sslmode validation error, got %v", err)
	}
}

func TestReadPasswordFileRules(t *testing.T) {
	dir := t.TempDir()
	// 空 DB_PASSWORD_FILE 路径
	if _, err := ReadPasswordFile(""); err == nil {
		t.Fatal("empty path must be rejected")
	}
	// 缺失文件
	if _, err := ReadPasswordFile(filepath.Join(dir, "ghost")); err == nil {
		t.Fatal("missing file must be rejected")
	}
	// 过短
	p := writeFile(t, dir, "short", "abc")
	if _, err := ReadPasswordFile(p); err == nil {
		t.Fatal("too short password file must be rejected")
	}
	// 控制字符
	p2 := writeFile(t, dir, "ctrl", "valid-pw\x01tail\n")
	if _, err := ReadPasswordFile(p2); err == nil {
		t.Fatal("control characters must be rejected")
	}
	// 正常：尾随换行被裁剪
	p3 := writeFile(t, dir, "ok", "s3cret-passphrase\n")
	pw, err := ReadPasswordFile(p3)
	if err != nil {
		t.Fatalf("good file rejected: %v", err)
	}
	if strings.Contains(pw, "\n") {
		t.Fatalf("trailing newline must be trimmed, got %q", "<redacted>")
	}
	// 错误文本不得包含密码原文
	_, err = ReadPasswordFile(filepath.Join(dir, "ghost2"))
	if err == nil || strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("error must not leak any password material: %v", err)
	}
}
