package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fixtures 写入可解析的 host-policy/profile 及模板占位，全部指向临时目录。
func fixtures(t *testing.T) (root string) {
	t.Helper()
	root = t.TempDir()
	must := func(rel, body string) {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	must("host-policy.json", `{
  "schema_version": 1,
  "app_id": "student-app",
  "environment": "production",
  "app_repo_id": "881029384",
  "ops_repo_id": "881029385",
  "release_workflow_id": "104211893",
  "image_registry_prefixes": ["ghcr.io/shipmate-demo/"],
  "allowed_config_revisions": ["prod-cfg-v2"],
  "ops_scripts_sha256": {"scripts/backup-db.sh": "`+strings.Repeat("a", 64)+`"}
}`)
	must("profile.conf", "tls_mode=http\ncors_mode=open\nexternal_url=https://student.example.com\n")
	must("config/prod-cfg-v2.yaml", "server:\n  addr: :8080\n")
	must("templates/Caddyfile.tmpl", "# template\n")
	must("templates/compose.slot.yaml", "# slot\n")
	must("templates/compose.migrate.yaml", "# migrate\n")
	must("scripts/backup-db.sh", "#!/bin/sh\nexit 0\n")

	t.Setenv("STUDENT_DEPLOYER_STATE_DIR", filepath.Join(root, "state"))
	t.Setenv("STUDENT_DEPLOYER_LOCK_FILE", filepath.Join(root, "deployer.lock"))
	t.Setenv("STUDENT_DEPLOYER_HOST_POLICY", filepath.Join(root, "host-policy.json"))
	t.Setenv("STUDENT_DEPLOYER_PROFILE_CONF", filepath.Join(root, "profile.conf"))
	t.Setenv("STUDENT_DEPLOYER_CONFIG_DIR", filepath.Join(root, "config"))
	t.Setenv("STUDENT_DEPLOYER_CADDYFILE", filepath.Join(root, "etc", "caddy", "Caddyfile"))
	t.Setenv("STUDENT_DEPLOYER_TEMPLATE_DIR", filepath.Join(root, "templates"))
	t.Setenv("STUDENT_DEPLOYER_BACKUP_SCRIPT", filepath.Join(root, "scripts", "backup-db.sh"))
	t.Setenv("STUDENT_DEPLOYER_GITHUB_TOKEN", "")
	t.Setenv("STUDENT_DEPLOYER_LOG_LEVEL", "error")
	return root
}

func TestUsageAndFlagErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want int
	}{
		{"help", []string{"--help"}, 0},
		{"help_word", []string{"help"}, 0},
		{"unknown_flag", []string{"--nope", "apply"}, 2},
		{"no_command", []string{}, 2},
		{"unknown_command", []string{"deploy"}, 2},
		{"force_with_rollback", []string{"rollback", "--force"}, 2},
		{"extra_arg", []string{"apply", "extra"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := run(tc.args); got != tc.want {
				t.Fatalf("run(%v) = %d, want %d", tc.args, got, tc.want)
			}
		})
	}
}

func TestStatusReportsEmptySnapshot(t *testing.T) {
	fixtures(t)
	if got := run([]string{"status"}); got != 0 {
		t.Fatalf("status on a fresh host must exit 0, got %d", got)
	}
	// 首次运行不得留下 journal（无在途事务）但必须落 state.json 之外零副作用。
	if _, err := os.Stat(filepath.Join(os.Getenv("STUDENT_DEPLOYER_STATE_DIR"), "journal.json")); !os.IsNotExist(err) {
		t.Fatalf("status must not create a journal, got %v", err)
	}
}

