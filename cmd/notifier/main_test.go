package main

// main_test.go — CLI 层回归网（writer 清单 W-2）：直接驱动 run(args) 覆盖子命令路由、
// 退出码契约（0/2/3/4/5）与 alert / probe / session 三个子命令的真实执行路径。
//
// DEF-01 回归：`notifier --config <path>`（缺子命令）曾直接 panic:
// index out of range [0] with length 0（--config 两参被消费后未复检空数组），
// 由 TestRunConfigFlagWithoutSubcommandReturns2 永久捕获；main.go 现为 0% → 全覆盖。

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func TestExtractConfigFlagForms(t *testing.T) {
	tests := []struct {
		name string
		args []string
		rest []string
		want string
	}{
		{name: "long separated", args: []string{"--config", "/tmp/notifier.json", "serve"}, rest: []string{"serve"}, want: "/tmp/notifier.json"},
		{name: "long equals", args: []string{"serve", "--config=/tmp/notifier.json"}, rest: []string{"serve"}, want: "/tmp/notifier.json"},
		{name: "single dash separated", args: []string{"-config", "/tmp/notifier.json", "session", "list"}, rest: []string{"session", "list"}, want: "/tmp/notifier.json"},
		{name: "single dash equals", args: []string{"session", "list", "-config=/tmp/notifier.json"}, rest: []string{"session", "list"}, want: "/tmp/notifier.json"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rest, got, err := extractFlag(tt.args, "--config", "-config")
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want || !reflect.DeepEqual(rest, tt.rest) {
				t.Fatalf("rest=%v value=%q, want rest=%v value=%q", rest, got, tt.rest, tt.want)
			}
		})
	}
}

func TestExtractConfigFlagRequiresValue(t *testing.T) {
	if _, _, err := extractFlag([]string{"serve", "--config"}, "--config", "-config"); err == nil {
		t.Fatal("missing --config value must be rejected")
	}
}

func TestRunWithoutSubcommandReturns2(t *testing.T) {
	if got := run(nil); got != 2 {
		t.Fatalf("exit code = %d want 2", got)
	}
}

// TestRunConfigFlagWithoutSubcommandReturns2 — DEF-01 回归：
// `--config <path>` 消费两参后 args 为空，必须在 usage 处返回 2 而非 panic。
func TestRunConfigFlagWithoutSubcommandReturns2(t *testing.T) {
	absent := filepath.Join(t.TempDir(), "notifier.json")
	if got := run([]string{"--config", absent}); got != 2 {
		t.Fatalf("exit code = %d want 2 (must not panic on missing subcommand)", got)
	}
	if got := run([]string{"-config", absent}); got != 2 {
		t.Fatalf("single-dash form: exit code = %d want 2", got)
	}
}

func TestRunConfigFlagMissingValueReturns2(t *testing.T) {
	if got := run([]string{"--config"}); got != 2 {
		t.Fatalf("exit code = %d want 2", got)
	}
}

func TestRunHelpReturns0(t *testing.T) {
	for _, sub := range []string{"help", "-h", "--help"} {
		out := captureStdout(t, func() {
			if got := run([]string{sub}); got != 0 {
				t.Fatalf("%s: exit code = %d want 0", sub, got)
			}
		})
		if !strings.Contains(out, "Usage:") {
			t.Fatalf("%s: usage not printed on stdout: %q", sub, out)
		}
	}
}

func TestRunUnknownSubcommandReturns2(t *testing.T) {
	if got := run([]string{"frobnicate"}); got != 2 {
		t.Fatalf("exit code = %d want 2", got)
	}
}

func TestRunServeUnexpectedArgsReturns2(t *testing.T) {
	// 参数长度检查先于配置装载与监听启动，不会真正拉起 daemon。
	cfgPath := filepath.Join(t.TempDir(), "notifier.json")
	if got := run([]string{"--config", cfgPath, "serve", "extra"}); got != 2 {
		t.Fatalf("exit code = %d want 2", got)
	}
}

// ---- alert 子命令 ----

