//go:build linux

package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// 隔离链建立失败的显式退出码（父进程据此翻译为 ErrIsolationSetup）。
const (
	hostCABundle  = "/etc/ssl/certs/ca-certificates.crt"
	sandboxCAPath = "/run/ca-certificates.crt"
)

const (
	childExitUnshareFailed = 66
	childExitMapFailed     = 67
	childExitMountFailed   = 68
	childExitLimitFailed   = 69
	childExitExecFailed    = 70
	childSetupFailPrefix   = "SBXSETUPFAIL:"
)

// childCfg 是父进程与隔离子进程之间的完整装配指令（临时文件 0600，一次性消费）。
type childCfg struct {
	Rootfs          string     `json:"rootfs"`
	Workspace       string     `json:"workspace"`
	Mounts          []string   `json:"mounts"`
	ProbeSrc        string     `json:"probe_src"`
	Argv            []string   `json:"argv"`
	Env             []string   `json:"env"`
	UID             int        `json:"uid"`
	GID             int        `json:"gid"`
	Limits          ExecBudget `json:"limits"`
	EgressProxyAddr string     `json:"egress_proxy_addr,omitempty"`
	EgressPeer      string     `json:"egress_peer,omitempty"`
	EgressIP        string     `json:"egress_ip,omitempty"`
	EgressGateway   string     `json:"egress_gateway,omitempty"`
}

// noNewPrivsAttr 为 PR_SET_NO_NEW_PRIVS（linux 稳定 ABI，Go syscall 未导出）。
const (
	noNewPrivsAttr  = 38
	prSetDumpable   = 4
	dumpableDefault = 0
	dumpableEnabled = 1
)

var (
	noNewPrivsOnce sync.Once
	noNewPrivsErr  error
	dumpableOnce   sync.Once
	dumpableErr    error
)

