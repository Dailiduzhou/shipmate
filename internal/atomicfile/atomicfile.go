// Package atomicfile 提供全仓统一的原子落盘实现：
// 同目录临时文件 → 写入 → fsync → chmod → rename 覆盖目标 → 父目录 fsync。
// 任一步失败即返回错误并清理临时文件（Fail-Closed，绝不留下半成品）。
//
// 该实现原先是 audit / events / sandbox / statemachine / caddyctl / notifier
// 各自的副本；统一到本包后，崩溃窗口与目录同步语义只在此处演进。
package atomicfile

import (
	"fmt"
	"os"
	"path/filepath"
)

// Write 原子写文件，不创建父目录（父目录缺失时返回错误）。
func Write(path string, data []byte, perm os.FileMode) error {
	return write(path, data, perm, false)
}

// WriteEnsureDir 与 Write 相同，但先创建父目录（WAL/journal/state 路径）。
func WriteEnsureDir(path string, data []byte, perm os.FileMode) error {
	return write(path, data, perm, true)
}

func write(path string, data []byte, perm os.FileMode, ensureDir bool) error {
	if path == "" {
		return fmt.Errorf("atomicfile: empty path")
	}
	dir := filepath.Dir(path)
	if ensureDir {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("atomicfile: mkdir %s: %w", dir, err)
		}
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("atomicfile: create temp in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("atomicfile: write %s: %w", tmpName, err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("atomicfile: fsync %s: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("atomicfile: close %s: %w", tmpName, err)
	}
	if err := os.Chmod(tmpName, perm); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("atomicfile: chmod %s: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("atomicfile: rename %s -> %s: %w", tmpName, path, err)
	}
	// rename 已提交：此后失败只能报告，不能回滚（目标已是新内容）。
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("atomicfile: open dir %s: %w", dir, err)
	}
	syncErr := d.Sync()
	closeErr := d.Close()
	if syncErr != nil {
		return fmt.Errorf("atomicfile: dir sync %s: %w", dir, syncErr)
	}
	if closeErr != nil {
		return fmt.Errorf("atomicfile: close dir %s: %w", dir, closeErr)
	}
	return nil
}
