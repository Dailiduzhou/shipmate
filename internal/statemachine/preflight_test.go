package statemachine

import (
	"syscall"
	"testing"
)

// btrfs 不在 Statfs 里报 inode 总量（Files==0），旧实现用 Ffree(0) 比最小余量，
// 把每个 btrfs 宿主都判成 inode 不足 —— 真实宿主机上首发布直接 ERR_PREFLIGHT_FAILED。
func TestInodeShortfallSemantics(t *testing.T) {
	cases := []struct {
		name  string
		fs    syscall.Statfs_t
		min   uint64
		short bool
	}{
		{"btrfs-no-inode-accounting", syscall.Statfs_t{Files: 0, Ffree: 0}, 10000, false},
		{"exhausted", syscall.Statfs_t{Files: 100000, Ffree: 10}, 10000, true},
		{"healthy", syscall.Statfs_t{Files: 1000000, Ffree: 900000}, 10000, false},
	}
	for _, tc := range cases {
		if _, short := inodeShortfall(&tc.fs, tc.min); short != tc.short {
			t.Fatalf("%s: short=%v want %v", tc.name, short, tc.short)
		}
	}
}

// 预检必须在真实临时目录上通过（btrfs 走 n/a 分支，ext4/xfs 走余量分支），
// 且成功时如实报告 inode 判据来源，不把 n/a 当 ok。
func TestPreflightReportsInodeBasis(t *testing.T) {
	m := &Machine{
		Paths:         Paths{DiskCheckRoot: t.TempDir()},
		MinFreeBytes:  1,
		MinFreeInodes: 10000,
	}
	detail, err := m.preflightResources()
	if err != nil {
		t.Fatalf("preflight resources: %v", err)
	}
	if detail == "" {
		t.Fatal("preflight must describe the inode basis")
	}
}
