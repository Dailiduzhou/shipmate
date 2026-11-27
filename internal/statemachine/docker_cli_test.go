package statemachine

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// binOrSkip 解析 shell 工具路径：宿主 /bin 布局不同（macOS 的 false 在
// /usr/bin）时跳过，而不是让离线门禁在开发机上误报失败。
func binOrSkip(t *testing.T, name string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		t.Skipf("%s CLI missing: %v", name, err)
	}
	return path
}

// dockerCLI.run 把非零退出码交回调用方裁断（迁移 41-44 契约需要），因此
// 每个「必须成功」的调用点都要显式判 exit。这里用 true 与 false
// 当作 docker 二进制，锁住 pull / compose up / compose down / image rm
// 不再把失败静默当成功。
func TestDockerCLIStrictCallsPropagateExitStatus(t *testing.T) {
	ctx := context.Background()
	env := map[string]string{"APP_IMAGE": "127.0.0.1:5000/student-app@sha256:x"}

	failing := NewDockerCLI(binOrSkip(t, "false"), nil)
	cases := map[string]func() error{
		"pull":       func() error { return failing.PullImage(ctx, "127.0.0.1:5000/student-app@sha256:x") },
		"compose up": func() error { return failing.ComposeUpSlot(ctx, "/t.yaml", "p", env, time.Second) },
		"compose dn": func() error { return failing.ComposeDownSlot(ctx, "/t.yaml", "p", env) },
		"image rm":   func() error { return failing.RemoveImage(ctx, "127.0.0.1:5000/student-app@sha256:x") },
		"migrator rm": func() error {
			return failing.RemoveMigratorLeftovers(ctx)
		},
	}
	for name, call := range cases {
		if err := call(); err == nil {
			t.Fatalf("%s: non-zero exit must be an error", name)
		} else if !strings.Contains(err.Error(), "exit status") {
			t.Fatalf("%s: error must carry the exit status, got %v", name, err)
		}
	}

	ok := NewDockerCLI(binOrSkip(t, "true"), nil)
	if err := ok.PullImage(ctx, "127.0.0.1:5000/student-app@sha256:x"); err != nil {
		t.Fatalf("zero exit must pass: %v", err)
	}
	if err := ok.ComposeUpSlot(ctx, "/t.yaml", "p", env, time.Second); err != nil {
		t.Fatalf("zero exit must pass: %v", err)
	}
}
