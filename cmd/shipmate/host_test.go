package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"debug/elf"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/redact"
)

const (
	hostBuild    = "shipmate-buildexecd.service"
	hostBroker   = "shipmate-broker.service"
	hostTestTag  = "v1.1.0"
	hostTestRepo = "example/shipmate"
	hostTestRef  = "ghcr.io/example/shipmate-agent-runtime@sha256:abababababababababababababababababababababababababababababababab"
	hostOldRef   = "ghcr.io/example/shipmate-agent-runtime@sha256:cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd"
)

var (
	errHostPull    = errors.New("unknown manifest")
	errHostMasked  = errors.New("Unit is masked")
	errHostRestart = errors.New("systemctl: transport failed")
)

type fakeHostOps struct {
	uid         int
	assets      map[string][]byte
	fetched     []string
	pulled      []string
	pullErr     error
	setcaps     []string
	getcapErr   error // 只影响第一次查询：新二进制的权限设置失败，恢复旧版本后恢复正常
	getcapsSeen map[string]int
	restartErr  error // 每次重启都返回的错误
	restarted   []string
	up          map[string]bool
	activeErr   map[string]error // 查询这些单元的运行状态时返回的错误
	crashes     map[string]bool  // 重启后退出运行
	loops       map[string]bool  // 重启后仍显示运行，但自动重启计数持续增加
	counts      map[string]int
	tick        int
}

func (o *fakeHostOps) euid() int { return o.uid }

func (o *fakeHostOps) fetch(_ context.Context, url string, _ int64) ([]byte, error) {
	o.fetched = append(o.fetched, url)
	data, ok := o.assets[url]
	if !ok {
		return nil, errors.New("发布文件返回 HTTP 404")
	}
	return data, nil
}

func (o *fakeHostOps) pullImage(_ context.Context, ref string) error {
	o.pulled = append(o.pulled, ref)
	return o.pullErr
}

func (o *fakeHostOps) setcap(path string) error {
	o.setcaps = append(o.setcaps, path)
	return nil
}

func (o *fakeHostOps) getcap(path string) (string, error) {
	o.getcapsSeen[path]++
	if o.getcapErr != nil && o.getcapsSeen[path] == 1 {
		return "", o.getcapErr
	}
	for _, done := range o.setcaps {
		if done == path {
			return path + " cap_net_admin=ep", nil
		}
	}
	return "", nil
}

func (o *fakeHostOps) restart(_ context.Context, unit string) error {
	o.restarted = append(o.restarted, unit)
	o.counts[unit]++
	if o.restartErr != nil {
		return o.restartErr
	}
	o.up[unit] = !(o.crashes[unit] && o.counts[unit] == 1)
	return nil
}

func (o *fakeHostOps) active(_ context.Context, unit string) (bool, error) {
	if err := o.activeErr[unit]; err != nil {
		return false, err
	}
	return o.up[unit], nil
}

func (o *fakeHostOps) restarts(_ context.Context, unit string) (int, error) {
	if o.loops[unit] && o.counts[unit] == 1 {
		o.tick++
		return o.tick, nil
	}
	return 0, nil
}

type hostFixture struct {
	paths hostPaths
	ops   *fakeHostOps
	inst  *hostInstaller
}

