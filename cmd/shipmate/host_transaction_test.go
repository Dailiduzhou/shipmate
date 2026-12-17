package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func hostPublish(t *testing.T, fx *hostFixture) {
	t.Helper()
	valid := hostAllEntries()
	fx.publishArchive(t, hostArchive(t, valid, valid))
}

func TestHostInstallRetryKeepsThePreviousVersion(t *testing.T) {
	fx := newHostFixture(t)
	for _, unit := range []string{hostBuild, hostBroker, hostRuntimeUnit} {
		fx.ops.up[unit] = true
	}
	hostPublish(t, fx)
	old := fx.seed(t)
	fx.ops.pullErr = errHostPull
	if _, err := fx.run(t, hostReleaseOptions()); err == nil {
		t.Fatal("镜像拉取失败时安装应当失败")
	}
	hostExpectFiles(t, fx, old, 0o755)
	if _, err := os.Stat(fx.paths.imageFile); !os.IsNotExist(err) {
		t.Errorf("镜像拉取失败时不应写入镜像引用")
	}

	fx.ops.pullErr = nil
	if _, err := fx.run(t, hostReleaseOptions()); err != nil {
		t.Fatal(err)
	}
	hostExpectFiles(t, fx, hostInstalledContents(), 0o755)
	for name, data := range old {
		if got, _ := hostRead(t, filepath.Join(fx.paths.binDir, "prev", name)); got != string(data) {
			t.Errorf("备份目录中的 %s 为 %q，期望仍是安装前的旧版本", name, got)
		}
	}
}

func TestHostInstallRestoresEverythingWhenTheRuntimeCannotStayUp(t *testing.T) {
	fx := newHostFixture(t)
	for _, unit := range []string{hostBuild, hostBroker, hostRuntimeUnit} {
		fx.ops.up[unit] = true
	}
	hostPublish(t, fx)
	old := fx.seed(t)
	oldRef := "SHIPMATE_AGENT_IMAGE=" + hostOldRef + "\n"
	if err := os.WriteFile(fx.paths.imageFile, []byte(oldRef), 0o600); err != nil {
		t.Fatal(err)
	}
	fx.ops.crashes = map[string]bool{hostRuntimeUnit: true}
	_, err := fx.run(t, hostReleaseOptions())
	if err == nil || !strings.Contains(err.Error(), "已恢复原版本") {
		t.Fatalf("错误为 %v，期望回退提示", err)
	}
	hostExpectFiles(t, fx, old, 0o755)
	if got, _ := hostRead(t, fx.paths.imageFile); got != oldRef {
		t.Errorf("镜像引用为 %q，期望恢复为 %q", got, oldRef)
	}
}

func TestHostInstallIsExclusive(t *testing.T) {
	fx := newHostFixture(t)
	hostPublish(t, fx)
	old := fx.seed(t)
	release, err := lockHostInstall(fx.paths.lockFile)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := fx.run(t, hostReleaseOptions()); err == nil || !strings.Contains(err.Error(), "另一个") {
		t.Fatalf("错误为 %v，期望拒绝并发安装", err)
	}
	hostExpectFiles(t, fx, old, 0o755)
	if len(fx.ops.restarted)+len(fx.ops.pulled) != 0 {
		t.Errorf("锁冲突时仍重启或拉取了：%v %v", fx.ops.restarted, fx.ops.pulled)
	}
	if _, err := os.Stat(filepath.Join(fx.paths.binDir, "prev")); !os.IsNotExist(err) {
		t.Errorf("锁冲突时不应改写备份目录")
	}

	release()
	if _, err := fx.run(t, hostReleaseOptions()); err != nil {
		t.Fatalf("锁释放后安装应当成功：%v", err)
	}
	hostExpectFiles(t, fx, hostInstalledContents(), 0o755)
}

func TestHostInstallRejectsForeignArchitecture(t *testing.T) {
	fx := newHostFixture(t)
	foreign := "arm64"
	if runtime.GOARCH == "arm64" {
		foreign = "amd64"
	}
	entries := hostAllEntries()
	for i := range entries {
		entries[i].data = hostElf(foreign, hostBinaries[i])
	}
	fx.publishArchive(t, hostArchive(t, entries, entries))
	old := fx.seed(t)
	_, err := fx.run(t, hostReleaseOptions())
	if err == nil || !strings.Contains(err.Error(), "与宿主 "+runtime.GOARCH+" 不符") {
		t.Fatalf("错误为 %v，期望拒绝其他架构的二进制", err)
	}
	hostExpectFiles(t, fx, old, 0o755)
	if len(fx.ops.restarted)+len(fx.ops.pulled) != 0 {
		t.Errorf("架构不符时仍重启或拉取了：%v %v", fx.ops.restarted, fx.ops.pulled)
	}
	if _, err := os.Stat(filepath.Join(fx.paths.binDir, "prev")); !os.IsNotExist(err) {
		t.Errorf("架构不符时不应改写备份目录")
	}
}

func TestHostInstallStopsWhenUnitStateIsUnknown(t *testing.T) {
	fx := newHostFixture(t)
	hostPublish(t, fx)
	old := fx.seed(t)
	fx.ops.activeErr = map[string]error{hostBuild: errHostMasked}
	_, err := fx.run(t, hostReleaseOptions())
	if err == nil || !strings.Contains(err.Error(), hostBuild) || !strings.Contains(err.Error(), "masked") {
		t.Fatalf("错误为 %v，期望带上单元名和查询错误", err)
	}
	hostExpectFiles(t, fx, old, 0o755)
	if len(fx.ops.restarted) != 0 {
		t.Errorf("状态未知时仍重启了服务：%v", fx.ops.restarted)
	}
}

func TestHostInstallReportsAFailedRollback(t *testing.T) {
	fx := newHostFixture(t)
	fx.ops.up[hostBuild] = true
	hostPublish(t, fx)
	old := fx.seed(t)
	fx.ops.restartErr = errHostRestart
	_, err := fx.run(t, hostReleaseOptions())
	if err == nil || strings.Contains(err.Error(), "已恢复原版本") {
		t.Fatalf("错误为 %v，回退失败时不应提示已恢复", err)
	}
	if !strings.Contains(err.Error(), "transport failed") {
		t.Errorf("错误为 %v，期望保留重启失败的原因", err)
	}
	hostExpectFiles(t, fx, old, 0o755)
}