// ensureNoNewPrivs 设置 no_new_privs。仅在沙箱子进程内、exec 目标程序前调用：
// 父进程设置会随 fork 继承给宿主侧 rootlesskit，使其 setuid newuidmap 无法提权，
// 表现为 "write to uid_map failed: Operation not permitted"，BuildKit 无法启动。
func ensureNoNewPrivs() error {
	_, _, errno := syscall.RawSyscall6(syscall.SYS_PRCTL, noNewPrivsAttr, 1, 0, 0, 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

// ensureDumpable 恢复进程 dumpable 状态（PR_SET_DUMPABLE=1）：exec 带文件能力
// （cap_net_admin=ep）的二进制会把进程标记为 SUID_DUMP_DISABLE（同 setuid 二进制），
// 此时 Go 的 forkAndExecInChild 由父进程 open 子进程 /proc/<pid>/uid_map 写映射，
// procfs 的 ptrace/dumpability 检查直接 EACCES（表现为 "fork/exec ...: permission
// denied"）；复位后父进程可正常写 uid_map/gid_map。进程级属性、一次性设置。
// 权衡说明：daemon 因此允许 core dump（受宿主 core_pattern 与专用非特权账号约束），
// 换取 userns 单映射 spawn 可用；沙箱子进程的能力仍仅来自自身 userns。
func ensureDumpable() error {
	dumpableOnce.Do(func() {
		_, _, errno := syscall.RawSyscall6(syscall.SYS_PRCTL, prSetDumpable, dumpableEnabled, 0, 0, 0, 0)
		if errno != 0 {
			dumpableErr = errno
		}
	})
	return dumpableErr
}

// ---- 内核能力探测 ----

var isolationProbeOnce atomic.Value

// platformIsolationAvailable 实测本机内核是否支持受控隔离原语
// （非特权 user namespace + uid_map + tmpfs + chroot）。结论进程内缓存；
// 不支持即 ErrUnsupportedPlatform（Fail-Closed，绝不降级明跑）。
func platformIsolationAvailable(childBin string) error {
	if runtime.GOOS != "linux" {
		return fmt.Errorf("%w: local backend requires linux", ErrUnsupportedPlatform)
	}
	if v := isolationProbeOnce.Load(); v != nil {
		if err, ok := v.(error); ok {
			return err
		}
		return nil
	}
	err := probeIsolationKernel(childBin)
	if err != nil {
		isolationProbeOnce.Store(err)
	} else {
		// atomic.Value 禁存 nil：成功以非 error 哨兵缓存
		isolationProbeOnce.Store(struct{}{})
	}
	return err
}

func probeIsolationKernel(childBin string) error {
	self := childBin
	if self == "" {
		exe, err := os.Executable()
		if err != nil {
			return fmt.Errorf("resolve executable: %w", err)
		}
		self = exe
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.Command(self, "__sbx-child", "__probe__")
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	// 命名空间在 clone 时建立（非进程内 unshare）：Go runtime 多线程下
	// unshare(CLONE_NEWNET) 恒 EINVAL，clone 时分配新 ns 不受此限制；
	// uid/gid 映射由 Go forkExec 在单线程子进程内写入。
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:    true,
		Cloneflags: syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS | syscall.CLONE_NEWNET | syscall.CLONE_NEWIPC | syscall.CLONE_NEWUTS,
		// 单映射 0<-调用者：userns 内 uid 0 为虚拟 root（宿主侧即调用者普通用户，
		// 无真实特权；clone 后 setgroups deny 使沙箱进程无宿主补充组，docker.sock
		// 等组授权资源不可达）。装配（挂载/chroot）需要 userns 内 CAP_SYS_ADMIN，
		// 由虚拟 root 持有；非 0 单映射（如 10001）exec 后丢失 caps 无法挂载。
		UidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
		GidMappingsEnableSetgroups: false,
	}
	if err := ensureDumpable(); err != nil {
		return fmt.Errorf("%w: probe dumpable: %v", ErrUnsupportedPlatform, err)
	}
	res, err := RunCaptured(ctx, cmd, ExecBudget{WallClock: 10 * time.Second, OutputCapBytes: 16 * 1024})
	if err != nil {
		return fmt.Errorf("%w: probe exec: %v", ErrUnsupportedPlatform, err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%w: probe exit=%d: %s",
			ErrUnsupportedPlatform, res.ExitCode, sanitizeLine(strings.TrimSpace(string(res.Stderr))))
	}
	return nil
}

// ---- 父进程侧：驱动一次隔离区执行 ----

func runSandboxChild(ctx context.Context, in *localInstance, argv []string, budget ExecBudget) (ExecResult, error) {
	if budget.WallClock <= 0 {
		budget = DefaultExecBudget()
	}
	self := in.prov.cfg.ChildBinary
	if self == "" {
		exe, err := os.Executable()
		if err != nil {
			return ExecResult{}, err
		}
		self = exe
	}
	env, err := BuildSandboxEnv("/tmp", in.env)
	if err != nil {
		return ExecResult{}, err
	}
	// 受控出口：宿主侧建立 veth 单点链路 + 白名单 egress 代理（EgressHandler），
	// 并把代理地址注入隔离进程环境。代理变量由守护端控制面生成（不经请求体），
	// envpolicy 对请求键的代理拒绝仍然有效。
	var egress *egressLink
	var egressStop func()
	if in.prov.cfg.EgressHandler != nil {
		egress, egressStop, err = setupEgressLink(ctx, in.prov.cfg.EgressHandler)
		if err != nil {
			return ExecResult{}, fmt.Errorf("sandbox egress setup: %w", err)
		}
		defer egressStop()
		env = append(env, sandboxEgressEnv(egress.proxyAddr)...)
	}
	cfg := childCfg{
		Rootfs:          in.rootfs,
		Workspace:       in.workspace,
		Mounts:          append([]string{}, in.mounts...),
		ProbeSrc:        self,
		Argv:            argv,
		Env:             env,
		UID:             sandboxUID,
		GID:             sandboxGID,
		Limits:          budget,
		EgressProxyAddr: egressProxyAddrOf(egress),
		EgressPeer:      egressPeerOf(egress),
		EgressIP:        egressIPOf(egress),
		EgressGateway:   egressGatewayOf(egress),
	}
	raw, err := encodeJSON(cfg)
	if err != nil {
		return ExecResult{}, err
	}
	cfgPath := filepath.Join(in.dir, fmt.Sprintf("child-%d.json", time.Now().UnixNano()))
	if err := AtomicWriteFile(cfgPath, raw, 0o600); err != nil {
		return ExecResult{}, err
	}
	defer os.Remove(cfgPath)

	cmd := exec.Command(self, "__sbx-child", cfgPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:                    true,
		Cloneflags:                 syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS | syscall.CLONE_NEWNET | syscall.CLONE_NEWIPC | syscall.CLONE_NEWUTS,
		UidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
		GidMappingsEnableSetgroups: false,
	}
	if err := ensureDumpable(); err != nil {
		return ExecResult{}, fmt.Errorf("sandbox dumpable: %w", err)
	}

	// egress 同步管道：父进程把 peer 移入子 netns 后写 1 字节，子进程读到才
	// 配置地址/路由（避免父进程移动尚未完成时子进程抢先配置的竞态）。
	var syncWriter *os.File
	if egress != nil {
		var syncReader *os.File
		syncReader, syncWriter, err = os.Pipe()
		if err != nil {
			return ExecResult{}, fmt.Errorf("egress sync pipe: %w", err)
		}
		defer syncReader.Close()
		defer syncWriter.Close()
		// 子进程拿到管道读端（fd 3）等待父进程移动 peer 后的同步字节；
		// 写端留在父进程侧（hook 中写入）。
		cmd.ExtraFiles = []*os.File{syncReader}
	}

	var hookErr error
	var livePid int
	res, rerr := RunCapturedWithStartHook(ctx, cmd, budget, func(pid int) {
		livePid = pid
		in.liveMu.Lock()
		in.liveCmds[pid] = struct{}{}
		in.liveMu.Unlock()
		if werr := writeRunFile(in.dir, pid, argv[0]); werr != nil {
			hookErr = werr
		}
		if egress != nil {
			if werr := nlLinkSetNs(egress.peerIface, pid); werr != nil {
				hookErr = fmt.Errorf("move egress peer into sandbox netns: %w", werr)
				_ = syncWriter.Close()
				return
			}
			if _, werr := syncWriter.Write([]byte{1}); werr != nil {
				hookErr = fmt.Errorf("egress sync signal: %w", werr)
			}
		}
	})
	if livePid != 0 {
		in.liveMu.Lock()
		delete(in.liveCmds, livePid)
		in.liveMu.Unlock()
		_ = os.Remove(runFilePath(in.dir, livePid))
	}
	if hookErr != nil {
		return res, hookErr
	}
	if rerr != nil {
		if errors.Is(rerr, syscall.EPERM) || errors.Is(rerr, syscall.EINVAL) {
			return res, fmt.Errorf("%w: spawn isolation: %v", ErrUnsupportedPlatform, rerr)
		}
		return res, rerr
	}
	if err := childSetupFailure(res.ExitCode, res.Stderr); err != nil {
		return res, err
	}
	return res, nil
}

// ---- 沙箱执行期受控出口（veth 单点链路 + 宿主侧白名单代理）----

// egressLink 是单次 exec 的受控出口装配：宿主端 veth 承载 10.77.x.1/30
// （egress 网关与代理监听地址），peer 移入子网络命名空间承载 10.77.x.2/30，
// 默认路由唯一下一跳即宿主端（沙箱内无公网/私网直连路径）。
type egressLink struct {
	hostIface   string
	peerIface   string
	sandboxCIDR string // 10.77.x.2/30
	gateway     string // 10.77.x.1
	proxyAddr   string // 10.77.x.1:port
	server      *http.Server
}

// egressSeq 为 veth 命名与 10.77.0.0/16 内网段分配序号（宿主侧需 CAP_NET_ADMIN）。
var egressSeq atomic.Uint32

// setupEgressLink 在宿主网络命名空间建立 veth 对，为宿主端配置网关地址并启动
// 白名单代理监听（端口由内核分配），返回装配与清理函数。任何一步失败立即
// 清理已创建资源（Fail-Closed，绝不遗留半装配链路）。
func setupEgressLink(ctx context.Context, handler http.Handler) (*egressLink, func(), error) {
	seq := egressSeq.Add(1)
	suffix := fmt.Sprintf("%04x", seq&0xffff)
	host := "sbxE" + suffix + "-0"
	peer := "sbxE" + suffix + "-1"
	ipn := int(seq%253) + 1
	hostIP := fmt.Sprintf("10.77.%d.1", ipn)
	sandboxCIDR := fmt.Sprintf("10.77.%d.2/30", ipn)

	cleanup := func() { _ = nlLinkDel(host) }
	if err := nlLinkAddVeth(host, peer); err != nil {
		return nil, nil, fmt.Errorf("create veth %s<->%s: %w", host, peer, err)
	}
	if err := nlAddrAdd(host, hostIP+"/30"); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("egress gateway addr %s: %w", hostIP, err)
	}
	if err := nlLinkSetUp(host); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("egress gateway up %s: %w", host, err)
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(hostIP, "0"))
	if err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("egress proxy listen: %w", err)
	}
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	stop := func() {
		_ = srv.Close()
		_ = ln.Close()
		cleanup()
	}
	return &egressLink{
		hostIface:   host,
		peerIface:   peer,
		sandboxCIDR: sandboxCIDR,
		gateway:     hostIP,
		proxyAddr:   ln.Addr().String(),
		server:      srv,
	}, stop, nil
}

