//go:build linux

package sandbox

import (
	"errors"
	"strings"
	"testing"
)

// childSetupFailure 只认携带有 SBXSETUPFAIL 标记的装配失败退出码区间：
// 区间外、或区间内但没有标记（目标命令自身退出码恰为 66..70）一律保持
// 原始观测，绝不误报装配失败。
func TestChildSetupFailureRequiresMarker(t *testing.T) {
	marker := strings.Join([]string{"noise", childSetupFailPrefix + " code=67: uid_map: EPERM"}, "\n")
	if err := childSetupFailure(childExitMapFailed, []byte(marker)); !errors.Is(err, ErrIsolationSetup) {
		t.Fatalf("markerred setup failure must map to ErrIsolationSetup, got %v", err)
	}
	if err := childSetupFailure(childExitMountFailed, []byte("plain app failure\n")); err != nil {
		t.Fatalf("unmarked in-range exit must stay an ordinary observation, got %v", err)
	}
	if err := childSetupFailure(0, []byte(marker)); err != nil {
		t.Fatalf("zero exit must never be a setup failure, got %v", err)
	}
	if err := childSetupFailure(1, []byte("exit 1")); err != nil {
		t.Fatalf("ordinary failure exits must stay unclassified, got %v", err)
	}
	if err := childSetupFailure(childExitExecFailed+1, []byte(marker)); err != nil {
		t.Fatalf("codes above the setup window must stay unclassified, got %v", err)
	}
}

// execCandidates 的确定性行为：相对路径必须以隔离 cwd（/workspace，即 chroot 后的
// 当前工作目录）为基准；纯命令名走 PATH；绝对路径原样。
func TestExecCandidates(t *testing.T) {
	pathList := []string{"/usr/bin", "/bin"}

	got := execCandidates("go", pathList)
	want := []string{"/usr/bin/go", "/bin/go"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("bare name candidates = %q, want %q", got, want)
	}

	if got := execCandidates("./tool.sh", pathList); len(got) != 1 || got[0] != "./tool.sh" {
		t.Fatalf("relative-with-dot candidates = %q, want [./tool.sh]", got)
	}
	if got := execCandidates("scripts/x", pathList); len(got) != 1 || got[0] != "./scripts/x" {
		t.Fatalf("relative script candidates = %q, want [./scripts/x]", got)
	}
	if got := execCandidates("/app/app", pathList); len(got) != 1 || got[0] != "/app/app" {
		t.Fatalf("absolute candidates = %q, want [/app/app]", got)
	}
	if got := execCandidates("", pathList); got != nil {
		t.Fatalf("empty argv0 candidates = %q, want nil", got)
	}
}
