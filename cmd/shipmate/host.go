package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/events"
	"github.com/Dailiduzhou/shipmate/internal/schema"
)

const (
	hostSourceRepo   = "Dailiduzhou/shipmate"
	hostManifestName = "manifest.json"
	hostRuntimeUnit  = "student-agent-runtime.service"

	hostBundleMaxBytes = 512 << 20
	hostBinaryMaxBytes = 256 << 20
)

var (
	errUsage          = errors.New("用法")
	hostTagPattern    = regexp.MustCompile(`^v[0-9A-Za-z][0-9A-Za-z._-]*$`)
	hostDigestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	hostImagePattern  = regexp.MustCompile(`^[a-z0-9][a-z0-9._/-]*@sha256:[0-9a-f]{64}$`)
)

var (
	hostBinaries          = []string{"broker", "buildexecd", "student-deployer", "student-notifier"}
	hostControlPlaneUnits = []string{"shipmate-buildexecd.service", "shipmate-broker.service"}
	hostBundleEntryNames  = append(slices.Clone(hostBinaries), hostManifestName)
)

type hostPaths struct {
	binDir, localBin, unitDir, imageFile string
}

func defaultHostPaths() hostPaths {
	return hostPaths{
		binDir:    "/opt/shipmate-rt/bin",
		localBin:  "/usr/local/bin",
		unitDir:   "/etc/systemd/system",
		imageFile: "/etc/student-app/agent-runtime-image",
	}
}

func (p hostPaths) target(name string) string {
	if name == "broker" || name == "buildexecd" {
		return filepath.Join(p.binDir, name)
	}
	return filepath.Join(p.localBin, name)
}

// hostOps 是安装过程依赖的宿主能力；入口之外的系统操作都经这里发起。
type hostOps interface {
	euid() int
	fetch(ctx context.Context, url string, maxBytes int64) ([]byte, error)
	pullImage(ctx context.Context, ref string) error
	setcap(path string) error
	getcap(path string) (string, error)
	restart(ctx context.Context, unit string) error
	active(ctx context.Context, unit string) (bool, error)
	restarts(ctx context.Context, unit string) (int, error)
}

type systemOps struct{}

func (systemOps) euid() int { return os.Geteuid() }

func (systemOps) fetch(ctx context.Context, url string, maxBytes int64) ([]byte, error) {
	client := &http.Client{Timeout: 10 * time.Minute, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 || req.URL.Scheme != "https" || req.URL.User != nil {
			return http.ErrUseLastResponse
		}
		return nil
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, errors.New("下载地址无效")
	}
	req.Header.Set("User-Agent", "shipmate-cli/1.0")
	res, err := client.Do(req)
	if err != nil {
		return nil, errors.New("无法连接发布地址")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("发布文件返回 HTTP %d", res.StatusCode)
	}
	return schema.ReadBounded(res.Body, maxBytes)
}

func systemctl(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, "systemctl", args...).Output()
}

func (systemOps) pullImage(ctx context.Context, ref string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	return exec.CommandContext(ctx, "docker", "pull", ref).Run()
}

func (systemOps) setcap(path string) error {
	return exec.Command("setcap", "cap_net_admin=ep", path).Run()
}

func (systemOps) getcap(path string) (string, error) {
	out, err := exec.Command("getcap", path).Output()
	return strings.TrimSpace(string(out)), err
}

func (systemOps) restart(ctx context.Context, unit string) error {
	_, err := systemctl(ctx, "restart", unit)
	return err
}

func (systemOps) active(ctx context.Context, unit string) (bool, error) {
	_, err := systemctl(ctx, "is-active", "--quiet", unit)
	if err == nil {
		return true, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return false, nil
	}
	return false, err
}

func (systemOps) restarts(ctx context.Context, unit string) (int, error) {
	out, err := systemctl(ctx, "show", "-p", "NRestarts", "--value", unit)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(out)))
}

type hostOptions struct {
	source, release, bundle, digest, image string
	dryRun                                 bool
}

type hostInstaller struct {
	paths                  hostPaths
	ops                    hostOps
	settle, poll, patience time.Duration
}

func newHostInstaller(paths hostPaths, ops hostOps) *hostInstaller {
	return &hostInstaller{paths: paths, ops: ops, settle: 12 * time.Second, poll: time.Second, patience: 15 * time.Second}
}

