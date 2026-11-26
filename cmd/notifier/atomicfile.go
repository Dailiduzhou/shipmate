package main

// atomicfile.go — 状态文件原子更新与跨进程互斥（internal/AGENTS.md 底座契约的镜像）：
// 同目录临时文件 → 写入 → fsync → rename → 父目录 fsync；状态互斥用 flock 串行化。

import (
	"fmt"
	"os"
	"syscall"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/atomicfile"
)

// AtomicWriteFile 原子写文件：统一委托 internal/atomicfile（临时文件 + fsync +
// rename + 父目录 sync）；本包不再维护副本。
func AtomicWriteFile(path string, data []byte, perm os.FileMode) error {
	return atomicfile.Write(path, data, perm)
}

// AppendFileSync 追加写并强制 fsync 落盘（去重表、dead-letter 流水）。
func AppendFileSync(path string, data []byte, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, perm)
	if err != nil {
		return fmt.Errorf("open append file: %w", err)
	}
	if _, err = f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// FlockExclusive 获取文件级排他锁，返回释放函数。限时自旋防止死等（Fail-Closed）。
func FlockExclusive(path string, timeout time.Duration) (release func(), err error) {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock file %s: %w", path, err)
	}
	deadline := time.Now().Add(timeout)
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() {
				_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				_ = f.Close()
			}, nil
		}
		if err != syscall.EWOULDBLOCK && err != syscall.EAGAIN {
			f.Close()
			return nil, fmt.Errorf("flock %s: %w", path, err)
		}
		if time.Now().After(deadline) {
			f.Close()
			return nil, fmt.Errorf("flock %s: timeout after %s", path, timeout)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// NowRFC3339 统一时间戳格式（RFC3339Nano UTC）。
func NowRFC3339() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}