// sandboxEgressEnv 注入受控出口代理环境：沙箱内无 DNS/公网路由，curl/wget 等
// 仅能经该代理访问白名单源；回环保持直连（沙箱 netns 内无监听，外传仍失败）。
func sandboxEgressEnv(proxyAddr string) []string {
	return []string{
		"HTTP_PROXY=http://" + proxyAddr,
		"HTTPS_PROXY=http://" + proxyAddr,
		"ALL_PROXY=http://" + proxyAddr,
		"NO_PROXY=localhost,127.0.0.1",
		// 沙箱内无 /etc：用只读 bind 的 CA 束做 TLS 校验
		"SSL_CERT_FILE=" + sandboxCAPath,
		"CURL_CA_BUNDLE=" + sandboxCAPath,
		"REQUESTS_CA_BUNDLE=" + sandboxCAPath,
	}
}

// sandboxBlackholeRoutes 在沙箱 netns 内直接黑洞私网/链路本地/云元数据/CGNAT 段：
// 即使绕过代理（如清空代理变量）也无法产生对外报文，比默认路由到网关更严格。
var sandboxBlackholeRoutes = []string{
	"169.254.0.0/16", "10.0.0.0/8", "172.16.0.0/12",
	"192.168.0.0/16", "100.64.0.0/10",
}