func (c *cli) hostInstall(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] != "install" {
		return fmt.Errorf("%w：用法 shipmate host install [--release 标签 | --bundle 压缩包 --sha256 摘要]", errUsage)
	}
	f := c.flags("host install")
	var o hostOptions
	f.StringVar(&o.source, "source-repo", hostSourceRepo, "发布仓库 owner/name")
	f.StringVar(&o.release, "release", "", "从 GitHub Release 安装的版本标签（如 v1.1.0）")
	f.StringVar(&o.bundle, "bundle", "", "本地控制面压缩包路径（主机无法访问 GitHub 时使用）")
	f.StringVar(&o.digest, "sha256", "", "--bundle 压缩包的 SHA-256，取自发布页 SHA256SUMS")
	f.StringVar(&o.image, "runtime-image", "", "运行时镜像引用（<镜像>@sha256:<摘要>），覆盖发布包里的引用")
	f.BoolVar(&o.dryRun, "dry-run", false, "只打印安装计划，不下载也不写入")
	if err := parse(f, args[1:]); err != nil {
		return err
	}
	switch {
	case (o.release == "") == (o.bundle == ""):
		return fmt.Errorf("%w：--release 与 --bundle 必须且只能指定一个", errUsage)
	case o.bundle != "" && o.digest == "":
		return fmt.Errorf("%w：--bundle 必须同时给出 --sha256", errUsage)
	case o.release != "" && !hostTagPattern.MatchString(o.release):
		return fmt.Errorf("%w：--release 标签只能包含字母、数字、.、_ 和 -，且以 v 开头", errUsage)
	case !validRepo(o.source):
		return fmt.Errorf("%w：--source-repo 需要 owner/name", errUsage)
	case o.digest != "" && !hostDigestPattern.MatchString(o.digest):
		return fmt.Errorf("%w：--sha256 必须是 64 位十六进制摘要", errUsage)
	case o.image != "" && !hostImagePattern.MatchString(o.image):
		return fmt.Errorf("%w：--runtime-image 必须形如 <镜像>@sha256:<64 位摘要>", errUsage)
	}
	return c.installHost(ctx, newHostInstaller(defaultHostPaths(), systemOps{}), o)
}