func newHostFixture(t *testing.T) *hostFixture {
	t.Helper()
	paths := hostPaths{
		binDir:    filepath.Join(t.TempDir(), "bin"),
		localBin:  filepath.Join(t.TempDir(), "local"),
		unitDir:   filepath.Join(t.TempDir(), "units"),
		imageFile: filepath.Join(t.TempDir(), "agent-runtime-image"),
	}
	for _, dir := range []string{paths.binDir, paths.localBin, paths.unitDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, unit := range []string{hostBuild, hostBroker, hostRuntimeUnit} {
		if err := os.WriteFile(filepath.Join(paths.unitDir, unit), []byte("[Install]\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	paths.lockFile = filepath.Join(t.TempDir(), "host-install.lock")
	ops := &fakeHostOps{assets: map[string][]byte{}, up: map[string]bool{}, counts: map[string]int{}, getcapsSeen: map[string]int{}}
	lock := func() (func(), error) { return lockHostInstall(paths.lockFile) }
	return &hostFixture{paths, ops, &hostInstaller{paths: paths, ops: ops, lock: lock, settle: 0, poll: time.Millisecond, patience: 20 * time.Millisecond}}
}

type hostEntry struct {
	name, link string
	data       []byte
}

func (e hostEntry) content() []byte {
	if e.data == nil {
		return hostElf(runtime.GOARCH, e.name)
	}
	return e.data
}

// hostElf 生成带指定处理器架构的最小 ELF 文件，payload 附在文件头之后。
func hostElf(goarch, payload string) []byte {
	machine := elf.EM_X86_64
	if goarch == "arm64" {
		machine = elf.EM_AARCH64
	}
	buf := new(bytes.Buffer)
	for _, word := range []any{[]byte{0x7f, 'E', 'L', 'F', 2, 1, 1, 0}, make([]byte, 8), uint16(2), machine, uint32(1),
		uint64(0), uint64(0), uint64(0), uint32(0), uint16(64), uint16(56), uint16(0), uint16(64), uint16(0), uint16(0)} {
		binary.Write(buf, binary.LittleEndian, word)
	}
	return append(buf.Bytes(), []byte(payload)...)
}

func hostTar(t *testing.T, entries []hostEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		header := &tar.Header{Name: e.name, Mode: 0o755, Typeflag: tar.TypeReg, Linkname: e.link, Size: int64(len(e.content()))}
		if e.link != "" {
			header.Typeflag, header.Size = tar.TypeSymlink, 0
		}
		if err := tw.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if e.link != "" {
			continue
		}
		if _, err := tw.Write(e.content()); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// hostArchive 生成压缩包，其中 manifest.json 记录 manifestOf 各条目的摘要。
func hostArchive(t *testing.T, entries, manifestOf []hostEntry) []byte {
	t.Helper()
	sums := map[string]string{}
	for _, e := range manifestOf {
		if e.link == "" {
			sums[e.name] = hostDigest(e.content())
		}
	}
	raw, err := json.Marshal(hostManifest{Version: hostTestTag, Files: sums})
	if err != nil {
		t.Fatal(err)
	}
	return hostTar(t, append(slices.Clone(entries), hostEntry{hostManifestName, "", raw}))
}

func hostAllEntries() []hostEntry { return hostBinariesExcept("_none_") }

func hostBinariesExcept(name string) []hostEntry {
	var entries []hostEntry
	for _, name := range slices.DeleteFunc(slices.Clone(hostBinaries), func(n string) bool { return n == name }) {
		entries = append(entries, hostEntry{name, "", nil})
	}
	return entries
}

func hostAsset() string { return "shipmate-control-linux-" + runtime.GOARCH + ".tar.gz" }

func hostReleaseOptions() hostOptions {
	return hostOptions{source: hostTestRepo, release: hostTestTag}
}

func hostInstalledContents() map[string][]byte {
	files := map[string][]byte{}
	for _, name := range hostBinaries {
		files[name] = hostElf(runtime.GOARCH, name)
	}
	return files
}

// publishArchive 登记一个 Release 的三个文件。
func (fx *hostFixture) publishArchive(t *testing.T, archive []byte) {
	t.Helper()
	base := hostReleaseURL(hostTestRepo, hostTestTag)
	fx.ops.assets[base+"SHA256SUMS"] = []byte(hostDigest(archive) + "  " + hostAsset() + "\n")
	fx.ops.assets[base+hostAsset()] = archive
	fx.ops.assets[base+"runtime-image.txt"] = []byte(hostTestRef + "\n")
}

func (fx *hostFixture) run(t *testing.T, o hostOptions) (string, error) {
	t.Helper()
	var out bytes.Buffer
	c := &cli{strings.NewReader(""), &out, &out, redact.New()}
	err := c.installHost(context.Background(), fx.inst, o)
	return out.String(), err
}

// seed 放入一套现有二进制并返回它们的内容。
func (fx *hostFixture) seed(t *testing.T) map[string][]byte {
	t.Helper()
	old := map[string][]byte{}
	for _, name := range hostBinaries {
		old[name] = []byte("old " + name)
		if err := os.WriteFile(fx.paths.target(name), old[name], 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return old
}

func hostRead(t *testing.T, path string) (string, os.FileMode) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data), info.Mode().Perm()
}

func hostExpectFiles(t *testing.T, fx *hostFixture, want map[string][]byte, mode os.FileMode) {
	t.Helper()
	for name, data := range want {
		if got, gotMode := hostRead(t, fx.paths.target(name)); got != string(data) || gotMode != mode {
			t.Errorf("%s 内容为 %q（期望 %q），权限 %o（期望 %o）", name, got, data, gotMode, mode)
		}
	}
}

func TestHostInstallFromRelease(t *testing.T) {
	fx := newHostFixture(t)
	for _, unit := range []string{hostBuild, hostBroker, hostRuntimeUnit} {
		fx.ops.up[unit] = true
	}
	valid := hostAllEntries()
	fx.publishArchive(t, hostArchive(t, valid, valid))
	out, err := fx.run(t, hostReleaseOptions())
	if err != nil {
		t.Fatal(err)
	}
	hostExpectFiles(t, fx, hostInstalledContents(), 0o755)
	base := hostReleaseURL(hostTestRepo, hostTestTag)
	if want := []string{base + "SHA256SUMS", base + hostAsset(), base + "runtime-image.txt"}; !reflect.DeepEqual(fx.ops.fetched, want) {
		t.Errorf("下载顺序为 %v，期望 %v", fx.ops.fetched, want)
	}
	if want := []string{fx.paths.target("buildexecd")}; !reflect.DeepEqual(fx.ops.setcaps, want) {
		t.Errorf("setcap 目标为 %v，期望 %v", fx.ops.setcaps, want)
	}
	if want := []string{hostBuild, hostBroker, hostRuntimeUnit}; !reflect.DeepEqual(fx.ops.restarted, want) {
		t.Errorf("重启顺序为 %v，期望 %v", fx.ops.restarted, want)
	}
	if want := []string{hostTestRef}; !reflect.DeepEqual(fx.ops.pulled, want) {
		t.Errorf("拉取的镜像为 %v，期望 %v", fx.ops.pulled, want)
	}
	if got, mode := hostRead(t, fx.paths.imageFile); got != "SHIPMATE_AGENT_IMAGE="+hostTestRef+"\n" || mode != 0o600 {
		t.Errorf("镜像引用文件为 %q，权限 %o", got, mode)
	}
	if !strings.Contains(out, "控制面 "+hostTestTag+" 已安装") {
		t.Errorf("输出缺少安装完成提示：%s", out)
	}
	entries, _ := os.ReadDir(fx.paths.binDir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".shipmate-install-") {
			t.Errorf("暂存目录 %s 未清理", e.Name())
		}
	}
}

func TestHostInstallRejectsBadArguments(t *testing.T) {
	digest := strings.Repeat("a", 64)
	for name, args := range map[string][]string{
		"两种来源都未指定":              {},
		"同时指定两种来源":              {"--release", hostTestTag, "--bundle", "b.tar.gz", "--sha256", digest},
		"本地包缺少摘要":               {"--bundle", "b.tar.gz"},
		"非法版本标签":                {"--release", "v1/../x"},
		"非法仓库名":                 {"--release", hostTestTag, "--source-repo", "../x"},
		"非法摘要":                  {"--bundle", "b.tar.gz", "--sha256", "abc"},
		"镜像引用没有摘要":              {"--release", hostTestTag, "--runtime-image", "ghcr.io/x:latest"},
		"release 与 sha256 同时指定": {"--release", hostTestTag, "--sha256", digest},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			c := &cli{strings.NewReader(""), &out, &out, redact.New()}
			if err := c.hostInstall(context.Background(), append([]string{"install"}, args...)); !errors.Is(err, errUsage) {
				t.Fatalf("错误为 %v，期望用法错误", err)
			}
		})
	}
	var out bytes.Buffer
	c := &cli{strings.NewReader(""), &out, &out, redact.New()}
	for _, args := range [][]string{nil, {"installx"}} {
		if err := c.hostInstall(context.Background(), args); !errors.Is(err, errUsage) {
			t.Errorf("参数 %v 的错误为 %v，期望用法错误", args, err)
		}
	}
}

func TestHostInstallRequiresRoot(t *testing.T) {
	fx := newHostFixture(t)
	fx.ops.uid = 1000
	_, err := fx.run(t, hostOptions{bundle: "b.tar.gz", digest: strings.Repeat("a", 64)})
	if !errors.Is(err, errUsage) || !strings.Contains(err.Error(), "root") {
		t.Fatalf("错误为 %v，期望拒绝非 root", err)
	}
	if len(fx.ops.fetched) != 0 {
		t.Errorf("非 root 仍发起了下载：%v", fx.ops.fetched)
	}
}

func TestHostInstallNeedsTheBootstrapUnits(t *testing.T) {
	fx := newHostFixture(t)
	if err := os.Remove(filepath.Join(fx.paths.unitDir, hostBroker)); err != nil {
		t.Fatal(err)
	}
	valid := hostAllEntries()
	fx.publishArchive(t, hostArchive(t, valid, valid))
	_, err := fx.run(t, hostReleaseOptions())
	if err == nil || !strings.Contains(err.Error(), "bootstrap.sh") {
		t.Fatalf("错误为 %v，期望提示先运行 bootstrap", err)
	}
	if len(fx.ops.fetched) != 0 {
		t.Errorf("单元缺失时仍发起了下载：%v", fx.ops.fetched)
	}
}

func TestHostInstallDryRunWritesNothing(t *testing.T) {
	fx := newHostFixture(t)
	old := fx.seed(t)
	valid := hostAllEntries()
	fx.publishArchive(t, hostArchive(t, valid, valid))
	o := hostReleaseOptions()
	o.dryRun = true
	out, err := fx.run(t, o)
	if err != nil {
		t.Fatal(err)
	}
	hostExpectFiles(t, fx, old, 0o755)
	if len(fx.ops.fetched)+len(fx.ops.restarted)+len(fx.ops.pulled)+len(fx.ops.setcaps) != 0 {
		t.Errorf("预演产生了副作用：下载 %v，重启 %v，拉取 %v，setcap %v", fx.ops.fetched, fx.ops.restarted, fx.ops.pulled, fx.ops.setcaps)
	}
	if _, err := os.Stat(filepath.Join(fx.paths.binDir, "prev")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("预演创建了备份目录")
	}
	for _, want := range []string{"PLAN: 下载 " + hostReleaseURL(hostTestRepo, hostTestTag), "控制面服务当前未运行，不重启", "拉取运行时镜像"} {
		if !strings.Contains(out, want) {
			t.Errorf("计划缺少 %q：%s", want, out)
		}
	}
}

func TestHostInstallRejectsInvalidBundles(t *testing.T) {
	valid := hostAllEntries()
	symlink := slices.Clone(valid)
	symlink[0] = hostEntry{hostBinaries[0], hostBinaries[1], nil}
	escape := slices.Clone(valid)
	escape[0] = hostEntry{"../" + hostBinaries[0], "", nil}
	tampered := slices.Clone(valid)
	tampered[0] = hostEntry{hostBinaries[0], "", hostElf(runtime.GOARCH, "tampered "+hostBinaries[0])}
	dropped := hostBinariesExcept(hostBinaries[3])
	cases := map[string]struct {
		archive []byte
		want    string
	}{
		"压缩包损坏":            {[]byte("not a gzip stream"), "压缩包无效"},
		"含软链接":             {hostArchive(t, symlink, symlink), "不是受支持的普通文件"},
		"条目路径越界":           {hostArchive(t, escape, escape), "不是受支持的普通文件"},
		"二进制内容与清单不符":       {hostArchive(t, tampered, valid), "与 manifest.json 记录的摘要不符"},
		"缺少二进制":            {hostArchive(t, dropped, dropped), "与 manifest.json 记录的摘要不符"},
		"缺少 manifest.json": {hostTar(t, valid), "缺少 manifest.json"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fx := newHostFixture(t)
			old := fx.seed(t)
			fx.publishArchive(t, tc.archive)
			_, err := fx.run(t, hostReleaseOptions())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("错误为 %v，期望包含 %q", err, tc.want)
			}
			hostExpectFiles(t, fx, old, 0o755)
			if len(fx.ops.restarted)+len(fx.ops.pulled) != 0 {
				t.Errorf("无效压缩包仍触发了重启或拉取：%v %v", fx.ops.restarted, fx.ops.pulled)
			}
		})
	}
}