func egressProxyAddrOf(e *egressLink) string {
	if e == nil {
		return ""
	}
	return e.proxyAddr
}

func egressPeerOf(e *egressLink) string {
	if e == nil {
		return ""
	}
	return e.peerIface
}

func egressIPOf(e *egressLink) string {
	if e == nil {
		return ""
	}
	return e.sandboxCIDR
}

func egressGatewayOf(e *egressLink) string {
	if e == nil {
		return ""
	}
	return e.gateway
}

// childSetupFailure 把隔离子进程的装配失败翻译为 ErrIsolationSetup：
// 仅当退出码落在装配失败区（66..70）且 stderr 携带显式 SBXSETUPFAIL 标记时
// 才归类为装配失败——目标命令自身恰好以 66..70 退出（且未打印标记）时保持
// 原始观测返回，绝不误伤执行结论。
func childSetupFailure(exitCode int, stderr []byte) error {
	if exitCode < childExitUnshareFailed || exitCode > childExitExecFailed {
		return nil
	}
	if !bytes.Contains(stderr, []byte(childSetupFailPrefix)) {
		return nil
	}
	return fmt.Errorf("%w: %s", ErrIsolationSetup, lastSetupFailure(stderr))
}

func runFilePath(dir string, pid int) string {
	return filepath.Join(dir, fmt.Sprintf("run-%d.run", pid))
}

type runFile struct {
	PID       int    `json:"pid"`
	StartTime int64  `json:"start_time"`
	Argv0     string `json:"argv0"`
	CreatedAt string `json:"created_at"`
}

