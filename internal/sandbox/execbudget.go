package sandbox

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// cappedBuffer 以硬上限捕获输出，超限部分丢弃但持续“接收”，
// 保证子进程写管道永不因捕获停止而阻塞（exec 内部 copier 会持续排空管道）。
type cappedBuffer struct {
	max       int64
	buf       bytes.Buffer
	truncated bool
}

func newCappedBuffer(max int64) *cappedBuffer {
	if max < 1024 {
		max = 1024
	}
	return &cappedBuffer{max: max}
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if c.buf.Len() >= int(c.max) {
		c.truncated = true
		return len(p), nil // 继续消费，防管道回压死锁
	}
	room := int(c.max - int64(c.buf.Len()))
	if len(p) > room {
		c.buf.Write(p[:room])
		c.truncated = true
		return len(p), nil
	}
	return c.buf.Write(p)
}

// RunCaptured 在预算内执行一个已构造的命令（SysProcAttr 由调用方注入，如 Setpgid）。
// 预算语义：
//   - WallClock 到点先 SIGTERM 整个进程组，宽限 2s 后 SIGKILL（TimedOut=true）；
//   - 上层 ctx 被取消立即按同流程终止（Canceled=true）；
//   - OutputCapBytes 同时约束 stdout 与 stderr（超出丢弃并 Truncated=true）。
//
// 该函数同时是守护进程自身外部命令（docker / buildctl 等固定 argv）的统一出口。
func RunCaptured(ctx context.Context, cmd *exec.Cmd, budget ExecBudget) (ExecResult, error) {
	return RunCapturedWithStartHook(ctx, cmd, budget, nil)
}

// RunCapturedWithStartHook 在 RunCaptured 之上暴露启动回调
// （本地后端用它登记在跑 pgid 与心跳 runfile）。hook 在 Start 成功后同步调用。
func RunCapturedWithStartHook(ctx context.Context, cmd *exec.Cmd, budget ExecBudget, onStart func(pid int)) (ExecResult, error) {
	if budget.WallClock <= 0 {
		budget = DefaultExecBudget()
	}
	started := time.Now()
	outBuf := newCappedBuffer(budget.OutputCapBytes)
	errBuf := newCappedBuffer(budget.OutputCapBytes)
	cmd.Stdout = outBuf
	cmd.Stderr = errBuf

	dctx, dcancel := context.WithTimeout(ctx, budget.WallClock)
	defer dcancel()

	if err := cmd.Start(); err != nil {
		return ExecResult{}, err
	}
	if onStart != nil {
		onStart(cmd.Process.Pid)
	}
	pid := cmd.Process.Pid
	done := make(chan struct{})
	var closeOnce sync.Once
	closeDone := func() { closeOnce.Do(func() { close(done) }) }

	killGroup := func(sig syscall.Signal) {
		_ = syscall.Kill(-pid, sig)
		_ = syscall.Kill(pid, sig)
	}
	go func() {
		select {
		case <-dctx.Done():
			killGroup(syscall.SIGTERM)
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				killGroup(syscall.SIGKILL)
			}
		case <-done:
		}
	}()

	waitErr := cmd.Wait()
	closeDone()
	res := ExecResult{
		Stdout:    outBuf.buf.Bytes(),
		Stderr:    errBuf.buf.Bytes(),
		Truncated: outBuf.truncated || errBuf.truncated,
		Duration:  time.Since(started),
	}
	if outBuf.truncated || errBuf.truncated {
		res.Violations = append(res.Violations, "output-cap-exceeded")
	}
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			ps := exitErr.ProcessState
			res.ExitCode = ps.ExitCode()
			if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				res.Signal = ws.Signal().String()
			}
		} else {
			return res, waitErr
		}
	} else {
		res.ExitCode = 0
	}
	if ps := cmd.ProcessState; ps != nil {
		res.CPUTime = ps.UserTime() + ps.SystemTime()
		if ru, ok := ps.SysUsage().(*syscall.Rusage); ok {
			res.MaxRSSKiB = ru.Maxrss
		}
	}
	switch {
	case dctx.Err() == nil:
	case errors.Is(dctx.Err(), context.DeadlineExceeded):
		res.TimedOut = true
		res.Violations = append(res.Violations, "wall-clock-exceeded")
	default:
		res.Canceled = true
	}
	return res, nil
}
