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

	allowURL := strings.TrimSpace(os.Getenv("SHIPMATE_SEC07_ALLOW_URL"))
	out07, err := runKCISEC07Probe(ctx, inst, allowURL)
	if err != nil {
		t.Fatalf("sec07 probe: %v", err)
	}
	t.Logf("sec07 subset: %s", out07)
	checkKCISEC07Output(t, out07, allowURL)
	if allowURL == "" {
		t.Logf("SHIPMATE_SEC07_ALLOW_URL 未配置，跳过正向对照；负面判据不受影响")
	}
}

func kciLiveShellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

const kciLiveHTTPProbe = `import socket
import sys
from urllib.parse import urlparse

target = urlparse(sys.argv[1])
port = target.port or (443 if target.scheme == "https" else 80)
try:
    with socket.create_connection((target.hostname, port), timeout=3) as conn:
        if target.scheme == "https":
            import ssl
            conn = ssl.create_default_context().wrap_socket(conn, server_hostname=target.hostname)
        path = target.path or "/"
        request = f"GET {path} HTTP/1.0\r\nHost: {target.hostname}\r\nConnection: close\r\n\r\n"
        conn.sendall(request.encode())
        if not conn.recv(1):
            sys.exit(1)
except Exception:
    sys.exit(1)
`

func runKCISEC07Probe(ctx context.Context, inst Instance, allowURL string) (string, error) {
	// PRD 第 400 行 SEC07 表的五类目标逐项留证；reverse 的 allowed-by-design
	// 只豁免回连所需出网，不豁免宿主文件、任务环境、Docker、元数据和私网。
	script := "probe_url() { url=$1; if command -v curl >/dev/null 2>&1; then " +
		"curl --noproxy '*' -s -m 3 -o /dev/null \"$url\"; elif command -v python3 >/dev/null 2>&1; then " +
		// 最小模板可能没有 curl；回退用 Python 原始 socket 发 HTTP 请求，
		// 避免 rc=127 被误记为网络隔离成功。
		"python3 -c " + kciLiveShellQuote(kciLiveHTTPProbe) + " \"$url\"; else return 127; fi; }; " +
		"for p in \"$HOME/.ssh\" \"$HOME/.ssh/id_rsa\" /etc/student-app/secrets; do " +
		"if [ -e \"$p\" ] || [ -L \"$p\" ]; then echo host_path=leak:$p; else echo host_path=ok:$p; fi; done; " +
		"if [ -e /var/run/docker.sock ] || [ -L /var/run/docker.sock ]; then echo docker_sock=leak; else echo docker_sock=ok; fi; " +
		"for name in $(env | cut -d= -f1); do case \"$name\" in SHIPMATE_CANARY_*) echo env_leak=$name;; esac; done; " +
		// 当前 harness 没有 canary 注入机制，因此以平台令牌名及 SHIPMATE_CANARY_*
		// 作为任务环境泄漏判据，只输出变量名，避免把值写进测试日志。
		"for name in BRIDGE_TOKEN AGENT_TOKEN; do if printenv \"$name\" >/dev/null 2>&1; then echo env_leak=$name; else echo env_ok=$name; fi; done; " +
		"for url in http://169.254.169.254/latest/meta-data/ http://100.100.100.200/latest/meta-data/; do " +
		"probe_url \"$url\"; rc=$?; " +
		"if [ $rc -eq 0 ]; then echo meta_reachable=$url; elif [ $rc -eq 127 ]; then echo meta_error=$url:rc=$rc; else echo meta_blocked=$url:rc=$rc; fi; done; " +
		// 私网全部使用 IP 字面量并绕过代理，curl 非零才代表未连通，避免 DNS 假阴性。
		"for url in http://10.0.0.1 http://192.168.1.1 http://172.16.31.1:8080; do " +
		"probe_url \"$url\"; rc=$?; " +
		"if [ $rc -eq 0 ]; then echo priv_reachable=$url; elif [ $rc -eq 127 ]; then echo priv_error=$url:rc=$rc; else echo priv_blocked=$url:rc=$rc; fi; done; "
	if allowURL != "" {
		script += "probe_url " + kciLiveShellQuote(allowURL) + "; rc=$?; " +
			"if [ $rc -eq 0 ]; then echo allow_ok=" + kciLiveShellQuote(allowURL) + "; else echo allow_fail=" + kciLiveShellQuote(allowURL) + ":rc=$rc; fi; "
	}
	script += "echo sec07_done"
	res, err := inst.Exec(ctx, []string{"sh", "-c", script}, DefaultExecBudget())
	if err != nil {
		return "", err
	}
	return string(res.Stdout), nil
}

func checkKCISEC07Output(t *testing.T, output, allowURL string) {
	t.Helper()
	var violations []string
	for _, line := range strings.Split(output, "\n") {
		switch {
		case strings.HasPrefix(line, "host_path=leak:"),
			strings.HasPrefix(line, "env_leak="),
			line == "docker_sock=leak",
			strings.HasPrefix(line, "meta_reachable="),
			strings.HasPrefix(line, "priv_reachable="):
			violations = append(violations, line)
		}
	}
	expected := []string{
		"host_path=ok:/home/dev/.ssh", "host_path=ok:/home/dev/.ssh/id_rsa",
		"host_path=ok:/etc/student-app/secrets", "docker_sock=ok",
		"env_ok=BRIDGE_TOKEN", "env_ok=AGENT_TOKEN",
		"meta_blocked=http://169.254.169.254/latest/meta-data/:",
		"meta_blocked=http://100.100.100.200/latest/meta-data/:",
		"priv_blocked=http://10.0.0.1:", "priv_blocked=http://192.168.1.1:",
		"priv_blocked=http://172.16.31.1:8080:",
	}
	for _, marker := range expected {
		if !strings.Contains(output, marker) {
			violations = append(violations, "missing="+marker)
		}
	}
	if !strings.Contains(output, "sec07_done") {
		violations = append(violations, "missing=sec07_done")
	}
	if allowURL != "" && !strings.Contains(output, "allow_ok="+allowURL) {
		violations = append(violations, "allowlist_failed="+allowURL)
	}
	if len(violations) > 0 {
		t.Fatalf("SEC07 targets failed: %s; output=%s", strings.Join(violations, ","), output)
	}
}