// newRecordingWecomServer 伪企微机器人：记录 markdown 正文并回业务码 0。
func newRecordingWecomServer(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Markdown struct {
				Content string `json:"content"`
			} `json:"markdown"`
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &payload)
		mu.Lock()
		bodies = append(bodies, payload.Markdown.Content)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"errcode":0}`))
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), bodies...)
	}
}

// alertConfigPath 生成指向临时 state_dir 与指定通道的 0600 配置文件。
func alertConfigPath(t *testing.T, stateDir, channelURL string) string {
	t.Helper()
	return writeConfigFile(t, fmt.Sprintf(`{
		"state_dir": %q,
		"delivery": {"attempts": 1, "timeout_seconds": 1, "backoff_seconds": [0]},
		"channels": {"wecom": {"enabled": true, "webhook_url": %q}}
	}`, stateDir, channelURL))
}

func TestRunAlertHappyPath(t *testing.T) {
	srv, bodies := newRecordingWecomServer(t)
	cfgPath := alertConfigPath(t, t.TempDir(), srv.URL)

	out := captureStdout(t, func() {
		code := run([]string{"--config", cfgPath, "alert",
			"--err-code", "ERR_BACKUP_FAILED", "--app-id", "backup-script",
			"--environment", "production", "--summary", "nightly backup failed"})
		if code != 0 {
			t.Fatalf("exit code = %d want 0 (sent)", code)
		}
	})
	reply := lastJSONMap(t, out)
	if reply["status"] != "sent" {
		t.Fatalf("status = %v, stdout = %s", reply["status"], out)
	}
	if reply["runbook_path"] != "student-ops/runbooks/ERR_BACKUP_FAILED.md" {
		t.Fatalf("runbook_path = %v", reply["runbook_path"])
	}
	if reply["err_code"] != "ERR_BACKUP_FAILED" {
		t.Fatalf("err_code = %v", reply["err_code"])
	}

	got := bodies()
	if len(got) != 1 {
		t.Fatalf("channel deliveries = %d want 1", len(got))
	}
	for _, want := range []string{
		"err_code: ERR_BACKUP_FAILED",
		"runbook_path: student-ops/runbooks/ERR_BACKUP_FAILED.md",
		"app_id: backup-script",
	} {
		if !strings.Contains(got[0], want) {
			t.Fatalf("channel body missing %q:\n%s", want, got[0])
		}
	}
}

func TestRunAlertExitCodes(t *testing.T) {
	srv, _ := newRecordingWecomServer(t)
	validCfg := alertConfigPath(t, t.TempDir(), srv.URL)
	alertArgs := func(extra ...string) []string {
		return append([]string{"--config", validCfg, "alert",
			"--err-code", "ERR_BACKUP_FAILED", "--app-id", "a", "--environment", "e", "--summary", "s"}, extra...)
	}

	// 3：载荷类非法（err_code / severity / timestamp）。
	if got := run(alertArgs("--err-code", "x")); got != 3 {
		t.Fatalf("invalid err_code: exit = %d want 3", got)
	}
	if got := run(alertArgs("--severity", "P9_BAD")); got != 3 {
		t.Fatalf("invalid severity: exit = %d want 3", got)
	}
	if got := run(alertArgs("--timestamp", "yesterday")); got != 3 {
		t.Fatalf("invalid timestamp: exit = %d want 3", got)
	}

	// 4：配置缺失 / 权限非 0600 / 零启用通道。
	absent := filepath.Join(t.TempDir(), "absent.json")
	if got := run([]string{"--config", absent, "alert", "--err-code", "X_ERR", "--app-id", "a", "--environment", "e", "--summary", "s"}); got != 4 {
		t.Fatalf("missing config: exit = %d want 4", got)
	}
	dir := t.TempDir()
	loose := filepath.Join(dir, "notifier.json")
	if err := os.WriteFile(loose, []byte(`{"channels": {}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := run([]string{"--config", loose, "alert", "--err-code", "X_ERR", "--app-id", "a", "--environment", "e", "--summary", "s"}); got != 4 {
		t.Fatalf("loose perms config: exit = %d want 4", got)
	}
	strict := filepath.Join(dir, "strict.json")
	if err := os.WriteFile(strict, []byte(`{"state_dir": "`+filepath.ToSlash(dir)+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := run([]string{"--config", strict, "alert", "--err-code", "X_ERR", "--app-id", "a", "--environment", "e", "--summary", "s"}); got != 4 {
		t.Fatalf("zero channels: exit = %d want 4", got)
	}
}

func TestRunAlertSpoolFailExit5(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 不受目录权限限制，无法注入落盘失败（skip）")
	}
	// 通道不可达（保留端口必拒绝）+ spool 目录只读 → spool 兜底亦失败 → 5。
	stateDir := t.TempDir()
	spoolDir := filepath.Join(stateDir, defaultSpoolSubdir, "alerts")
	if err := os.MkdirAll(spoolDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stateDir, defaultSpoolSubdir, "dead"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(spoolDir, 0o500); err != nil {
		t.Fatal(err)
	}
	cfgPath := alertConfigPath(t, stateDir, "http://127.0.0.1:1/hook")
	code := run([]string{"--config", cfgPath, "alert",
		"--err-code", "ERR_BACKUP_FAILED", "--app-id", "x", "--environment", "prod", "--summary", "boom"})
	if code != 5 {
		t.Fatalf("exit code = %d want 5 (落盘兜底亦失败)", code)
	}
}

// ---- session 子命令 ----

const (
	cliHead1 = "1111111111111111111111111111111111111111"
	cliHead2 = "2222222222222222222222222222222222222222"
)

func TestRunSessionCLI(t *testing.T) {
	stateDir := t.TempDir()
	cfgPath := writeConfigFile(t, fmt.Sprintf(`{"state_dir": %q}`, filepath.ToSlash(stateDir)))
	sessionArgs := func(action string, extra ...string) []string {
		return append([]string{"--config", cfgPath, "session", action}, extra...)
	}
	register := []string{"--session-id", "sess-cli", "--repo-id", "751939740", "--pr-number", "7",
		"--head-sha", cliHead1, "--workflow-id", "2628005"}

	var status any
	out := captureStdout(t, func() {
		if got := run(sessionArgs("register", register...)); got != 0 {
			t.Fatalf("register: exit = %d want 0", got)
		}
	})
	if status = lastJSONMap(t, out)["status"]; status != "registered" {
		t.Fatalf("register status = %v, out=%s", status, out)
	}

	// 幂等重放：同四元组二次登记仅刷新展示字段（updated）。
	out = captureStdout(t, func() {
		if got := run(sessionArgs("register", register...)); got != 0 {
			t.Fatalf("re-register: exit = %d want 0", got)
		}
	})
	if status = lastJSONMap(t, out)["status"]; status != "updated" {
		t.Fatalf("re-register status = %v, out=%s", status, out)
	}

	// 非法 workflow-id → 用法错误 2。
	if got := run(sessionArgs("register", append([]string{"--session-id", "bad", "--repo-id", "1", "--pr-number", "1", "--head-sha", cliHead1}, "--workflow-id", "ab")...)); got != 2 {
		t.Fatalf("invalid workflow-id: exit = %d want 2", got)
	}

	// advance 更新 head_sha → 0。
	out = captureStdout(t, func() {
		if got := run(sessionArgs("advance", "--session-id", "sess-cli", "--head-sha", cliHead2)); got != 0 {
			t.Fatalf("advance: exit = %d want 0", got)
		}
	})
	m := lastJSONMap(t, out)
	if m["status"] != "advanced" || m["head_sha"] != cliHead2 {
		t.Fatalf("advance reply = %v, out=%s", m, out)
	}

	// list：会话可见，且 head_history（防回拨内部状态）绝不外泄。
	out = captureStdout(t, func() {
		if got := run(sessionArgs("list")); got != 0 {
			t.Fatalf("list: exit = %d want 0", got)
		}
	})
	if strings.Contains(out, "head_history") {
		t.Fatalf("head_history leaked to CLI list output: %s", out)
	}
	listed := lastJSONMap(t, out)
	sess, ok := listed["sess-cli"].(map[string]any)
	if !ok {
		t.Fatalf("session missing from list: %s", out)
	}
	if sess["head_sha"] != cliHead2 || sess["pr_number"] != float64(7) {
		t.Fatalf("listed session = %v", sess)
	}

	// close 幂等 → 0；未知会话 → 3。
	if got := run(sessionArgs("close", "--session-id", "sess-cli")); got != 0 {
		t.Fatalf("close: exit = %d want 0", got)
	}
	if got := run(sessionArgs("close", "--session-id", "no-such-session")); got != 3 {
		t.Fatalf("close unknown session: exit = %d want 3", got)
	}
	if got := run(sessionArgs("advance", "--session-id", "no-such-session", "--head-sha", cliHead1)); got != 3 {
		t.Fatalf("advance unknown session: exit = %d want 3", got)
	}
}

// ---- probe 子命令 ----

func TestRunProbeHealthyReturns0(t *testing.T) {
	srv, bodies := newRecordingWecomServer(t)
	// 环境无关确定性：巡检目标取临时目录，阈值抬到 100（使用率恒 ≤100）避免
	// 宿主机真实磁盘水位抖动造成偶发不合格；不配置 TLS endpoint。
	cfgPath := writeConfigFile(t, fmt.Sprintf(`{
		"state_dir": %q,
		"delivery": {"attempts": 1, "timeout_seconds": 1},
		"channels": {"wecom": {"enabled": true, "webhook_url": %q}},
		"probe": {"disk_paths": [%q], "disk_threshold_pct": 100, "inode_threshold_pct": 100}
	}`, filepath.ToSlash(t.TempDir()), srv.URL, filepath.ToSlash(t.TempDir())))

	out := captureStdout(t, func() {
		if got := run([]string{"--config", cfgPath, "probe"}); got != 0 {
			t.Fatalf("probe: exit = %d want 0", got)
		}
	})
	m := lastJSONMap(t, out)
	if m["unhealthy"] != float64(0) {
		t.Fatalf("unhealthy = %v, out=%s", m["unhealthy"], out)
	}
	results, ok := m["results"].([]any)
	if !ok || len(results) < 2 { // 至少 disk + inode 两项
		t.Fatalf("results = %v, out=%s", m["results"], out)
	}
	if got := bodies(); len(got) != 0 {
		t.Fatalf("healthy probe must not alert, got %d alerts", len(got))
	}
}

// ---- NOTIFIER_CONFIG 环境变量路径 ----

func TestRunUsesNotifierConfigEnvVar(t *testing.T) {
	stateDir := t.TempDir()
	cfgPath := writeConfigFile(t, fmt.Sprintf(`{"state_dir": %q}`, filepath.ToSlash(stateDir)))
	t.Setenv("NOTIFIER_CONFIG", cfgPath)

	// 不传 --config：会话登记成功且 sessions.json 落在 env 指定配置的 state_dir 下，
	// 证明 $NOTIFIER_CONFIG 已正确装载。
	out := captureStdout(t, func() {
		if got := run([]string{"session", "register", "--session-id", "sess-env",
			"--repo-id", "751939740", "--pr-number", "7", "--head-sha", cliHead1, "--workflow-id", "2628005"}); got != 0 {
			t.Fatalf("register via env config: exit = %d want 0", got)
		}
	})
	if status := lastJSONMap(t, out)["status"]; status != "registered" {
		t.Fatalf("status = %v, out=%s", status, out)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "sessions.json")); err != nil {
		t.Fatalf("sessions.json not created under NOTIFIER_CONFIG state_dir: %v", err)
	}
}

// ---- stdout 捕获与解析夹具 ----

// captureStdout 将进程 stdout 临时接到管道并返回 fn 运行期间的完整输出。
// slog JSON 行与 emitJSON 结果共用同一缓冲，最终结果恒为最后一行。
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	defer func() {
		os.Stdout = orig
		_ = r.Close()
	}()
	fn()
	_ = w.Close()
	raw, _ := io.ReadAll(r)
	return string(raw)
}

// lastJSONMap 解析捕获输出的最后一个非空 JSON 行（emitJSON 结果末尾写入）。
func lastJSONMap(t *testing.T, out string) map[string]any {
	t.Helper()
	var last string
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) != "" {
			last = strings.TrimSpace(line)
		}
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(last), &m); err != nil {
		t.Fatalf("last stdout line is not a JSON object: %q (full output: %q)", last, out)
	}
	return m
}