func writeRunFile(dir string, pid int, argv0 string) error {
	st, err := readProcStartTime(pid)
	if err != nil {
		return err
	}
	raw, err := encodeJSON(runFile{
		PID: pid, StartTime: st, Argv0: sanitizeLine(argv0),
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		return err
	}
	return AtomicWriteFile(runFilePath(dir, pid), raw, 0o600)
}

// reapRunFiles 依据心跳核杀崩溃遗留进程组：pid 存在且 starttime 匹配才动手
// （防 PID 复用误伤）；runfile 无论进程是否存在一律清除。
func reapRunFiles(dir string) []string {
	var failures []string
	matches, _ := filepath.Glob(filepath.Join(dir, "run-*.run"))
	for _, m := range matches {
		raw, err := os.ReadFile(m)
		if err != nil {
			failures = append(failures, "runfile read: "+err.Error())
			continue
		}
		rf, derr := DecodeStrict[runFile](bytes.NewReader(raw), 4096, "runfile")
		_ = os.Remove(m)
		if derr != nil {
			failures = append(failures, "runfile decode: "+sanitizeLine(m))
			continue
		}
		st, serr := readProcStartTime(rf.PID)
		if serr != nil {
			continue // 进程已退出
		}
		if st != rf.StartTime {
			continue // PID 复用，绝不误杀
		}
		if err := syscall.Kill(-rf.PID, syscall.SIGKILL); err != nil && err != syscall.ESRCH {
			_ = syscall.Kill(rf.PID, syscall.SIGKILL)
		}
	}
	return failures
}

// terminateProcessGroups TERM → 3s → KILL 终止登记在案的进程组并核验清零。
func terminateProcessGroups(pids []int) int {
	if len(pids) == 0 {
		return 0
	}
	for _, p := range pids {
		_ = syscall.Kill(-p, syscall.SIGTERM)
		_ = syscall.Kill(p, syscall.SIGTERM)
	}
	gone := map[int]bool{}
	waitFor := func(d time.Duration) {
		end := time.Now().Add(d)
		for time.Now().Before(end) {
			alive := false
			for _, p := range pids {
				if gone[p] {
					continue
				}
				if syscall.Kill(p, 0) == syscall.ESRCH {
					gone[p] = true
					continue
				}
				alive = true
			}
			if !alive {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	waitFor(3 * time.Second)
	for _, p := range pids {
		if !gone[p] {
			_ = syscall.Kill(-p, syscall.SIGKILL)
			_ = syscall.Kill(p, syscall.SIGKILL)
		}
	}
	waitFor(2 * time.Second)
	return len(pids)
}

func readProcStartTime(pid int) (int64, error) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, err
	}
	s := string(raw)
	i := strings.LastIndexByte(s, ')')
	if i < 0 || i+2 >= len(s) {
		return 0, fmt.Errorf("bad /proc/%d/stat", pid)
	}
	fields := strings.Fields(s[i+2:])
	// 字段 22（starttime）：') 之后第 20 个空白分隔字段，0 起 index=19。
	if len(fields) < 20 {
		return 0, fmt.Errorf("short /proc/%d/stat", pid)
	}
	return strconv.ParseInt(fields[19], 10, 64)
}

func lastSetupFailure(stderr []byte) string {
	lines := strings.Split(string(stderr), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.HasPrefix(lines[i], childSetupFailPrefix) {
			return sanitizeLine(strings.TrimPrefix(lines[i], childSetupFailPrefix))
		}
	}
	if len(lines) > 0 {
		return sanitizeLine(lines[len(lines)-1])
	}
	return "unknown setup failure"
}

func childSetupFail(err error, code int) int {
	fmt.Fprintf(os.Stderr, "%s code=%d: %v\n", childSetupFailPrefix, code, err)
	return code
}

// RunChildMode 为 `buildexecd __sbx-child <cfg|__probe__>` 的进程体：命名空间与
// uid/gid 映射由父进程 clone(Cloneflags+UidMappings) 建立，本进程锁定 OS 线程后
// 只做挂载装配（含受控出口配置）→ chroot → rlimits → execve(目标)，不再二次
// unshare（子进程内 unshare 在多线程 Go runtime 下恒 EINVAL）。
// 任一环节失败向 stderr 打 SBXSETUPFAIL 并以 66..70 退出码返回。
func RunChildMode(cfgPath string) int {
	if cfgPath == "__probe__" {
		return probeModeBody()
	}
	runtime.LockOSThread()
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return childSetupFail(err, childExitMapFailed)
	}
	cfg, derr := DecodeStrict[childCfg](bytes.NewReader(raw), 1<<20, "sbx-child-cfg")
	if derr != nil {
		return childSetupFail(derr, childExitMapFailed)
	}
	if err := establishIsolation(cfg); err != nil {
		return childSetupFail(err, childExitUnshareFailed)
	}
	if err := applyChildLimits(cfg); err != nil {
		return childSetupFail(err, childExitLimitFailed)
	}
	// no_new_privs 在子进程侧、exec 目标程序前设置：只阻止沙箱内经 setuid/文件能力
	// 提权；父进程不设，否则宿主侧 rootlesskit 的 setuid newuidmap 无法取得权限，
	// BuildKit 起不来。
	if err := ensureNoNewPrivs(); err != nil {
		return childSetupFail(err, childExitLimitFailed)
	}
	if err := execInRoot(cfg); err != nil {
		return childSetupFail(err, childExitExecFailed)
	}
	return childExitExecFailed // execve 成功不会返回
}

// establishIsolation 完成隔离区文件系统装配：命名空间（含 uid/gid 10001 映射与
// 网络命名空间；默认空 netns，配置受控出口时含 veth peer 与黑洞路由）由父进程
// clone(Cloneflags+UidMappings) 建立，本函数只负责挂载装配、chroot 与设备集
// （宿主 /proc 不可见：chroot 后无 /proc 挂载点）。
func establishIsolation(cfg childCfg) error {
	if err := syscall.Mount("", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("mount private: %w", err)
	}
	for _, d := range []string{
		cfg.Rootfs + "/workspace",
		cfg.Rootfs + "/tmp",
		cfg.Rootfs + "/dev",
		cfg.Rootfs + "/opt/buildexecd",
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return fmt.Errorf("mkdir %s: %w", d, err)
		}
	}
	// 工作区可写挂载（隔离区内唯一可写域；对模型暴露为 /workspace）
	if err := syscall.Mount(cfg.Workspace, cfg.Rootfs+"/workspace", "", syscall.MS_BIND, ""); err != nil {
		return fmt.Errorf("bind workspace: %w", err)
	}
	if err := syscall.Mount("tmpfs", cfg.Rootfs+"/tmp", "tmpfs", 0, "size=536870912,mode=1777"); err != nil {
		return fmt.Errorf("tmpfs /tmp: %w", err)
	}
	// /dev 递归 bind 宿主设备树（ro+nosuid）：userns 内 mknod 与单节点 bind
	// 均受内核限制（缺少初始 userns 的 CAP_MKNOD/CAP_SYS_ADMIN），递归 bind
	// 是 rootless 环境提供设备节点的可行路径；不加 MS_NODEV（会阻止设备 open）。
	if err := syscall.Mount("/dev", cfg.Rootfs+"/dev", "", syscall.MS_BIND|syscall.MS_REC, ""); err != nil {
		return fmt.Errorf("rbind /dev: %w", err)
	}
	if err := syscall.Mount("", cfg.Rootfs+"/dev", "",
		syscall.MS_BIND|syscall.MS_REMOUNT|syscall.MS_RDONLY|syscall.MS_NOSUID, ""); err != nil {
		return fmt.Errorf("ro /dev: %w", err)
	}
	for _, src := range cfg.Mounts {
		if src == "" {
			continue
		}
		dst := cfg.Rootfs + src
		if err := os.MkdirAll(dst, 0o755); err != nil {
			return fmt.Errorf("mkdir %s: %w", dst, err)
		}
		if err := syscall.Mount(src, dst, "", syscall.MS_BIND, ""); err != nil {
			return fmt.Errorf("bind %s: %w", src, err)
		}
		// 只读 + 去 SUID/设备位（多阶段构建工具在 /usr 内执行不受影响）
		if err := syscall.Mount("", dst, "",
			syscall.MS_BIND|syscall.MS_REMOUNT|syscall.MS_RDONLY|syscall.MS_NOSUID|syscall.MS_NODEV, ""); err != nil {
			return fmt.Errorf("ro remount %s: %w", src, err)
		}
	}
	// 宿主 CA 束只读 bind 到固定路径：沙箱模板不含 /etc，curl 等工具无法校验证书。
	// 只挂单个文件、不挂 /etc，保持 SEC07「/etc 不可见」的判据。
	if st, err := os.Stat(hostCABundle); err == nil && st.Mode().IsRegular() {
		caDst := cfg.Rootfs + sandboxCAPath
		if err := os.MkdirAll(cfg.Rootfs+"/run", 0o755); err == nil {
			if f, err := os.OpenFile(caDst, os.O_CREATE|os.O_WRONLY, 0o444); err == nil {
				_ = f.Close()
			}
			if err := syscall.Mount(hostCABundle, caDst, "", syscall.MS_BIND, ""); err == nil {
				_ = syscall.Mount("", caDst, "",
					syscall.MS_BIND|syscall.MS_REMOUNT|syscall.MS_RDONLY|syscall.MS_NOSUID, "")
			}
		}
	}
	if cfg.ProbeSrc != "" {
		probeDst := cfg.Rootfs + sandboxProbePath
		// bind mount 目标必须存在：先建空占位文件再 bind。
		if err := os.WriteFile(probeDst, nil, 0o600); err != nil && !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("touch probe: %w", err)
		}
		if err := syscall.Mount(cfg.ProbeSrc, probeDst, "", syscall.MS_BIND, ""); err != nil {
			return fmt.Errorf("bind probe: %w", err)
		}
		if err := syscall.Mount("", probeDst, "",
			syscall.MS_BIND|syscall.MS_REMOUNT|syscall.MS_RDONLY, ""); err != nil {
			return fmt.Errorf("ro probe: %w", err)
		}
	}
	if cfg.EgressPeer != "" {
		if err := setupChildEgress(cfg); err != nil {
			return err
		}
	}
	if err := syscall.Chroot(cfg.Rootfs); err != nil {
		return fmt.Errorf("chroot: %w", err)
	}
	if err := syscall.Chdir("/workspace"); err != nil {
		return fmt.Errorf("chdir workspace: %w", err)
	}
	syscall.Umask(0o022)
	return nil
}

