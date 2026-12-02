//go:build linux

package sandbox

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestMain 让测试二进制承担 __sbx-child 入口，平台探测才能实际执行而不是
// 因测试二进制没有子命令分发而被误判为不支持。
func TestMain(m *testing.M) {
	if len(os.Args) > 2 && os.Args[1] == "__sbx-child" {
		os.Exit(RunChildMode(os.Args[2]))
	}
	os.Exit(m.Run())
}

// 容量满时先回收超阈值空闲实例再重试；连续创建 >= MaxInstances 不报 503。
func TestCreateReapsStaleBeforeQueueFull(t *testing.T) {
	root := t.TempDir()
	cfg := DefaultLocalProviderConfig(root)
	cfg.Templates = map[string][]string{"default": {"/bin"}}
	cfg.MaxInstances = 8
	store, err := NewSnapshotStore(filepath.Join(root, "snapshots"), DefaultArchiveLimits())
	if err != nil {
		t.Fatal(err)
	}
	p, err := NewLocalProvider(cfg, store)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	spec := SandboxSpec{SessionID: "sess", Template: "default"}
	for i := 0; i < cfg.MaxInstances; i++ {
		if _, err := p.Create(ctx, spec); err != nil {
			if errors.Is(err, ErrUnsupportedPlatform) {
				t.Skipf("platform isolation unavailable: %v", err)
			}
			t.Fatalf("create %d: %v", i, err)
		}
	}
	if _, err := p.Create(ctx, spec); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("expected ErrQueueFull at capacity, got %v", err)
	}
	if _, err := p.ReapStale(time.Now().Add(time.Second), time.Nanosecond); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Create(ctx, spec); err != nil {
		t.Fatalf("create after reap: %v", err)
	}
}

// childSetupFailure 只认携带有 SBXSETUPFAIL 标记的装配失败退出码区间：
// 区间外、或区间内但没有标记（目标命令自身退出码恰为 66..70）一律保持
// 原始观测，绝不误报装配失败。
func TestChildSetupFailureRequiresMarker(t *testing.T) {
	marker := strings.Join([]string{"noise", childSetupFailPrefix + " code=67: uid_map: EPERM"}, "\n")
	if err := childSetupFailure(childExitMapFailed, []byte(marker)); !errors.Is(err, ErrIsolationSetup) {
		t.Fatalf("markerred setup failure must map to ErrIsolationSetup, got %v", err)
	}
	if err := childSetupFailure(childExitMountFailed, []byte("plain app failure\n")); err != nil {
		t.Fatalf("unmarked in-range exit must stay an ordinary observation, got %v", err)
	}
	if err := childSetupFailure(0, []byte(marker)); err != nil {
		t.Fatalf("zero exit must never be a setup failure, got %v", err)
	}
	if err := childSetupFailure(1, []byte("exit 1")); err != nil {
		t.Fatalf("ordinary failure exits must stay unclassified, got %v", err)
	}
	if err := childSetupFailure(childExitExecFailed+1, []byte(marker)); err != nil {
		t.Fatalf("codes above the setup window must stay unclassified, got %v", err)
	}
}

// execCandidates 的确定性行为：相对路径必须以隔离 cwd（/workspace，即 chroot 后的
// 当前工作目录）为基准；纯命令名走 PATH；绝对路径原样。
func TestExecCandidates(t *testing.T) {
	pathList := []string{"/usr/bin", "/bin"}

	got := execCandidates("go", pathList)
	want := []string{"/usr/bin/go", "/bin/go"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("bare name candidates = %q, want %q", got, want)
	}

	if got := execCandidates("./tool.sh", pathList); len(got) != 1 || got[0] != "./tool.sh" {
		t.Fatalf("relative-with-dot candidates = %q, want [./tool.sh]", got)
	}
	if got := execCandidates("scripts/x", pathList); len(got) != 1 || got[0] != "./scripts/x" {
		t.Fatalf("relative script candidates = %q, want [./scripts/x]", got)
	}
	if got := execCandidates("/app/app", pathList); len(got) != 1 || got[0] != "/app/app" {
		t.Fatalf("absolute candidates = %q, want [/app/app]", got)
	}
	if got := execCandidates("", pathList); got != nil {
		t.Fatalf("empty argv0 candidates = %q, want nil", got)
	}
}

