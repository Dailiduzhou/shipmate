package statemachine

import (
	"context"
	"fmt"
	"os"
	"syscall"
	"time"
)

// HostLock 为 /var/lock/student-deployer.lock 的排他文件锁壳，
// 串行化 systemd timer 轮询与手工命令（cmd/deployer/AGENTS.md §三）。
type HostLock struct {
	file string
	f    *os.File
}

// AcquireHostLock 以 LOCK_EX|LOCK_NB 重试尝试直至 timeout（带间隔退避）。
// 超时返回错误（DEP04：并发命令必须严格串行而非静默并行）。
func AcquireHostLock(ctx context.Context, path string, timeout time.Duration) (*HostLock, error) {
	deadline := time.Now().Add(timeout)
	for {
		f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
		if err != nil {
			return nil, fmt.Errorf("open lock file %s: %w", path, err)
		}
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
			return &HostLock{file: path, f: f}, nil
		} else {
			_ = f.Close()
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("host lock %s busy for %s", path, timeout)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// Release 释放并关闭锁（进程退出亦会自动释放）。
func (l *HostLock) Release() {
	if l == nil || l.f == nil {
		return
	}
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	_ = l.f.Close()
	l.f = nil
}