// setupChildEgress 在子网络命名空间内完成受控出口装配：等待父进程把 veth peer
// 移入本命名空间（fd 3 同步字节），随后 lo up、peer 地址 10.77.x.2/30、默认路由
// 仅指向宿主 egress 网关，并对私网/链路本地/云元数据段加黑洞路由。全部经
// netlink 原语完成（userns 虚拟 root 持有本命名空间 CAP_NET_ADMIN）。
func setupChildEgress(cfg childCfg) error {
	syncFile := os.NewFile(3, "egress-sync")
	if syncFile == nil {
		return fmt.Errorf("egress sync fd missing")
	}
	defer syncFile.Close()
	ok, err := waitEgressSync(syncFile, 10*time.Second)
	if err != nil {
		return fmt.Errorf("egress sync: %w", err)
	}
	if !ok {
		return fmt.Errorf("egress sync: parent did not signal peer move")
	}
	if err := nlLinkSetUp("lo"); err != nil {
		return fmt.Errorf("egress lo up: %w", err)
	}
	if err := nlAddrAdd(cfg.EgressPeer, cfg.EgressIP); err != nil {
		return fmt.Errorf("egress peer addr: %w", err)
	}
	if err := nlLinkSetUp(cfg.EgressPeer); err != nil {
		return fmt.Errorf("egress peer up: %w", err)
	}
	if err := nlRouteAddDefault(cfg.EgressGateway, cfg.EgressPeer); err != nil {
		return fmt.Errorf("egress default route: %w", err)
	}
	for _, cidr := range sandboxBlackholeRoutes {
		if err := nlRouteAddBlackhole(cidr); err != nil {
			return fmt.Errorf("egress blackhole %s: %w", cidr, err)
		}
	}
	return nil
}