// probe 成功路径：clone(Cloneflags+UidMappings) 建立隔离后，子进程必须报告
// 映射生效（uid==0，userns 虚拟 root）、tmpfs 可挂、空 netns 仅 lo（probeModeBody 的三项判据；
// 注意 probeIsolationKernel 在单测中 exec 的是 test binary 而非 buildexecd，
// 故直接以 /bin/sh 在相同 Cloneflags 下验证隔离建立机制）。
func TestProbeIsolationPrereqsSucceed(t *testing.T) {
	cmd := exec.Command("/bin/sh", "-c",
		"id -u; mount -t tmpfs tmpfs /tmp && echo mounted; "+
			"grep -c lo /proc/net/dev; grep -c '^ *eth\\|^ *enp\\|^ *wl' /proc/net/dev || true")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:                 syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS | syscall.CLONE_NEWNET | syscall.CLONE_NEWIPC | syscall.CLONE_NEWUTS,
		UidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
		GidMappingsEnableSetgroups: false,
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("clone-isolated shell failed: %v\n%s", err, out)
	}
	lines := strings.Fields(strings.TrimSpace(string(out)))
	if len(lines) < 3 || lines[0] != "0" {
		t.Fatalf("uid mapping not applied: %q", string(out))
	}
	if lines[1] != "mounted" {
		t.Fatalf("tmpfs mount failed: %q", string(out))
	}
	if lines[2] != "1" {
		t.Fatalf("netns must contain lo exactly: %q", string(out))
	}
	if lines[3] != "0" {
		t.Fatalf("netns must not contain host ethernet devices: %q", string(out))
	}
}

// platformIsolationAvailable 在 probe 成功（err=nil）与失败路径都必须返回而非
// panic：atomic.Value 禁存 nil，成功路径以非 error 哨兵缓存（曾因 Store(nil) panic）。
func TestPlatformIsolationAvailableNoPanic(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("platformIsolationAvailable panicked: %v", r)
		}
	}()
	// 单测进程为 test binary（无 __sbx-child 入口），probe 失败路径返回 error；
	// 成功路径由真实 buildexecd 在验收环境覆盖。此处只断言不 panic。
	_ = platformIsolationAvailable("")
}

// sandboxEgressEnv 注入代理地址且回环保持直连（沙箱 netns 内无监听，外传仍失败）。
func TestSandboxEgressEnv(t *testing.T) {
	env := sandboxEgressEnv("<internal-ip>:<proxy-port>")
	joined := strings.Join(env, "\n")
	for _, want := range []string{
		"HTTP_PROXY=http://<internal-ip>:<proxy-port>",
		"HTTPS_PROXY=http://<internal-ip>:<proxy-port>",
		"ALL_PROXY=http://<internal-ip>:<proxy-port>",
		"NO_PROXY=localhost,127.0.0.1",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("egress env missing %q: %q", want, joined)
		}
	}
	if strings.Contains(joined, "NO_PROXY=10.77") {
		t.Fatalf("egress proxy address must not be bypassed: %q", joined)
	}
}

// 受控出口装配的 egressLink 字段透传（childCfg 装配指令）。
func TestEgressLinkConfigMapping(t *testing.T) {
	link := &egressLink{
		peerIface:   "sbxE0001-1",
		sandboxCIDR: "10.77.1.2/30",
		gateway:     "10.77.1.1",
		proxyAddr:   "<internal-ip>:<proxy-port>",
	}
	if egressPeerOf(link) != "sbxE0001-1" || egressIPOf(link) != "10.77.1.2/30" ||
		egressGatewayOf(link) != "10.77.1.1" || egressProxyAddrOf(link) != "<internal-ip>:<proxy-port>" {
		t.Fatalf("egressLink mapping mismatch: %+v", link)
	}
	if egressPeerOf(nil) != "" || egressProxyAddrOf(nil) != "" {
		t.Fatal("nil egressLink must map to empty config")
	}
}