func TestHostInstallRejectsArchiveDigestMismatch(t *testing.T) {
	fx := newHostFixture(t)
	old := fx.seed(t)
	valid := hostAllEntries()
	fx.publishArchive(t, hostTar(t, valid))
	fx.ops.assets[hostReleaseURL(hostTestRepo, hostTestTag)+hostAsset()] = hostArchive(t, valid, valid)
	_, err := fx.run(t, hostReleaseOptions())
	if err == nil || !strings.Contains(err.Error(), "SHA256SUMS 不符") {
		t.Fatalf("错误为 %v，期望摘要不符", err)
	}
	hostExpectFiles(t, fx, old, 0o755)
}

func TestHostInstallRejectsInvalidReleaseImage(t *testing.T) {
	fx := newHostFixture(t)
	old := fx.seed(t)
	valid := hostAllEntries()
	fx.publishArchive(t, hostArchive(t, valid, valid))
	fx.ops.assets[hostReleaseURL(hostTestRepo, hostTestTag)+"runtime-image.txt"] = []byte("ghcr.io/example/runtime:latest\n")
	_, err := fx.run(t, hostReleaseOptions())
	if err == nil || !strings.Contains(err.Error(), "runtime-image.txt") {
		t.Fatalf("错误为 %v，期望拒绝无效镜像引用", err)
	}
	hostExpectFiles(t, fx, old, 0o755)
}

