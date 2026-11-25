package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateNoSymlink(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "pkg", "a.go"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ValidateNoSymlink(root, "pkg/a.go"); err != nil {
		t.Fatalf("regular path must pass: %v", err)
	}
	if err := ValidateNoSymlink(root, "pkg/missing/child.go"); err != nil {
		t.Fatalf("missing ancestor must pass (created later): %v", err)
	}
	// 叶子为符号链接
	if err := os.Symlink(filepath.Join(root, "pkg", "a.go"), filepath.Join(root, "link.go")); err != nil {
		t.Fatal(err)
	}
	if err := ValidateNoSymlink(root, "link.go"); !errors.Is(err, ErrNotRegularFile) {
		t.Fatalf("leaf symlink must be ErrNotRegularFile, got %v", err)
	}
	// 中间组件为符号链接
	if err := os.MkdirAll(filepath.Join(root, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "real"), filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := ValidateNoSymlink(root, "alias/evil.go"); !errors.Is(err, ErrNotRegularFile) {
		t.Fatalf("mid-component symlink must be ErrNotRegularFile, got %v", err)
	}
	// 指向目录外的逃逸链接同样被拒
	if err := os.Symlink("/etc", filepath.Join(root, "etc-escape")); err != nil {
		t.Fatal(err)
	}
	if err := ValidateNoSymlink(root, "etc-escape/passwd"); !errors.Is(err, ErrNotRegularFile) {
		t.Fatalf("escape symlink must be ErrNotRegularFile, got %v", err)
	}
}

func TestEnvPolicy(t *testing.T) {
	// 宿主环境零继承：将敏感变量注入守护进程自身环境，构建出的沙箱环境绝无该键。
	t.Setenv("SHIPMATE_CANARY_SECRET", "canary-value-123")
	env, err := BuildSandboxEnv("/tmp", map[string]string{"GOFEATURES": "x"})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(env, "\n")
	if strings.Contains(joined, "canary-value-123") {
		t.Fatal("sandbox env leaked host process value")
	}
	if strings.Contains(joined, "SHIPMATE_CANARY_SECRET") {
		t.Fatal("sandbox env leaked host process key")
	}
	if !strings.Contains(joined, "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin") {
		t.Fatal("baseline PATH missing")
	}
	if !strings.Contains(joined, "HOME=/tmp") {
		t.Fatal("baseline HOME missing")
	}

	for _, bad := range []string{"LD_PRELOAD", "LD_LIBRARY_PATH", "BASH_ENV", "SSH_AUTH_SOCK",
		"GITHUB_TOKEN", "HTTPS_PROXY", "DOCKER_HOST", "GIT_SSH_COMMAND", "ENV", "NODE_OPTIONS"} {
		if ValidateEnvKey(bad) {
			t.Errorf("deny key %q passed allow check", bad)
		}
	}
	for _, good := range []string{"GOFLAGS", "CGO_ENABLED", "GOCACHE", "APP_ENV", "BUILD_ID", "NODE_ENV"} {
		if !ValidateEnvKey(good) {
			t.Errorf("allow key %q rejected", good)
		}
	}
	if ValidateEnvKey("ld_preload") {
		t.Error("lowercase bypass attempt passed")
	}
	if _, err := BuildSandboxEnv("/tmp", map[string]string{"LD_PRELOAD": "/evil.so"}); err == nil {
		t.Fatal("env with deny key must fail")
	}
	if _, err := BuildSandboxEnv("/tmp", map[string]string{"GOFLAGS": "bad\x01value"}); err == nil {
		t.Fatal("control char env value must fail")
	}
	// 确定性：同输入不同迭代顺序产出相同环境切片
	e1, err1 := BuildSandboxEnv("/tmp", map[string]string{"BUILD_Z": "1", "APP_A": "2"})
	e2, err2 := BuildSandboxEnv("/tmp", map[string]string{"APP_A": "2", "BUILD_Z": "1"})
	if err1 != nil || err2 != nil {
		t.Fatal("env build failed")
	}
	if len(e1) != len(e2) {
		t.Fatal("env lengths differ")
	}
	for i := range e1 {
		if e1[i] != e2[i] {
			t.Fatalf("env order unstable: %v vs %v", e1, e2)
		}
	}
}
