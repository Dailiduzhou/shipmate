package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// applySocketAccess：默认保持 0600；指定属组时为 0660 且属组被设置，属主不变。
func TestApplySocketAccess(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bx.sock")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := applySocketAccess(path, 0); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("default mode = %v (%v), want 0600", info, err)
	}
	// 非 root 只能把自有文件的属组改为自己所属的组；buildexecd 以自身账号运行时同理。
	gid := os.Getgid()
	if gid == 0 {
		t.Skip("root has no non-zero group to grant in this environment")
	}
	if err := applySocketAccess(path, gid); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Gid != uint32(gid) || info.Mode().Perm() != 0o660 {
		t.Fatalf("group access not applied: gid=%v mode=%v", stat.Gid, info.Mode().Perm())
	}
	if err := applySocketAccess(filepath.Join(dir, "absent"), 0); err == nil {
		t.Fatal("a missing socket must be reported")
	}
}
