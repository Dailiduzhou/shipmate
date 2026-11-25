package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
)

// AtomicWriteFile 按仓库统一原子写约束落盘：
// 同目录临时文件 → 写入 → f.Sync() → Close → Chmod → os.Rename(tmp, path) → 父目录 Sync。
// 任一步失败返回错误并清理临时文件（绝不留下半成品）。
func AtomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		if tmpName != "" {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, perm); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	tmpName = "" // rename 成功，取消 defer 清理
	if d, err := os.Open(dir); err == nil {
		dirSyncDone := d.Sync()
		d.Close()
		if dirSyncDone != nil {
			return fmt.Errorf("atomic write: dir sync %s: %w", dir, dirSyncDone)
		}
	} else {
		return err
	}
	return nil
}
