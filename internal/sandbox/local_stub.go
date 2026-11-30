//go:build !linux

package sandbox

import (
	"context"
	"fmt"
	"os"
	"time"
)

// platformIsolationAvailable 在非 Linux 宿主上恒定失败：
// 本地受控隔离后端依赖 Linux 用户/挂载/网络命名空间与 chroot，其余平台一律
// Fail-Closed（ErrUnsupportedPlatform），严禁任何降级明跑。
func platformIsolationAvailable(childBin string) error {
	return fmt.Errorf("%w: local isolation backend requires linux (userns/mountns/netns/chroot)",
		ErrUnsupportedPlatform)
}

func runSandboxChild(ctx context.Context, in *localInstance, argv []string, budget ExecBudget) (ExecResult, error) {
	return ExecResult{}, platformIsolationAvailable("")
}

func terminateProcessGroups(pids []int) int {
	// 非 Linux 平台不存在本地 exec；该函数在此不可达（Create 已 Fail-Closed）。
	return 0
}

func reapRunFiles(dir string) []string { return nil }

// RunChildMode 仅在 Linux 提供隔离子模式；其余平台调用即程序性错误。
func RunChildMode(cfgPath string) int {
	fmt.Fprintln(os.Stderr, "SBXSETUPFAIL: code=66: sandbox child mode requires linux")
	return 66
}

// confirmExportLock 用于抑制非 Linux 下未引用告警（保留接口形状一致）。
var _ = time.Second