func (c *cli) installHost(ctx context.Context, inst *hostInstaller, o hostOptions) error {
	paths, ops := inst.paths, inst.ops
	if ops.euid() != 0 {
		return fmt.Errorf("%w：安装控制面二进制需要 root，请使用 sudo shipmate host install", errUsage)
	}
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		return fmt.Errorf("发布包不提供 %s 架构", runtime.GOARCH)
	}
	for _, unit := range hostControlPlaneUnits {
		if _, err := os.Stat(filepath.Join(paths.unitDir, unit)); err != nil {
			return fmt.Errorf("缺少 systemd 单元 %s，请先执行 scripts/bootstrap.sh --with-controlplane", unit)
		}
	}
	for _, dir := range []string{paths.binDir, paths.localBin} {
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			return fmt.Errorf("缺少安装目录 %s，请先执行 scripts/bootstrap.sh --with-controlplane", dir)
		}
	}
	asset := "shipmate-control-linux-" + runtime.GOARCH + ".tar.gz"
	// 只重启安装前就在运行的服务；未运行的服务保持管理员留下的状态。
	active, err := inst.runningUnits(ctx, hostControlPlaneUnits)
	if err != nil {
		return err
	}
	if o.dryRun {
		if o.release != "" {
			c.plan("下载 %s 下的 SHA256SUMS、%s 与 runtime-image.txt", hostReleaseURL(o.source, o.release), asset)
		} else {
			c.plan("读取本地控制面压缩包 %s 并核对 SHA-256 %s", o.bundle, o.digest)
		}
		c.plan("校验包内每个文件与 manifest.json 记录的摘要")
		c.plan("备份现有二进制到 %s", filepath.Join(paths.binDir, "prev"))
		for _, name := range hostBinaries {
			c.plan("安装 %s (0755 root:root)", paths.target(name))
		}
		c.plan("setcap cap_net_admin=ep %s", paths.target("buildexecd"))
		c.plan(restartPlan(active))
		if o.release != "" || o.image != "" {
			c.plan("拉取运行时镜像并把引用写入 %s", paths.imageFile)
		} else {
			c.plan("运行时镜像引用 %s 保持不变（本地压缩包不含镜像引用）", paths.imageFile)
		}
		return nil
	}

	var archive []byte
	image := o.image
	if o.release != "" {
		base := hostReleaseURL(o.source, o.release)
		sums, err := ops.fetch(ctx, base+"SHA256SUMS", 1<<20)
		if err != nil {
			return fmt.Errorf("下载 SHA256SUMS 失败：%w", err)
		}
		want, err := hostSumsFor(sums, asset)
		if err != nil {
			return err
		}
		archive, err = ops.fetch(ctx, base+asset, hostBundleMaxBytes)
		if err != nil {
			return fmt.Errorf("下载控制面压缩包失败：%w", err)
		}
		if hostDigest(archive) != want {
			return errors.New("控制面压缩包的摘要与 SHA256SUMS 不符，未安装任何文件")
		}
		if image == "" {
			ref, err := ops.fetch(ctx, base+"runtime-image.txt", 4096)
			if err != nil {
				return fmt.Errorf("下载 runtime-image.txt 失败：%w", err)
			}
			image = strings.TrimSpace(string(ref))
		}
	} else {
		info, err := os.Stat(o.bundle)
		if err != nil {
			return fmt.Errorf("无法读取压缩包 %s", o.bundle)
		}
		if info.Size() > hostBundleMaxBytes {
			return errors.New("压缩包超过 512 MiB 上限")
		}
		if archive, err = os.ReadFile(o.bundle); err != nil {
			return fmt.Errorf("无法读取压缩包 %s", o.bundle)
		}
		if hostDigest(archive) != o.digest {
			return errors.New("控制面压缩包的摘要与 --sha256 不符，未安装任何文件")
		}
	}
	if o.release != "" && !hostImagePattern.MatchString(image) {
		return errors.New("Release 的 runtime-image.txt 不是有效的镜像引用（须为 <镜像>@sha256:<64 位摘要>）")
	}

	stage, err := os.MkdirTemp(paths.binDir, ".shipmate-install-")
	if err != nil {
		return errors.New("无法在控制面目录创建暂存目录")
	}
	defer os.RemoveAll(stage)
	version, err := stageHostBundle(archive, stage)
	if err != nil {
		return fmt.Errorf("控制面压缩包无效：%w", err)
	}

	existed, err := backupHostBinaries(paths)
	if err != nil {
		return err
	}
	// 替换开始后的任何失败都把原二进制放回去。
	undo := func(err error) error {
		if restoreErr := inst.restore(existed, active); restoreErr != nil {
			return fmt.Errorf("%v；恢复原二进制失败：%v", err, restoreErr)
		}
		return fmt.Errorf("%v，已恢复原二进制", err)
	}
	for _, name := range hostBinaries {
		data, err := os.ReadFile(filepath.Join(stage, name))
		if err == nil {
			err = events.AtomicWriteFile(paths.target(name), data, 0o755)
		}
		if err != nil {
			return undo(fmt.Errorf("安装 %s 失败：%v", paths.target(name), err))
		}
		c.plan("安装 %s", paths.target(name))
	}
	if err := inst.grantNetAdmin(); err != nil {
		return undo(err)
	}
	if len(active) == 0 {
		fmt.Fprintf(c.out, "UNIT: note  控制面服务未在运行，未重启（启用命令：systemctl enable --now %s）\n", strings.Join(hostControlPlaneUnits, " "))
	} else if err := inst.restartStable(ctx, active); err != nil {
		return undo(err)
	}
	if err := c.installRuntimeImage(ctx, inst, image); err != nil {
		return err
	}
	fmt.Fprintf(c.out, "HOST: ok    控制面 %s 已安装\n", version)
	return nil
}

func (c *cli) plan(format string, args ...any) {
	fmt.Fprintf(c.out, "PLAN: "+format+"\n", args...)
}

func restartPlan(units []string) string {
	if len(units) == 0 {
		return "控制面服务当前未运行，不重启"
	}
	return "重启 " + strings.Join(units, " 与 ") + " 并确认稳定运行"
}

func (inst *hostInstaller) runningUnits(ctx context.Context, units []string) ([]string, error) {
	var running []string
	for _, unit := range units {
		up, err := inst.ops.active(ctx, unit)
		if err != nil {
			return nil, err
		}
		if up {
			running = append(running, unit)
		}
	}
	return running, nil
}

func hostReleaseURL(source, tag string) string {
	return "https://github.com/" + source + "/releases/download/" + tag + "/"
}

func hostDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func hostSumsFor(sums []byte, name string) (string, error) {
	found := ""
	for _, line := range strings.Split(string(sums), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			continue
		}
		digest, file, ok := strings.Cut(line, " ")
		if !ok || !hostDigestPattern.MatchString(digest) {
			return "", errors.New("SHA256SUMS 格式无效")
		}
		if strings.TrimLeft(file, " *") != name {
			continue
		}
		if found != "" {
			return "", fmt.Errorf("SHA256SUMS 中 %s 重复出现", name)
		}
		found = digest
	}
	if found == "" {
		return "", fmt.Errorf("SHA256SUMS 中没有 %s", name)
	}
	return found, nil
}

func stageHostBundle(archive []byte, dir string) (string, error) {
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return "", err
	}
	staged := map[string]string{}
	tr := tar.NewReader(gz)
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", err
		}
		if !slices.Contains(hostBundleEntryNames, header.Name) || (header.Typeflag != tar.TypeReg && header.Typeflag != tar.TypeRegA) {
			return "", fmt.Errorf("条目 %q 不是受支持的普通文件", header.Name)
		}
		if _, dup := staged[header.Name]; dup {
			return "", fmt.Errorf("条目 %q 重复", header.Name)
		}
		file, err := os.OpenFile(filepath.Join(dir, header.Name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
		if err != nil {
			return "", err
		}
		hash := sha256.New()
		size, copyErr := io.Copy(io.MultiWriter(file, hash), io.LimitReader(tr, hostBinaryMaxBytes+1))
		if copyErr == nil && size > hostBinaryMaxBytes {
			copyErr = fmt.Errorf("条目 %q 超过 256 MiB", header.Name)
		}
		if copyErr == nil {
			copyErr = file.Sync()
		}
		if closeErr := file.Close(); copyErr == nil {
			copyErr = closeErr
		}
		if copyErr != nil {
			return "", copyErr
		}
		staged[header.Name] = hex.EncodeToString(hash.Sum(nil))
	}
	manifestBytes, err := os.ReadFile(filepath.Join(dir, hostManifestName))
	if err != nil {
		return "", errors.New("缺少 manifest.json")
	}
	manifest, err := schema.DecodeStrict[hostManifest](bytes.NewReader(manifestBytes), 1<<20, "")
	if err != nil {
		return "", errors.New("manifest.json 无效")
	}
	for _, name := range hostBinaries {
		if staged[name] == "" || !hostDigestPattern.MatchString(manifest.Files[name]) || staged[name] != manifest.Files[name] {
			return "", fmt.Errorf("%s 缺失或与 manifest.json 记录的摘要不符", name)
		}
	}
	if manifest.Version == "" {
		return "", errors.New("manifest.json 缺少 version")
	}
	return manifest.Version, nil
}

type hostManifest struct {
	Version string            `json:"version"`
	Files   map[string]string `json:"files"`
}