func TestHostInstallRollsBackWhenAUnitCannotStayUp(t *testing.T) {
	cases := map[string]func(*fakeHostOps){
		"服务退出运行":   func(ops *fakeHostOps) { ops.crashes = map[string]bool{hostBuild: true} },
		"自动重启计数增加": func(ops *fakeHostOps) { ops.loops = map[string]bool{hostBroker: true} },
	}
	for name, arrange := range cases {
		t.Run(name, func(t *testing.T) {
			fx := newHostFixture(t)
			fx.ops.up[hostBuild], fx.ops.up[hostBroker] = true, true
			valid := hostAllEntries()
			fx.publishArchive(t, hostArchive(t, valid, valid))
			arrange(fx.ops)
			old := fx.seed(t)
			_, err := fx.run(t, hostReleaseOptions())
			if err == nil || !strings.Contains(err.Error(), "已恢复原版本") {
				t.Fatalf("错误为 %v，期望回退提示", err)
			}
			hostExpectFiles(t, fx, old, 0o755)
		})
	}
}

func TestHostInstallRollsBackWhenSetcapFails(t *testing.T) {
	fx := newHostFixture(t)
	old := fx.seed(t)
	valid := hostAllEntries()
	fx.publishArchive(t, hostArchive(t, valid, valid))
	fx.ops.getcapErr = errors.New("operation not permitted")
	_, err := fx.run(t, hostReleaseOptions())
	if err == nil || !strings.Contains(err.Error(), "已恢复原版本") {
		t.Fatalf("错误为 %v，期望回退提示", err)
	}
	hostExpectFiles(t, fx, old, 0o755)
}

