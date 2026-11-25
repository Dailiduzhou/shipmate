//go:build unix

package main

// probe_unix.go — statfs 使用率采集（darwin / linux 共用字段名；Windows 等平台返回错误）。

import (
	"fmt"
	"syscall"
)

// Statfs 返回路径磁盘与 inode 使用率（百分比，语义对齐 df：used = blocks - avail）。
func Statfs(path string) (diskPct, inodePct int, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, fmt.Errorf("statfs %s: %w", path, err)
	}
	if st.Blocks > 0 {
		diskPct = int((uint64(st.Blocks) - uint64(st.Bavail)) * 100 / uint64(st.Blocks))
	}
	if st.Files > 0 {
		inodePct = int((uint64(st.Files) - uint64(st.Ffree)) * 100 / uint64(st.Files))
	}
	return diskPct, inodePct, nil
}
