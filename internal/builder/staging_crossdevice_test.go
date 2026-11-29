package builder

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// alternateDeviceDir 返回一个与系统临时目录不同文件系统的可写目录，
// 用于构造 staging 与布局目录异设备的对抗场景；宿主没有异设备对时跳过。
func alternateDeviceDir(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	for _, cand := range []string{"/dev/shm", "/var/tmp", "/run", os.Getenv("HOME")} {
		if cand == "" {
			continue
		}
		st, err := os.Stat(cand)
		if err != nil || !st.IsDir() {
			continue
		}
		probe, err := os.CreateTemp(cand, "shipmate-device-probe-*")
		if err != nil {
			continue
		}
		probePath := probe.Name()
		if err := probe.Close(); err != nil {
			os.Remove(probePath)
			continue
		}
		dst := filepath.Join(base, filepath.Base(probePath))
		if err := os.Rename(probePath, dst); err != nil {
			os.Remove(probePath)
			if errors.Is(err, syscall.EXDEV) {
				return cand
			}
			continue
		}
		os.Remove(dst)
	}
	t.Skip("宿主没有与系统临时目录异设备的可写目录，跳过异设备对抗测试")
	return ""
}

// TestWriteOCIImageLayoutStagingCrossDevice 覆盖 staging 与布局目录异设备的
// 对抗场景：布局目录放在与系统临时目录不同文件系统的目录上，staging 若建在
// 系统 /tmp 则落盘 rename 必然 EXDEV 失败。
func TestWriteOCIImageLayoutStagingCrossDevice(t *testing.T) {
	host := alternateDeviceDir(t)
	dir, err := os.MkdirTemp(host, "shipmate-layout-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	f := newOCIFixture(t)
	if err := WriteOCIImageLayout(context.Background(), dir, OCIImageSpec{
		Manifest: f.manifest, Config: f.config, Layers: f.layers,
	}, f.proxy(t)); err != nil {
		t.Fatalf("布局目录与系统临时目录异设备时写入失败: %v", err)
	}
	for _, artifact := range append([]PreloadArtifact{f.manifest, f.config}, f.layers...) {
		if _, err := os.Stat(filepath.Join(dir, "blobs", "sha256", artifact.SHA256)); err != nil {
			t.Fatalf("blob sha256:%s 缺失: %v", artifact.SHA256, err)
		}
	}
}
