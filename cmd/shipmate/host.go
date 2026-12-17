package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"debug/elf"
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
	"syscall"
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
	binDir, localBin, unitDir, imageFile, lockFile string
}

func defaultHostPaths() hostPaths {
	return hostPaths{
		binDir:    "/opt/shipmate-rt/bin",
		localBin:  "/usr/local/bin",
		unitDir:   "/etc/systemd/system",
		imageFile: "/etc/student-app/agent-runtime-image",
		lockFile:  "/opt/shipmate-rt/.host-install.lock",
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

// active 只把 is-active 明确表示“未运行”的退出码 3 当作未运行；其他失败（如 systemctl
// 不存在、单元文件损坏）原样返回，避免把查询失败当成服务未运行而跳过重启和健康检查。
func (systemOps) active(ctx context.Context, unit string) (bool, error) {
	_, err := systemctl(ctx, "is-active", "--quiet", unit)
	if err == nil {
		return true, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 3 {
		return false, nil
	}
	return false, err
}

// lockHostInstall 取得宿主级安装锁；锁被其他安装进程持有时不等待，直接报错。
func lockHostInstall(path string) (func(), error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("无法打开安装锁 %s", path)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errors.New("另一个 shipmate host install 正在运行")
		}
		return nil, fmt.Errorf("无法取得安装锁 %s", path)
	}
	return func() {
		syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
		file.Close()
	}, nil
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
	lock                   func() (func(), error)
	settle, poll, patience time.Duration
}

func newHostInstaller(paths hostPaths, ops hostOps) *hostInstaller {
	return &hostInstaller{paths: paths, ops: ops, lock: func() (func(), error) { return lockHostInstall(paths.lockFile) },
		settle: 12 * time.Second, poll: time.Second, patience: 15 * time.Second}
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
	case o.release != "" && o.digest != "":
		return fmt.Errorf("%w：--sha256 仅用于 --bundle，不能与 --release 同时指定", errUsage)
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
	if o.dryRun {
		return c.planHostInstall(ctx, inst, o, asset)
	}

	archive, image, err := fetchHostInstall(ctx, ops, o, asset)
	if err != nil {
		return err
	}

	// 从采集服务状态到安装或回滚结束全程持锁；锁冲突时不改写任何文件。
	release, err := inst.lock()
	if err != nil {
		return err
	}
	defer release()

	stage, err := os.MkdirTemp(paths.binDir, ".shipmate-install-")
	if err != nil {
		return errors.New("无法在控制面目录创建暂存目录")
	}
	defer os.RemoveAll(stage)
	version, err := stageHostBundle(archive, stage)
	if err != nil {
		return fmt.Errorf("控制面压缩包无效：%w", err)
	}

	// 只重启安装前就在运行的服务；未运行的服务保持管理员留下的状态。
	active, err := inst.runningUnits(ctx, hostControlPlaneUnits)
	if err != nil {
		return err
	}
	runtimeUp, err := inst.runningUnits(ctx, []string{hostRuntimeUnit})
	if err != nil {
		return err
	}
	imageBefore, err := os.ReadFile(paths.imageFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("无法读取 %s", paths.imageFile)
	}
	imageChanged := image != "" && hostImageRef(imageBefore) != image

	// 替换文件之前先把镜像拉到本机；拉取失败时主机没有任何变化。
	if imageChanged {
		if err := ops.pullImage(ctx, image); err != nil {
			return fmt.Errorf("拉取运行时镜像 %s 失败，未安装任何内容", image)
		}
	}

	existed, err := backupHostBinaries(paths)
	if err != nil {
		return err
	}
	// 替换开始后的任何失败都把原二进制、原镜像引用和原服务状态整体放回去。
	undo := func(cause error) error {
		if restoreErr := inst.restore(ctx, existed, imageBefore, restartUnits(active, imageChanged, runtimeUp)); restoreErr != nil {
			return errors.Join(cause, restoreErr)
		}
		return fmt.Errorf("%v，已恢复原版本", cause)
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
	if imageChanged {
		if err := events.AtomicWriteFile(paths.imageFile, []byte("SHIPMATE_AGENT_IMAGE="+image+"\n"), 0o600); err != nil {
			return undo(fmt.Errorf("写入 %s 失败：%v", paths.imageFile, err))
		}
		c.plan("写入运行时镜像引用 %s", paths.imageFile)
	}
	switch units := restartUnits(active, imageChanged, runtimeUp); {
	case len(units) > 0:
		if err := inst.restartStable(ctx, units); err != nil {
			return undo(err)
		}
	case len(active) == 0:
		fmt.Fprintf(c.out, "UNIT: note  控制面服务未在运行，未重启（启用命令：systemctl enable --now %s）\n", strings.Join(hostControlPlaneUnits, " "))
	}
	if image == "" {
		fmt.Fprintf(c.out, "RUNTIME: note 未提供运行时镜像引用，%s 保持不变\n", paths.imageFile)
	} else if !imageChanged {
		fmt.Fprintf(c.out, "RUNTIME: keep 运行时镜像引用未变化（%s）\n", paths.imageFile)
	} else if len(runtimeUp) == 0 {
		fmt.Fprintf(c.out, "RUNTIME: note 镜像引用已写入；运行时服务当前未运行，执行 scripts/bootstrap.sh --with-controlplane 启用\n")
	} else {
		fmt.Fprintf(c.out, "RUNTIME: ok   Agent 运行时已切换到 %s\n", image)
	}
	fmt.Fprintf(c.out, "HOST: ok    控制面 %s 已安装\n", version)
	return nil
}

func (c *cli) planHostInstall(ctx context.Context, inst *hostInstaller, o hostOptions, asset string) error {
	active, err := inst.runningUnits(ctx, hostControlPlaneUnits)
	if err != nil {
		return err
	}
	if o.release != "" {
		c.plan("下载 %s 下的 SHA256SUMS、%s 与 runtime-image.txt", hostReleaseURL(o.source, o.release), asset)
	} else {
		c.plan("读取本地控制面压缩包 %s 并核对 SHA-256 %s", o.bundle, o.digest)
	}
	c.plan("校验包内每个文件的目标架构与 manifest.json 记录的摘要")
	c.plan("备份现有二进制到 %s", filepath.Join(inst.paths.binDir, "prev"))
	for _, name := range hostBinaries {
		c.plan("安装 %s (0755 root:root)", inst.paths.target(name))
	}
	c.plan("setcap cap_net_admin=ep %s", inst.paths.target("buildexecd"))
	c.plan(restartPlan(active))
	if o.release != "" || o.image != "" {
		c.plan("拉取运行时镜像并把引用写入 %s", inst.paths.imageFile)
	} else {
		c.plan("运行时镜像引用 %s 保持不变（本地压缩包不含镜像引用）", inst.paths.imageFile)
	}
	return nil
}

// fetchHostInstall 取得并校验安装包；Release 模式同时带回运行时镜像引用。
func fetchHostInstall(ctx context.Context, ops hostOps, o hostOptions, asset string) ([]byte, string, error) {
	image := o.image
	var archive []byte
	if o.release != "" {
		base := hostReleaseURL(o.source, o.release)
		sums, err := ops.fetch(ctx, base+"SHA256SUMS", 1<<20)
		if err != nil {
			return nil, "", fmt.Errorf("下载 SHA256SUMS 失败：%w", err)
		}
		want, err := hostSumsFor(sums, asset)
		if err != nil {
			return nil, "", err
		}
		if archive, err = ops.fetch(ctx, base+asset, hostBundleMaxBytes); err != nil {
			return nil, "", fmt.Errorf("下载控制面压缩包失败：%w", err)
		}
		if hostDigest(archive) != want {
			return nil, "", errors.New("控制面压缩包的摘要与 SHA256SUMS 不符，未安装任何文件")
		}
		if image == "" {
			ref, err := ops.fetch(ctx, base+"runtime-image.txt", 4096)
			if err != nil {
				return nil, "", fmt.Errorf("下载 runtime-image.txt 失败：%w", err)
			}
			image = strings.TrimSpace(string(ref))
		}
		if !hostImagePattern.MatchString(image) {
			return nil, "", errors.New("Release 的 runtime-image.txt 不是有效的镜像引用（须为 <镜像>@sha256:<64 位摘要>）")
		}
		return archive, image, nil
	}
	info, err := os.Stat(o.bundle)
	if err != nil {
		return nil, "", fmt.Errorf("无法读取压缩包 %s", o.bundle)
	}
	if info.Size() > hostBundleMaxBytes {
		return nil, "", errors.New("压缩包超过 512 MiB 上限")
	}
	if archive, err = os.ReadFile(o.bundle); err != nil {
		return nil, "", fmt.Errorf("无法读取压缩包 %s", o.bundle)
	}
	if hostDigest(archive) != o.digest {
		return nil, "", errors.New("控制面压缩包的摘要与 --sha256 不符，未安装任何文件")
	}
	return archive, image, nil
}

// restartUnits 列出安装后需要重启并确认稳定运行的服务：安装前在运行的控制面服务，
// 以及镜像引用变化时安装前在运行的 Agent 运行时。
func restartUnits(active []string, imageChanged bool, runtimeUp []string) []string {
	units := slices.Clone(active)
	if imageChanged && len(runtimeUp) > 0 {
		units = append(units, hostRuntimeUnit)
	}
	return units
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
			return nil, fmt.Errorf("查询 %s 运行状态失败：%w", unit, err)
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
		if header.Name != hostManifestName {
			if err := hostFileArch(filepath.Join(dir, header.Name), runtime.GOARCH); err != nil {
				return "", fmt.Errorf("%s %v", header.Name, err)
			}
		}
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

// restore 把原二进制、原镜像引用和原服务状态整体放回去。任何一步失败都保留在返回的错误里；
// 文件没有全部恢复时不重启服务，避免用新旧混合的文件启动。
func (inst *hostInstaller) restore(ctx context.Context, existed map[string]bool, imageBefore []byte, units []string) error {
	paths := inst.paths
	var errs []error
	prev := filepath.Join(paths.binDir, "prev")
	for _, name := range hostBinaries {
		target := paths.target(name)
		if !existed[name] {
			if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("移除 %s 失败：%w", target, err))
			}
			continue
		}
		data, err := os.ReadFile(filepath.Join(prev, name))
		if err == nil {
			err = events.AtomicWriteFile(target, data, 0o755)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("恢复 %s 失败：%w", target, err))
		}
	}
	if existed["buildexecd"] {
		if err := inst.grantNetAdmin(); err != nil {
			errs = append(errs, err)
		}
	}
	if imageBefore == nil {
		if err := os.Remove(paths.imageFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("移除 %s 失败：%w", paths.imageFile, err))
		}
	} else if err := events.AtomicWriteFile(paths.imageFile, imageBefore, 0o600); err != nil {
		errs = append(errs, fmt.Errorf("恢复 %s 失败：%w", paths.imageFile, err))
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	for _, unit := range units {
		if err := inst.restartStable(ctx, []string{unit}); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// restartStable 重启一组单元并确认它们保持运行：Type=simple 的单元在进程崩溃前一直显示
// active，自动重启要过一个重启间隔才显形，所以重启后先等 active，再观察 settle 这段时间内
// 单元仍 active 且自动重启计数没有增加。
func (inst *hostInstaller) restartStable(ctx context.Context, units []string) error {
	for _, unit := range units {
		if err := inst.ops.restart(ctx, unit); err != nil {
			return fmt.Errorf("重启 %s 失败：%w", unit, err)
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

func hostImageRef(content []byte) string {
	line := strings.TrimSpace(string(content))
	return strings.TrimSpace(strings.TrimPrefix(line, "SHIPMATE_AGENT_IMAGE="))
}

// hostFileArch 核对可执行文件的处理器架构与宿主一致。
func hostFileArch(path, goarch string) error {
	file, err := elf.Open(path)
	if err != nil {
		return errors.New("不是有效的可执行文件")
	}
	defer file.Close()
	want := elf.EM_X86_64
	if goarch == "arm64" {
		want = elf.EM_AARCH64
	}
	if file.Machine != want {
		return fmt.Errorf("目标架构为 %s，与宿主 %s 不符", file.Machine, goarch)
	}
	return nil
}