func TestHostInstallFromLocalBundle(t *testing.T) {
	fx := newHostFixture(t)
	fx.ops.up[hostBuild], fx.ops.up[hostBroker] = true, true
	valid := hostAllEntries()
	archive := hostArchive(t, valid, valid)
	path := filepath.Join(t.TempDir(), "bundle.tar.gz")
	if err := os.WriteFile(path, archive, 0o600); err != nil {
		t.Fatal(err)
	}
	old := fx.seed(t)
	out, err := fx.run(t, hostOptions{bundle: path, digest: hostDigest(archive)})
	if err != nil {
		t.Fatal(err)
	}
	hostExpectFiles(t, fx, hostInstalledContents(), 0o755)
	if want := []string{hostBuild, hostBroker}; !reflect.DeepEqual(fx.ops.restarted, want) {
		t.Errorf("重启的服务为 %v，期望 %v", fx.ops.restarted, want)
	}
	if len(fx.ops.fetched)+len(fx.ops.pulled) != 0 {
		t.Errorf("本地压缩包模式仍访问了网络：下载 %v，拉取 %v", fx.ops.fetched, fx.ops.pulled)
	}
	if _, err := os.Stat(fx.paths.imageFile); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("本地压缩包模式不应改写镜像引用")
	}
	if !strings.Contains(out, "RUNTIME: note") {
		t.Errorf("输出缺少镜像引用未变化的提示：%s", out)
	}
	for name, data := range old {
		if got, _ := hostRead(t, filepath.Join(fx.paths.binDir, "prev", name)); got != string(data) {
			t.Errorf("备份目录中的 %s 为 %q，期望 %q", name, got, data)
		}
	}

	seed := fx.seed(t)
	if err := os.WriteFile(path, []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.run(t, hostOptions{bundle: path, digest: hostDigest(archive)}); err == nil || !strings.Contains(err.Error(), "--sha256 不符") {
		t.Fatalf("错误为 %v，期望摘要不符", err)
	}
	hostExpectFiles(t, fx, seed, 0o755)
}