func TestApplyFailsClosedWithoutPinnedBackupScript(t *testing.T) {
	root := fixtures(t)
	// host-policy 未固化 backup-db.sh 的 SHA256：装配阶段即拒绝，不得进入发布流程。
	if err := os.WriteFile(filepath.Join(root, "host-policy.json"), []byte(`{
  "schema_version": 1,
  "app_id": "student-app",
  "environment": "production",
  "app_repo_id": "881029384",
  "ops_repo_id": "881029385",
  "release_workflow_id": "104211893",
  "image_registry_prefixes": ["ghcr.io/shipmate-demo/"],
  "allowed_config_revisions": ["prod-cfg-v2"],
  "ops_scripts_sha256": {}
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := run([]string{"apply"}); got != 1 {
		t.Fatalf("unpinned backup script must fail closed with exit 1, got %d", got)
	}
}

func TestStateContractRoundTrip(t *testing.T) {
	root := fixtures(t)
	stateDir := filepath.Join(root, "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{
  "schema_version": 1,
  "active_slot": "green",
  "active_release_id": "prod-1-1",
  "active_generation": 1,
  "last_successful_generation": 1,
  "applied_schema_version": 2,
  "failed_release_ids": ["prod-1-0"],
  "manual_required": true,
  "manual_required_reason": "rollback target unhealthy",
  "updated_at": "2026-11-25T10:00:00Z"
}`
	if err := os.WriteFile(filepath.Join(stateDir, "state.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	// ManualRequired 冻结自动轮询：无 --force 时必须返回 ERR_MANIFEST_UNAUTHORIZED 之外的冻结拒绝。
	if got := run([]string{"apply"}); got == 0 {
		t.Fatalf("ManualRequired state must not let apply succeed")
	}

	// 篡改 state.json（未知字段）→ ERR_STATE_DAMAGED 而非静默忽略。
	tampered := strings.Replace(body, `"manual_required": true`, `"manual_required": true, "bypass": true`, 1)
	if err := os.WriteFile(filepath.Join(stateDir, "state.json"), []byte(tampered), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := run([]string{"status"}); got == 0 {
		t.Fatalf("tampered state must fail closed, got exit 0")
	}
}

// status 的 JSON 结构由 internal/statemachine.StatusReport 契约覆盖；此处断言
// 命令在空宿主上可解析状态契约并输出可解码 JSON。
func TestStatusEmitsDecodableJSON(t *testing.T) {
	fixtures(t)
	out := captureStdout(t, func() int { return run([]string{"status"}) })
	var report map[string]any
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("status stdout is not JSON: %v\n%s", err, out)
	}
	for _, key := range []string{"generated_at", "active", "journal_in_progress", "route_detected"} {
		if _, ok := report[key]; !ok {
			t.Fatalf("status report missing %q: %s", key, out)
		}
	}
}

// captureStdout 重定向 os.Stdout 收集命令输出。
func captureStdout(t *testing.T, fn func() int) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stdout
	os.Stdout = w
	code := fn()
	os.Stdout = orig
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if code != 0 {
		t.Fatalf("command exit %d", code)
	}
	return string(raw)
}

func TestGitHubTokenFile(t *testing.T) {
	t.Setenv("STUDENT_DEPLOYER_GITHUB_TOKEN", "")
	path := filepath.Join(t.TempDir(), "credential")
	t.Setenv("STUDENT_DEPLOYER_GITHUB_TOKEN_FILE", path)
	reject := func() {
		t.Helper()
		if got, err := githubToken(); err == nil || got != "" || strings.Contains(err.Error(), "test-credential") {
			t.Fatal("invalid file or conflicting credentials must fail without revealing token")
		}
	}
	reject()
	for _, data := range []string{"\n", "test-credential\nextra"} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		reject()
	}
	if err := os.WriteFile(path, []byte("test-credential\n"), 0400); err != nil {
		t.Fatal(err)
	}
	if got, err := githubToken(); err != nil || got != "test-credential" {
		t.Fatal("failed to read private credential")
	}
	t.Setenv("STUDENT_DEPLOYER_GITHUB_TOKEN", "other")
	reject()
	t.Setenv("STUDENT_DEPLOYER_GITHUB_TOKEN", "")
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	reject()
	t.Setenv("STUDENT_DEPLOYER_GITHUB_TOKEN_FILE", "")
	reject()
}