func backupHostBinaries(paths hostPaths) (map[string]bool, error) {
	prev := filepath.Join(paths.binDir, "prev")
	if err := os.MkdirAll(prev, 0o755); err != nil {
		return nil, errors.New("无法创建备份目录")
	}
	if err := os.Chmod(prev, 0o755); err != nil {
		return nil, errors.New("无法设置备份目录权限")
	}
	existed := map[string]bool{}
	for _, name := range hostBinaries {
		old, err := os.ReadFile(paths.target(name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("无法读取现有的 %s", paths.target(name))
		}
		if err := events.AtomicWriteFile(filepath.Join(prev, name), old, 0o755); err != nil {
			return nil, fmt.Errorf("备份 %s 失败", paths.target(name))
		}
		existed[name] = true
	}
	return existed, nil
}

func (inst *hostInstaller) grantNetAdmin() error {
	path := inst.paths.target("buildexecd")
	if err := inst.ops.setcap(path); err != nil {
		return fmt.Errorf("为 %s 设置网络权限失败", path)
	}
	got, err := inst.ops.getcap(path)
	if err != nil || got != path+" cap_net_admin=ep" {
		return fmt.Errorf("%s 的网络权限未生效", path)
	}
	return nil
}

func (inst *hostInstaller) restore(existed map[string]bool, units []string) error {
	prev := filepath.Join(inst.paths.binDir, "prev")
	for _, name := range hostBinaries {
		target := inst.paths.target(name)
		if !existed[name] {
			if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			continue
		}
		data, err := os.ReadFile(filepath.Join(prev, name))
		if err == nil {
			err = events.AtomicWriteFile(target, data, 0o755)
		}
		if err != nil {
			return err
		}
	}
	if existed["buildexecd"] {
		if err := inst.ops.setcap(inst.paths.target("buildexecd")); err != nil {
			return err
		}
	}
	ctx := context.Background()
	for _, unit := range units {
		if err := inst.ops.restart(ctx, unit); err != nil {
			return err
		}
	}
	return nil
}

// restartStable 重启一组单元并确认它们保持运行：Type=simple 的单元在进程崩溃前一直显示
// active，自动重启要过一个重启间隔才显形，所以重启后先等 active，再观察 settle 这段时间内
// 单元仍 active 且自动重启计数没有增加。
func (inst *hostInstaller) restartStable(ctx context.Context, units []string) error {
	for _, unit := range units {
		if err := inst.ops.restart(ctx, unit); err != nil {
			return fmt.Errorf("重启 %s 失败", unit)
		}
	}
	for _, unit := range units {
		if err := inst.waitStable(ctx, unit); err != nil {
			return err
		}
	}
	return nil
}

func (inst *hostInstaller) waitStable(ctx context.Context, unit string) error {
	deadline := time.Now().Add(inst.patience)
	for {
		active, err := inst.ops.active(ctx, unit)
		if err != nil {
			return err
		}
		if active {
			break
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("%s 重启后未能进入运行状态", unit)
		}
		time.Sleep(inst.poll)
	}
	before, err := inst.ops.restarts(ctx, unit)
	if err != nil {
		return err
	}
	time.Sleep(inst.settle)
	active, err := inst.ops.active(ctx, unit)
	if err != nil {
		return err
	}
	after, err := inst.ops.restarts(ctx, unit)
	if err != nil {
		return err
	}
	if !active || after != before {
		return fmt.Errorf("%s 重启后未能保持运行", unit)
	}
	return nil
}

func (c *cli) installRuntimeImage(ctx context.Context, inst *hostInstaller, image string) error {
	paths := inst.paths
	if image == "" {
		fmt.Fprintf(c.out, "RUNTIME: note 未提供运行时镜像引用，%s 保持不变\n", paths.imageFile)
		return nil
	}
	current, err := os.ReadFile(paths.imageFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("无法读取 %s", paths.imageFile)
	}
	if hostImageRef(current) == image {
		fmt.Fprintf(c.out, "RUNTIME: keep 运行时镜像引用未变化（%s）\n", paths.imageFile)
		return nil
	}
	if err := inst.ops.pullImage(ctx, image); err != nil {
		return fmt.Errorf("拉取运行时镜像 %s 失败，未改写镜像引用", image)
	}
	wasActive := false
	if _, err := os.Stat(filepath.Join(paths.unitDir, hostRuntimeUnit)); err == nil {
		if wasActive, err = inst.ops.active(context.Background(), hostRuntimeUnit); err != nil {
			return err
		}
	}
	if err := events.AtomicWriteFile(paths.imageFile, []byte("SHIPMATE_AGENT_IMAGE="+image+"\n"), 0o600); err != nil {
		return fmt.Errorf("写入 %s 失败", paths.imageFile)
	}
	c.plan("写入运行时镜像引用 %s", paths.imageFile)
	if !wasActive {
		fmt.Fprintf(c.out, "RUNTIME: note 镜像引用已写入；运行时服务当前未运行，执行 scripts/bootstrap.sh --with-controlplane 启用\n")
		return nil
	}
	if err := inst.restartStable(ctx, []string{hostRuntimeUnit}); err != nil {
		if current == nil {
			os.Remove(paths.imageFile)
		} else {
			events.AtomicWriteFile(paths.imageFile, current, 0o600)
		}
		inst.ops.restart(context.Background(), hostRuntimeUnit)
		return fmt.Errorf("%v，已恢复原镜像引用", err)
	}
	fmt.Fprintf(c.out, "RUNTIME: ok   Agent 运行时已切换到 %s\n", image)
	return nil
}

func hostImageRef(content []byte) string {
	line := strings.TrimSpace(string(content))
	return strings.TrimSpace(strings.TrimPrefix(line, "SHIPMATE_AGENT_IMAGE="))
}