func TestHostInstallRuntimeImage(t *testing.T) {
	writeRef := func(t *testing.T, fx *hostFixture, ref string) {
		t.Helper()
		if err := os.WriteFile(fx.paths.imageFile, []byte("SHIPMATE_AGENT_IMAGE="+ref+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	publish := func(t *testing.T, fx *hostFixture) {
		t.Helper()
		valid := hostAllEntries()
		fx.publishArchive(t, hostArchive(t, valid, valid))
	}

	t.Run("引用未变化时不拉取也不重启运行时", func(t *testing.T) {
		fx := newHostFixture(t)
		for _, unit := range []string{hostBuild, hostBroker, hostRuntimeUnit} {
			fx.ops.up[unit] = true
		}
		publish(t, fx)
		writeRef(t, fx, hostTestRef)
		out, err := fx.run(t, hostReleaseOptions())
		if err != nil {
			t.Fatal(err)
		}
		if len(fx.ops.pulled) != 0 || !reflect.DeepEqual(fx.ops.restarted, []string{hostBuild, hostBroker}) {
			t.Errorf("拉取 %v，重启 %v", fx.ops.pulled, fx.ops.restarted)
		}
		if !strings.Contains(out, "RUNTIME: keep") {
			t.Errorf("输出缺少镜像引用未变化的提示：%s", out)
		}
	})

	t.Run("拉取失败时不改写引用", func(t *testing.T) {
		fx := newHostFixture(t)
		publish(t, fx)
		writeRef(t, fx, hostOldRef)
		fx.ops.pullErr = errors.New("unknown manifest")
		old := fx.seed(t)
		if _, err := fx.run(t, hostReleaseOptions()); err == nil || !strings.Contains(err.Error(), "未安装任何内容") {
			t.Fatalf("错误为 %v，期望拉取失败", err)
		}
		hostExpectFiles(t, fx, old, 0o755)
		if _, err := os.Stat(filepath.Join(fx.paths.binDir, "prev")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("镜像拉取失败时不应替换或备份二进制")
		}
		if got, _ := hostRead(t, fx.paths.imageFile); !strings.Contains(got, hostOldRef) {
			t.Errorf("镜像引用被改写为 %q", got)
		}
	})

	t.Run("运行时未能稳定运行时恢复原引用", func(t *testing.T) {
		fx := newHostFixture(t)
		fx.ops.up[hostRuntimeUnit] = true
		publish(t, fx)
		writeRef(t, fx, hostOldRef)
		fx.ops.crashes = map[string]bool{hostRuntimeUnit: true}
		if _, err := fx.run(t, hostReleaseOptions()); err == nil || !strings.Contains(err.Error(), "已恢复原版本") {
			t.Fatalf("错误为 %v，期望恢复原镜像引用", err)
		}
		if got, _ := hostRead(t, fx.paths.imageFile); !strings.Contains(got, hostOldRef) {
			t.Errorf("镜像引用为 %q，期望保持 %s", got, hostOldRef)
		}
	})

	t.Run("运行时未运行时只写入引用", func(t *testing.T) {
		fx := newHostFixture(t)
		publish(t, fx)
		out, err := fx.run(t, hostReleaseOptions())
		if err != nil {
			t.Fatal(err)
		}
		if len(fx.ops.restarted) != 0 {
			t.Errorf("运行时未运行时仍重启了服务：%v", fx.ops.restarted)
		}
		if !strings.Contains(out, "bootstrap.sh --with-controlplane 启用") {
			t.Errorf("输出缺少启用提示：%s", out)
		}
	})
}