// waitEgressSync 读取父进程经 fd 3 写入的同步字节。exec 跨进程传递的管道 fd 经
// os.NewFile 包装后 SetReadDeadline 不支持（"file type does not support deadline"，
// 2026-11-30 实测），故以 goroutine + 超时 select 实现；超时后子进程随即以装配
// 失败退出，残留 goroutine 随 fd 关闭自然结束。
func waitEgressSync(f *os.File, timeout time.Duration) (bool, error) {
	type result struct {
		n   int
		err error
	}
	ch := make(chan result, 1)
	go func() {
		buf := make([]byte, 1)
		n, err := f.Read(buf)
		ch <- result{n: n, err: err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			return false, r.err
		}
		return r.n == 1, nil
	case <-time.After(timeout):
		return false, errors.New("timeout waiting for egress peer move")
	}
}

func writeFilePrivate(path, content string) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(content)
	return err
}

// rlimitNproc 为 Linux 内核 ABI 固定资源 ID（RLIMIT_NPROC = 6；Go syscall 包未导出）。
const rlimitNproc = 6

func applyChildLimits(cfg childCfg) error {
	type limit struct {
		res int // syscall.RLIMIT_* 常量为非类型化整数，可直接传入 Setrlimit
		val int64
	}
	var limits []limit
	if cfg.Limits.CPUSeconds > 0 {
		limits = append(limits, limit{syscall.RLIMIT_CPU, cfg.Limits.CPUSeconds})
	}
	if cfg.Limits.MemoryBytes > 0 {
		limits = append(limits, limit{syscall.RLIMIT_AS, cfg.Limits.MemoryBytes})
	}
	if cfg.Limits.FileSizeBytes > 0 {
		limits = append(limits, limit{syscall.RLIMIT_FSIZE, cfg.Limits.FileSizeBytes})
	}
	if cfg.Limits.OpenFiles > 0 {
		limits = append(limits, limit{syscall.RLIMIT_NOFILE, cfg.Limits.OpenFiles})
	}
	if cfg.Limits.ProcessCount > 0 {
		limits = append(limits, limit{rlimitNproc, cfg.Limits.ProcessCount})
	}
	for _, l := range limits {
		rl := syscall.Rlimit{Cur: uint64(l.val), Max: uint64(l.val)}
		if l.res == syscall.RLIMIT_NOFILE && rl.Cur < 64 {
			rl.Cur, rl.Max = 64, 64 // 保底运行时呼吸空间
		}
		if err := syscall.Setrlimit(l.res, &rl); err != nil {
			return fmt.Errorf("setrlimit %d: %w", l.res, err)
		}
	}
	return nil
}

