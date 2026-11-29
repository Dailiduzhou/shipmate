package builder

import "os"

// stagingDir 在布局目录 dir 内创建暂存目录：rename 目标 blobs/sha256 与
// staging 同处一个文件系统，避免跨设备 rename 的 EXDEV 失败。目录权限
// 由 MkdirTemp 保证为 0700。
func stagingDir(dir string) (string, error) {
	return os.MkdirTemp(dir, ".staging-*")
}
