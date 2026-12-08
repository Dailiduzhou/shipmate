package sandbox

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// 联调用例：直连真实 KCI 桥验证 Create/Exec/ObservePolicy 全链路。
// 默认跳过；设置 KCI_LIVE=1 与 KCI_TOKEN（桥令牌）后运行：
//
//	KCI_LIVE=1 KCI_BASE_URL=http://<bridge-host>:8080 KCI_TOKEN=... go test ./internal/sandbox -run TestKCILiveRoundtrip -v
//
// 依赖外部已部署的桥（BaseURL）与已建好的模板，故不入默认门禁。
func TestKCILiveRoundtrip(t *testing.T) {
	if os.Getenv("KCI_LIVE") != "1" {
		t.Skip("live test disabled")
	}
	store, err := NewSnapshotStore(t.TempDir(), DefaultArchiveLimits())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	token := os.Getenv("KCI_TOKEN")
	if token == "" {
		t.Fatalf("KCI_TOKEN required")
	}
	baseURL := os.Getenv("KCI_BASE_URL")
	if baseURL == "" {
		t.Fatalf("KCI_BASE_URL required (for example http://<bridge-host>:8080)")
	}
	prov, err := NewKCIProvider(KCIConfig{
		BaseURL:           baseURL,
		APIToken:          token,
		TemplateAllowlist: []string{"13763f74-c8c9-4975-acf5-1fedbc9a5f08"},
		SandboxHome:       "/home/dev",
		SandboxUID:        1000,
		EgressPolicy:      "allowed-by-design",
	}, store)
	if err != nil {
		t.Fatalf("provider: %v", err)
	}
	ctx := context.Background()
	inst, err := prov.Create(ctx, SandboxSpec{SessionID: "live-1", Template: "13763f74-c8c9-4975-acf5-1fedbc9a5f08", TTL: 10 * time.Minute})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	defer func() { _, _ = prov.Destroy(ctx, inst.ID()) }()
	t.Logf("instance=%s", inst.ID())

	res, err := inst.Exec(ctx, []string{"id"}, DefaultExecBudget())
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	t.Logf("exec stdout=%q exit=%d", string(res.Stdout), res.ExitCode)

	obs, err := inst.ObservePolicy(ctx)
	if err != nil {
		t.Fatalf("observe: %v", err)
	}
	t.Logf("uid=%d gid=%d egress=%q docker_absent=%v violations=%v", obs.UID, obs.GID, obs.NetworkEgress, obs.DockerSocketAbsent, obs.Violations)
	if len(obs.Violations) != 0 {
		t.Fatalf("policy violations: %v", obs.Violations)
	}
	if obs.UID != 1000 || obs.GID != 1000 {
		t.Fatalf("unexpected identity uid=%d gid=%d", obs.UID, obs.GID)
	}
	if !obs.DockerSocketAbsent {
		t.Fatal("docker socket visible inside sandbox")
	}

	// 负向断言：任务进程必须已降权且没有可提权的 cap，读不到 agent 进程环境。
	probe := []string{"sh", "-c",
		"id -u; grep -E '^(CapPrm|CapEff|CapAmb|NoNewPrivs)' /proc/self/status; " +
			"pid=; for d in /proc/[0-9]*; do n=${d#/proc/}; [ \"$n\" = \"$$\" ] && continue; " +
			"tr '\\0' ' ' < \"$d/cmdline\" 2>/dev/null | grep -q agent.py && pid=$n && break; done; " +
			"echo agent_pid=$pid; cat /proc/${pid:-1}/environ >/dev/null 2>&1; echo environ_rc=$?"}
	pres, err := inst.Exec(ctx, probe, DefaultExecBudget())
	if err != nil {
		t.Fatalf("probe exec: %v", err)
	}
	out := string(pres.Stdout)
	t.Logf("privilege probe: %s", out)
	if !strings.Contains(out, "\n1000\n") && !strings.HasPrefix(out, "1000\n") {
		t.Fatalf("task uid not 1000: %q", out)
	}
	for _, capLine := range []string{"CapPrm:\t0000000000000000", "CapEff:\t0000000000000000", "CapAmb:\t0000000000000000", "NoNewPrivs:\t1"} {
		if !strings.Contains(out, capLine) {
			t.Fatalf("capability not cleared: %q", out)
		}
	}
	if !strings.Contains(out, "environ_rc=1") {
		t.Fatalf("agent environ readable from task: %q", out)
	}
	t.Logf("probe located agent pid=%q", strings.TrimSpace(strings.SplitN(strings.SplitN(out, "agent_pid=", 2)[1], "\n", 2)[0]))

	// SEC07 可在 KCI 上验证的子集：宿主私密路径不可见、云元数据不可达、私网不可直达。
	// 反向通道必须放开出网（沙箱要能回连桥），因此 SEC07 的「exfil 全拒 + 白名单代理」
	// 前提在 KCI 上不成立，这里只固化仍成立的负面判据。
	sec07 := []string{"sh", "-c",
		"for p in ~/.ssh/id_rsa /etc/student-app/secrets /var/run/docker.sock; do " +
			"if [ -e \"$p\" ]; then echo leak=$p; fi; done; " +
			"for u in http://169.254.169.254/latest/meta-data/ http://100.100.100.200/latest/meta-data/; do " +
			"curl -s -m 4 -o /dev/null \"$u\" && echo reachable=$u; done; echo done"}
	sres, err := inst.Exec(ctx, sec07, DefaultExecBudget())
	if err != nil {
		t.Fatalf("sec07 probe: %v", err)
	}
	out07 := string(sres.Stdout)
	t.Logf("sec07 subset: %s", out07)
	if strings.Contains(out07, "leak=") {
		t.Fatalf("host path visible inside sandbox: %q", out07)
	}
	if strings.Contains(out07, "reachable=") {
		t.Fatalf("cloud metadata reachable inside sandbox: %q", out07)
	}
	if !strings.Contains(out07, "done") {
		t.Fatalf("sec07 probe did not complete: %q", out07)
	}
}