// execInRoot 在 chroot 内按 PATH 解析 argv[0] 并最终 execve（此后即为目标进程）。
func execInRoot(cfg childCfg) error {
	if len(cfg.Argv) == 0 || cfg.Argv[0] == "" {
		return fmt.Errorf("empty argv")
	}
	var pathList []string
	for _, kv := range cfg.Env {
		if strings.HasPrefix(kv, "PATH=") {
			pathList = strings.Split(kv[len("PATH="):], ":")
		}
	}
	if len(pathList) == 0 {
		pathList = []string{"/usr/local/sbin", "/usr/local/bin", "/usr/sbin", "/usr/bin", "/sbin", "/bin"}
	}
	candidates := execCandidates(cfg.Argv[0], pathList)
	var target string
	for _, c := range candidates {
		if fi, err := os.Stat(c); err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
			target = c
			break
		}
	}
	if target == "" {
		return fmt.Errorf("argv[0] %q not found in isolated PATH", sanitizeLine(cfg.Argv[0]))
	}
	return syscall.Exec(target, cfg.Argv, cfg.Env)
}

// execCandidates 解析 argv[0] 的候选执行路径（纯计算，便于确定性单测）：
// 绝对路径原样（chroot 内解析），含 '/' 的相对路径以隔离 cwd（/workspace）为
// 基准（不得错误抬升到 chroot 根），纯命令名按 PATH 逐目录拼接。
func execCandidates(argv0 string, pathList []string) []string {
	if argv0 == "" {
		return nil
	}
	if filepath.IsAbs(argv0) {
		return []string{filepath.Clean(argv0)}
	}
	if strings.ContainsRune(argv0, '/') {
		return []string{"./" + filepath.Clean(argv0)}
	}
	out := make([]string, 0, len(pathList))
	for _, d := range pathList {
		if d == "" {
			continue
		}
		out = append(out, filepath.Join(d, argv0))
	}
	return out
}

// probeModeBody 为内核能力探测体：命名空间与映射由 clone 建立（userns 内
// 虚拟 root），本进程仅校验映射已生效（geteuid==0）、tmpfs 可挂、空 netns 仅 lo。
func probeModeBody() int {
	if euid := syscall.Geteuid(); euid != 0 {
		fmt.Fprintf(os.Stderr, "probe: uid mapping unexpected %d\n", euid)
		return 3
	}
	tmp, err := os.MkdirTemp("", "sbxprobe")
	if err != nil {
		fmt.Fprintf(os.Stderr, "probe: mktemp %v\n", err)
		return 3
	}
	defer os.RemoveAll(tmp)
	if err := syscall.Mount("tmpfs", tmp, "tmpfs", 0, "size=1048576"); err != nil {
		fmt.Fprintf(os.Stderr, "probe: tmpfs %v\n", err)
		return 3
	}
	_ = syscall.Unmount(tmp, 0)
	ifaces, ierr := net.Interfaces()
	if ierr != nil || len(ifaces) != 1 || ifaces[0].Name != "lo" {
		fmt.Fprintf(os.Stderr, "probe: netns not empty-only-lo: %v %v\n", ierr, ifaces)
		return 3
	}
	return 0
}
