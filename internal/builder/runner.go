package builder

import (
	"context"
	"fmt"
	"os/exec"
	"syscall"

	"github.com/Dailiduzhou/shipmate/internal/sandbox"
)

// Runner 是外部命令统一出口：生产实现以 exec.CommandContext(ctx, bin, fixedArgs...)
// 运行（零 shell 拼接），测试注入 fake 记录全部 argv 与预算并断言不变量。
// 调用方必须只传递受信配置给出的固定参数。
type Runner interface {
	Run(ctx context.Context, argv []string, budget sandbox.ExecBudget) (sandbox.ExecResult, error)
}

// ExecRunner 是生产 Runner：固定 argv 直执行，环境仅注入最小 PATH，
// 与宿主环境零继承（防宿主凭据/代理变量渗入 docker/buildctl 子进程）。
// 进程组隔离（Setpgid）使 RunCaptured 的 SIGTERM/SIGKILL 整组终止生效。
type ExecRunner struct{}

func (ExecRunner) Run(ctx context.Context, argv []string, budget sandbox.ExecBudget) (sandbox.ExecResult, error) {
	if len(argv) == 0 {
		return sandbox.ExecResult{}, fmt.Errorf("builder: runner: empty argv")
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return sandbox.RunCaptured(ctx, cmd, budget)
}

// compile-time: *ExecRunner 实现 Runner。
var _ Runner = (*ExecRunner)(nil)
