package schema

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// manifestFixture 与 PRD.md §8.1 示例逐字段一致。
const manifestFixture = `{
  "schema_version": 1,
  "app_id": "student-app",
  "environment": "production",
  "release_id": "prod-129845102-1",
  "generation": 18,
  "source_repository_id": "881029384",
  "source_sha": "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b",
  "build_run_id": "129840019",
  "image": "ghcr.io/shipmate-demo/student-app@sha256:4b227777d4dd1fc61c6f884f48641d02b4d121d3fd328cb08b5531fcacdabf8a",
  "platform": "linux/amd64",
  "config_revision": "prod-cfg-v2",
  "migration_mode": "expand",
  "migration_target_version": 2,
  "migrations_sha256": "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
  "ops_commit": "3c59dc048e8850243be8079a5c74d079782190ab",
  "approval_run_id": "129845102",
  "approval_run_attempt": 1,
  "expires_at": "2026-11-26T10:00:00Z"
}`

const deployEventFixture = `{"timestamp":"2026-11-25T10:15:12Z","release_id":"prod-129845102-1","step":"verify_authorization","status":"success","duration_ms":642,"err_code":"","message":"verified ops run 129845102 and immutable commit 3c59dc0"}`

func TestDecodeStrictValidManifest(t *testing.T) {
	got, err := DecodeStrict[Manifest](strings.NewReader(manifestFixture), DefaultMaxBytes, NameManifest)
	if err != nil {
		t.Fatalf("expected fixture to decode, got error: %v", err)
	}
	if got.AppID != "student-app" || got.Generation != 18 || got.MigrationMode != "expand" {
		t.Fatalf("unexpected decoded fields: %+v", got)
	}
	if got.Image != "ghcr.io/shipmate-demo/student-app@sha256:4b227777d4dd1fc61c6f884f48641d02b4d121d3fd328cb08b5531fcacdabf8a" {
		t.Fatalf("image mismatch: %q", got.Image)
	}
}

// SEC08：嵌套重复 JSON 键必须在任意层级被拒绝。
func TestDecodeStrictRejectsDuplicateKeys(t *testing.T) {
	cases := []struct {
		name  string
		input string
		field string
	}{
		{"top-level duplicate", `{"a":1,"a":2}`, "a"},
		{"nested duplicate", `{"x":{"a":1,"a":2}}`, "x.a"},
		{"deep nested duplicate", `{"l1":{"l2":{"l3":{"dup":1,"dup":2}}}}`, "l1.l2.l3.dup"},
		{"duplicate inside array element", `[{"k":1},{"k":1,"k":2}]`, "k"},
		{"duplicate next to unique sibling", `{"a":1,"b":2,"a":3}`, "a"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := DecodeStrict[map[string]any](strings.NewReader(tc.input), DefaultMaxBytes, "")
			if !IsStrictError(err, ReasonDuplicateKey) {
				t.Fatalf("want duplicate_key rejection, got %v", err)
			}
			var se *Error
			asError(t, err, &se)
			if se.Field != tc.field {
				t.Fatalf("duplicate key located at %q, want %q", se.Field, tc.field)
			}
			// 类型引用错误时同样拒绝，与目标结构无关。
			if _, err2 := DecodeStrict[[]any](strings.NewReader(tc.input), DefaultMaxBytes, ""); !IsStrictError(err2, ReasonDuplicateKey) {
				t.Fatalf("array-typed decode must also reject duplicate keys, got %v", err2)
			}
		})
	}
}

// SEC08：重复键必须先于 Schema 校验被拦截（无需提供合法 manifest 结构）。
func TestDecodeStrictDuplicateKeyInsideManifestShape(t *testing.T) {
	tampered := strings.Replace(manifestFixture, `"generation": 18`, `"generation": 18, "generation": 19`, 1)
	_, err := DecodeStrict[Manifest](strings.NewReader(tampered), DefaultMaxBytes, NameManifest)
	if !IsStrictError(err, ReasonDuplicateKey) {
		t.Fatalf("duplicate key must be rejected before schema validation, got %v", err)
	}
}

func TestDecodeStrictRejectsUnknownField(t *testing.T) {
	// 带命名 Schema：additionalProperties:false 在 Schema 层拦截未知字段。
	bad := strings.Replace(manifestFixture, `"app_id": "student-app",`, `"app_id": "student-app", "command": "rm -rf /",`, 1)
	_, err := DecodeStrict[Manifest](strings.NewReader(bad), DefaultMaxBytes, NameManifest)
	if !IsStrictError(err, ReasonSchemaViolation) {
		t.Fatalf("with named schema want schema_violation, got %v", err)
	}
	if !strings.Contains(err.Error(), "'command'") {
		t.Fatalf("schema violation should name the offending field, got %v", err)
	}
	// 无命名 Schema：DisallowUnknownFields 在强类型解码层精确定位未知字段。
	_, err = DecodeStrict[Manifest](strings.NewReader(bad), DefaultMaxBytes, "")
	if !IsStrictError(err, ReasonUnknownField) {
		t.Fatalf("without schema want unknown_field, got %v", err)
	}
	var se *Error
	asError(t, err, &se)
	if se.Field != "command" {
		t.Fatalf("unknown field must be pinpointed, got %q (%v)", se.Field, err)
	}
}

// 体积上限：2MB 合法体放行，2MB+1B 拒绝为 size_limit（Broker 默认上限）。
func TestDecodeStrictSizeLimit(t *testing.T) {
	build := func(total int) string {
		const prefix = `{"padding":"`
		const suffix = `","ok":true}`
		pad := total - len(prefix) - len(suffix)
		if pad < 0 {
			panic("bad test sizing")
		}
		body := prefix + strings.Repeat("x", pad) + suffix
		if len(body) != total {
			t.Fatalf("test body sized %d, want %d", len(body), total)
		}
		return body
	}
	if _, err := DecodeStrict[map[string]any](strings.NewReader(build(2*1024*1024)), DefaultMaxBytes, ""); err != nil {
		t.Fatalf("exactly-at-limit body must pass, got %v", err)
	}
	_, err := DecodeStrict[map[string]any](strings.NewReader(build(2*1024*1024+1)), DefaultMaxBytes, "")
	if !IsStrictError(err, ReasonSizeLimit) {
		t.Fatalf("2MB+1B must be rejected as size_limit, got %v", err)
	}
	// 自定义更小上限同样硬拒绝。
	_, err = DecodeStrict[map[string]any](strings.NewReader(build(4096+1)), 4096, "")
	if !IsStrictError(err, ReasonSizeLimit) {
		t.Fatalf("custom limit must be enforced, got %v", err)
	}
}

func TestDecodeStrictRejectsTrailingTokens(t *testing.T) {
	cases := []struct {
		name  string
		input string
	}{
		{"second document", `{"a":1} {"b":2}`},
		{"trailing scalar", `{"a":1} 5`},
		{"trailing open brace", `{"a":1} {`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := DecodeStrict[map[string]any](strings.NewReader(tc.input), DefaultMaxBytes, "")
			if !IsStrictError(err, ReasonTrailingToken) {
				t.Fatalf("want trailing_token rejection, got %v", err)
			}
		})
	}
}

func TestDecodeStrictMalformedJSON(t *testing.T) {
	cases := []string{"", "   ", "{", `{"a":}`, `{'a':1}`, "[1,", "nul"}
	for _, in := range cases {
		_, err := DecodeStrict[map[string]any](strings.NewReader(in), DefaultMaxBytes, "")
		if !IsStrictError(err, ReasonMalformed) {
			t.Fatalf("input %q must be rejected as malformed_json, got %v", in, err)
		}
	}
}

func TestDecodeStrictTypeMismatch(t *testing.T) {
	_, err := DecodeStrict[Manifest](strings.NewReader(strings.Replace(manifestFixture, `"generation": 18`, `"generation": "18"`, 1)), DefaultMaxBytes, NameManifest)
	if !IsStrictError(err, ReasonTypeMismatch) && !IsStrictError(err, ReasonSchemaViolation) {
		t.Fatalf("string generation must be rejected, got %v", err)
	}
}

func TestValidateSchemaViolations(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(string) string
	}{
		{"missing field", func(s string) string { return strings.Replace(s, `"approval_run_attempt": 1,`, "", 1) }},
		{"bad migration_mode", func(s string) string {
			return strings.Replace(s, `"migration_mode": "expand"`, `"migration_mode": "contract"`, 1)
		}},
		{"image without digest", func(s string) string {
			return strings.Replace(s, `@sha256:4b227777d4dd1fc61c6f884f48641d02b4d121d3fd328cb08b5531fcacdabf8a`, `:latest`, 1)
		}},
		{"uppercase digest", func(s string) string {
			return strings.Replace(s, `@sha256:4b2277`, `@sha256:4B2277`, 1)
		}},
		{"extra field", func(s string) string {
			return strings.Replace(s, `"expires_at": "2026-11-26T10:00:00Z"`, `"expires_at": "2026-11-26T10:00:00Z", "sql_url": "postgres://x"`, 1)
		}},
		{"bad expiry", func(s string) string {
			return strings.Replace(s, `"expires_at": "2026-11-26T10:00:00Z"`, `"expires_at": "tomorrow"`, 1)
		}},
		{"generation zero", func(s string) string { return strings.Replace(s, `"generation": 18`, `"generation": 0`, 1) }},
		{"environment not production", func(s string) string {
			return strings.Replace(s, `"environment": "production"`, `"environment": "staging"`, 1)
		}},
		{"expand with zero target", func(s string) string {
			return strings.Replace(s, `"migration_target_version": 2`, `"migration_target_version": 0`, 1)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := Validate(NameManifest, []byte(tc.mutate(manifestFixture)))
			if !IsStrictError(err, ReasonSchemaViolation) {
				t.Fatalf("want schema_violation, got %v", err)
			}
		})
	}
	// 展望 future: none 模式允许 target 0。
	noneMode := strings.Replace(strings.Replace(manifestFixture, `"migration_mode": "expand"`, `"migration_mode": "none"`, 1), `"migration_target_version": 2`, `"migration_target_version": 0`, 1)
	if err := Validate(NameManifest, []byte(noneMode)); err != nil {
		t.Fatalf("none mode with target 0 must pass: %v", err)
	}
}

func TestValidateJournalAndCandidateFixture(t *testing.T) {
	journal := `{
  "schema_version": 1,
  "in_progress": true,
  "release_id": "prod-129845102-1",
  "generation": 18,
  "manifest_hash": "8f434346648f6b96df89dda901c5176b10a6d83961dd3c1ac88b59b2dc327aa4",
  "phase": "Switching",
  "previous_slot": "blue",
  "target_slot": "green",
  "target_image": "ghcr.io/shipmate-demo/student-app@sha256:4b227777d4dd1fc61c6f884f48641d02b4d121d3fd328cb08b5531fcacdabf8a",
  "migration_mode": "expand",
  "migration_completed": true,
  "updated_at": "2026-11-25T10:15:27Z"
}`
	got, err := DecodeStrict[Journal](strings.NewReader(journal), DefaultMaxBytes, NameJournal)
	if err != nil {
		t.Fatalf("journal fixture must decode: %v", err)
	}
	if got.Phase != PhaseSwitching || got.TargetSlot != SlotGreen {
		t.Fatalf("journal fields mismatch: %+v", got)
	}
	badPhase := strings.Replace(journal, `"phase": "Switching"`, `"phase": "Rebooting"`, 1)
	if err := Validate(NameJournal, []byte(badPhase)); !IsStrictError(err, ReasonSchemaViolation) {
		t.Fatalf("unknown journal phase must be rejected, got %v", err)
	}

	// 首版部署无 previous 槽位，并携带 Switching 收敛与迁移退出码绑定。
	firstDeploy := `{
  "schema_version": 1,
  "in_progress": true,
  "release_id": "prod-129845102-1",
  "generation": 1,
  "manifest_hash": "8f434346648f6b96df89dda901c5176b10a6d83961dd3c1ac88b59b2dc327aa4",
  "phase": "Switching",
  "previous_slot": "",
  "target_slot": "green",
  "target_image": "ghcr.io/shipmate-demo/student-app@sha256:4b227777d4dd1fc61c6f884f48641d02b4d121d3fd328cb08b5531fcacdabf8a",
  "target_source_sha": "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b",
  "migration_mode": "expand",
  "migration_target_version": 2,
  "migration_completed": false,
  "migration_exit_code": 42,
  "updated_at": "2026-11-25T10:15:27Z"
}`
	gotFirst, err := DecodeStrict[Journal](strings.NewReader(firstDeploy), DefaultMaxBytes, NameJournal)
	if err != nil {
		t.Fatalf("first-deploy journal must decode: %v", err)
	}
	if gotFirst.TargetSourceSHA == "" || gotFirst.MigrationExitCode != 42 || gotFirst.MigrationTargetVersion != 2 {
		t.Fatalf("journal reconcile bindings lost: %+v", gotFirst)
	}
	for _, bad := range []struct{ name, old, new string }{
		{"target_source_sha", `"target_source_sha": "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b"`, `"target_source_sha": "not-a-sha"`},
		{"migration_exit_code", `"migration_exit_code": 42`, `"migration_exit_code": 99`},
		{"target_slot", `"target_slot": "green"`, `"target_slot": ""`},
	} {
		if err := Validate(NameJournal, []byte(strings.Replace(firstDeploy, bad.old, bad.new, 1))); !IsStrictError(err, ReasonSchemaViolation) {
			t.Fatalf("journal %s violation must be rejected, got %v", bad.name, err)
		}
	}

	state := `{
  "schema_version": 1,
  "active_slot": "green",
  "active_release_id": "prod-129845102-1",
  "active_image": "ghcr.io/shipmate-demo/student-app@sha256:4b227777d4dd1fc61c6f884f48641d02b4d121d3fd328cb08b5531fcacdabf8a",
  "active_generation": 18,
  "previous_slot": "blue",
  "previous_release_id": "prod-129845101-1",
  "applied_schema_version": 2,
  "last_successful_generation": 18,
  "failed_release_ids": ["prod-129845100-1"],
  "manual_required": false,
  "updated_at": "2026-11-25T10:16:02Z"
}`
	if _, err := DecodeStrict[DeployerState](strings.NewReader(state), DefaultMaxBytes, NameDeployerState); err != nil {
		t.Fatalf("deployer state fixture must decode: %v", err)
	}
	for _, bad := range []struct{ name, old, new string }{
		{"unknown_field", `"manual_required": false`, `"manual_required": false, "bypass": true`},
		{"active_slot", `"active_slot": "green"`, `"active_slot": "purple"`},
		{"failed_release_ids_type", `"failed_release_ids": ["prod-129845100-1"]`, `"failed_release_ids": "prod-129845100-1"`},
		{"latest_image_no_digest", `"active_image": "ghcr.io/shipmate-demo/student-app@sha256:4b227777d4dd1fc61c6f884f48641d02b4d121d3fd328cb08b5531fcacdabf8a"`, `"active_image": "ghcr.io/shipmate-demo/student-app:latest"`},
		{"non_utc_timestamp", `"updated_at": "2026-11-25T10:16:02Z"`, `"updated_at": "2026-11-25T10:16:02+08:00"`},
		{"bad_release_id", `"active_release_id": "prod-129845102-1"`, `"active_release_id": "Bad Release"`},
		{"bad_failed_release_id", `"failed_release_ids": ["prod-129845100-1"]`, `"failed_release_ids": ["Bad Release"]`},
		{"bad_manifest_hash", `"active_generation": 18`, `"active_manifest_hash": "not-a-hash", "active_generation": 18`},
	} {
		if err := Validate(NameDeployerState, []byte(strings.Replace(state, bad.old, bad.new, 1))); !IsStrictError(err, ReasonSchemaViolation) {
			t.Fatalf("deployer state %s violation must be rejected, got %v", bad.name, err)
		}
	}
	missingRequired := strings.Replace(state, `"manual_required": false,`, "", 1)
	if err := Validate(NameDeployerState, []byte(missingRequired)); !IsStrictError(err, ReasonSchemaViolation) {
		t.Fatalf("deployer state missing manual_required must be rejected, got %v", err)
	}

	candidate := `{
  "schema_version": 1,
  "app_id": "student-app",
  "source_repository_id": "881029384",
  "source_sha": "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b",
  "build_run_id": "129840019",
  "image": "ghcr.io/shipmate-demo/student-app@sha256:4b227777d4dd1fc61c6f884f48641d02b4d121d3fd328cb08b5531fcacdabf8a",
  "platform": "linux/amd64",
  "migrations_sha256": "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
  "highest_migration_version": 2
}`
	if _, err := DecodeStrict[Candidate](strings.NewReader(candidate), DefaultMaxBytes, NameCandidate); err != nil {
		t.Fatalf("candidate fixture must decode: %v", err)
	}
	if err := Validate(NameCandidate, []byte(strings.Replace(candidate, `"schema_version": 1,`, `"schema_version": 1, "environment": "staging",`, 1))); !IsStrictError(err, ReasonSchemaViolation) {
		t.Fatalf("candidate must not accept environment field, got %v", err)
	}
}

// 初始空 state（仅必填字段）必须合法。
func TestValidateDeployerStateInitialEmpty(t *testing.T) {
	minimal := `{"schema_version":1,"last_successful_generation":0,"failed_release_ids":[],"manual_required":false,"updated_at":"2026-11-25T10:00:00Z"}`
	if _, err := DecodeStrict[DeployerState](strings.NewReader(minimal), DefaultMaxBytes, NameDeployerState); err != nil {
		t.Fatalf("initial empty state must be valid: %v", err)
	}
}

// TestValidateHostPolicy 正例与负例（对齐 student-ops/policies/host-policy.json）。
func TestValidateHostPolicy(t *testing.T) {
	good := `{"schema_version":1,"app_id":"student-app","environment":"production","app_repo_id":"881029384","ops_repo_id":"881029385","release_workflow_id":"104211893","image_registry_prefixes":["ghcr.io/shipmate-demo/"],"allowed_config_revisions":["prod-cfg-v1","prod-cfg-v2"],"ops_scripts_sha256":{"scripts/backup-db.sh":"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"}}`
	if _, err := DecodeStrict[map[string]any](strings.NewReader(good), DefaultMaxBytes, NameHostPolicy); err != nil {
		t.Fatalf("valid host policy must decode: %v", err)
	}
	solo := strings.Replace(good, "{", `{"approval_mode":"solo","app_profile":"web-stateless",`, 1)
	if err := Validate(NameHostPolicy, []byte(solo)); err != nil {
		t.Fatalf("valid solo stateless policy: %v", err)
	}
	// 零值脚手架（bootstrap.sh 写入）通过结构校验，语义检查由 releaseauth 兜底。
	scaffold := `{"schema_version":1,"app_id":"student-app","environment":"production","app_repo_id":"0","ops_repo_id":"0","release_workflow_id":"0","image_registry_prefixes":[],"allowed_config_revisions":[],"ops_scripts_sha256":{}}`
	if err := Validate(NameHostPolicy, []byte(scaffold)); err != nil {
		t.Fatalf("zero-value scaffold must pass structural validation: %v", err)
	}
	for _, bad := range []struct{ name, body string }{
		{"missing required", `{"schema_version":1,"app_id":"student-app","environment":"production","app_repo_id":"881029384","ops_repo_id":"881029385","image_registry_prefixes":[],"allowed_config_revisions":[],"ops_scripts_sha256":{}}`},
		{"non sha256 value", strings.Replace(good, `"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"`, `"not-a-hash"`, 1)},
		{"invalid approval_mode", strings.Replace(solo, "solo", "auto", 1)},
		{"invalid app_profile", strings.Replace(solo, "web-stateless", "web", 1)},
		{"extra with optional fields", strings.Replace(solo, "{", `{"extra":true,`, 1)},
		{"non decimal release_workflow_id", strings.Replace(good, `"104211893"`, `"10a211893"`, 1)},
		{"ops_scripts_key with ..", strings.Replace(good, `"scripts/backup-db.sh":`, `"../evil.sh":`, 1)},
		{"ops_scripts_key absolute path", strings.Replace(good, `"scripts/backup-db.sh":`, `"/etc/passwd":`, 1)},
		{"unknown field", strings.Replace(good, `"ops_scripts_sha256":{`, `"sql_url":"postgres://x","ops_scripts_sha256":{`, 1)},
	} {
		if err := Validate(NameHostPolicy, []byte(bad.body)); !IsStrictError(err, ReasonSchemaViolation) {
			t.Fatalf("host policy %s must be rejected, got %v", bad.name, err)
		}
	}
}

func TestValidateDeployEventSchema(t *testing.T) {
	if err := Validate(NameDeployEvent, []byte(deployEventFixture)); err != nil {
		t.Fatalf("event fixture must validate: %v", err)
	}
	failure := `{"timestamp":"2026-11-25T10:15:12Z","release_id":"prod-129845102-1","step":"switch_caddy_route","status":"failure","duration_ms":30,"err_code":"","message":"boom"}`
	if err := Validate(NameDeployEvent, []byte(failure)); !IsStrictError(err, ReasonSchemaViolation) {
		t.Fatalf("failure without err_code must be rejected, got %v", err)
	}
	fixedFailure := strings.Replace(failure, `"err_code":""`, `"err_code":"ManualRequired"`, 1)
	if err := Validate(NameDeployEvent, []byte(fixedFailure)); err != nil {
		t.Fatalf("failure with err_code must validate: %v", err)
	}
	successWithCode := strings.Replace(deployEventFixture, `"err_code":""`, `"err_code":"X"`, 1)
	if err := Validate(NameDeployEvent, []byte(successWithCode)); !IsStrictError(err, ReasonSchemaViolation) {
		t.Fatalf("success with err_code must be rejected, got %v", err)
	}
}

func TestValidateMCPInputs(t *testing.T) {
	// repo.read
	for _, value := range []string{`{"workspace_diff":""}`, `{"workspace_diff":"diff --git ..."}`} {
		if input, err := DecodeStrict[MCPRepoReadInput](strings.NewReader(value), DefaultMaxBytes, NameMCPRepoRead); err != nil || input.WorkspaceDiff == nil {
			t.Fatalf("workspace: %v", err)
		}
	}
	if err := Validate(NameMCPRepoRead, []byte(`{"paths":["cmd/app/main.go","internal/",".github/workflows/ci.yaml",".env.example"]}`)); err != nil {
		t.Fatalf("valid repo.read paths rejected: %v", err)
	}
	for _, bad := range []string{
		`{"paths":["a"],"workspace_diff":""}`,
		`{"workspace_diff":null}`,
		`{"workspace_diff":"","head_sha":"override"}`,
		`{"paths":["../escape"]}`,
		`{"paths":["a/../b"]}`,
		`{"paths":["/abs"]}`,
		`{"paths":["."]}`,
		`{"paths":["dir//x"]}`,
		`{"paths":[]}`,
		`{"paths":["a"] ,"extra":1}`,
		`{"paths":["ok"],"limit":5}`,
	} {
		if err := Validate(NameMCPRepoRead, []byte(bad)); !IsStrictError(err, ReasonSchemaViolation) {
			t.Fatalf("repo.read input %q must be rejected, got %v", bad, err)
		}
	}

	// sandbox.build
	ok := `{"snapshot_id":"` + strings.Repeat("ab", 32) + `","preset":"standard-amd64","idempotency_key":"run-001"}`
	if _, err := DecodeStrict[MCPSandboxBuildInput](strings.NewReader(ok), DefaultMaxBytes, NameMCPSandboxBuild); err != nil {
		t.Fatalf("valid sandbox.build rejected: %v", err)
	}
	for _, bad := range []string{
		`{"snapshot_id":"deadbeef","preset":"p","idempotency_key":"k"}`,
		`{"snapshot_id":"` + strings.Repeat("AB", 32) + `","preset":"p","idempotency_key":"k"}`,
		`{"preset":"p","idempotency_key":"k"}`,
		`{"snapshot_id":"` + strings.Repeat("ab", 32) + `","preset":"p","idempotency_key":"k","session_id":"override"}`,
	} {
		if err := Validate(NameMCPSandboxBuild, []byte(bad)); !IsStrictError(err, ReasonSchemaViolation) {
			t.Fatalf("sandbox.build input must be rejected: %q → %v", bad, err)
		}
	}

	// proposal.submit
	okProposal := `{"base_sha":"9f86d081884c7d659a2feaa0c55ad015a3bf4f1b","expected_head_sha":"3c59dc048e8850243be8079a5c74d079782190ab","title":"containerize","body":"multi-stage","unified_diff":"--- a/Dockerfile\n+++ b/Dockerfile\n"}`
	if _, err := DecodeStrict[MCPProposalSubmitInput](strings.NewReader(okProposal), DefaultMaxBytes, NameMCPProposalSub); err != nil {
		t.Fatalf("valid proposal.submit rejected: %v", err)
	}
	for _, bad := range []string{
		`{"base_sha":"9f86d081884c7d659a2feaa0c55ad015a3bf4f1b","expected_head_sha":"3c59dc048e8850243be8079a5c74d079782190ab","title":"","body":"","unified_diff":""}`,
		`{}`,
		`{"base_sha":"9f86d081884c7d659a2feaa0c55ad015a3bf4f1b","expected_head_sha":"3c59dc048e8850243be8079a5c74d079782190ab","title":"t","body":"b","unified_diff":"d","force":true}`,
	} {
		if err := Validate(NameMCPProposalSub, []byte(bad)); !IsStrictError(err, ReasonSchemaViolation) {
			t.Fatalf("proposal.submit input must be rejected: %q → %v", bad, err)
		}
	}

	// ci.read
	if _, err := DecodeStrict[MCPCIReadInput](strings.NewReader(`{}`), DefaultMaxBytes, NameMCPCIRead); err != nil {
		t.Fatalf("empty ci.read (latest) must pass: %v", err)
	}
	if _, err := DecodeStrict[MCPCIReadInput](strings.NewReader(`{"run_id":"129840019"}`), DefaultMaxBytes, NameMCPCIRead); err != nil {
		t.Fatalf("run_id ci.read must pass: %v", err)
	}
	if err := Validate(NameMCPCIRead, []byte(`{"run_id":"12a"}`)); !IsStrictError(err, ReasonSchemaViolation) {
		t.Fatalf("non-numeric run_id must be rejected, got %v", err)
	}
}

func TestValidateUnknownSchema(t *testing.T) {
	err := Validate("no.such.schema", []byte(`{}`))
	if !IsStrictError(err, ReasonUnknownSchema) {
		t.Fatalf("unknown schema name must be rejected, got %v", err)
	}
	var se *Error
	asError(t, err, &se)
	if !strings.Contains(se.Detail, "manifest") {
		t.Fatalf("error should list known schemas, got %v", err)
	}
}

func TestNamesAndRaw(t *testing.T) {
	names := Names()
	want := []string{
		NameCandidate, NameDeployEvent, NameDeployerState, NameHostPolicy, NameJournal, NameManifest,
		NameMCPCIRead, NameMCPProposalSub, NameMCPRepoRead, NameMCPSandboxBuild,
		NameRequestsProd,
	}
	if len(names) != len(want) {
		t.Fatalf("schema registry has %d names, want %d: %v", len(names), len(want), names)
	}
	for i := range names {
		if names[i] != want[i] {
			t.Fatalf("names sorted mismatch at %d: %q != %q", i, names[i], want[i])
		}
	}
	raw, ok := Raw(NameManifest)
	if !ok || !strings.Contains(raw, `"required"`) {
		t.Fatalf("Raw(manifest) must expose schema text")
	}
	if _, ok := Raw("nope"); ok {
		t.Fatalf("Raw of unknown name must not exist")
	}
}

// ReadBounded 供 notifier（Webhook 1MB）等复用同一硬上限语义。
func TestReadBounded(t *testing.T) {
	data, err := ReadBounded(bytes.NewReader([]byte("hello")), 10)
	if err != nil || string(data) != "hello" {
		t.Fatalf("ReadBounded small body failed: %v", err)
	}
	if _, err := ReadBounded(bytes.NewReader([]byte("hello world")), 5); !IsStrictError(err, ReasonSizeLimit) {
		t.Fatalf("want size_limit, got %v", err)
	}
	if _, err := ReadBounded(bytes.NewReader([]byte("hello")), 0); err != nil {
		t.Fatalf("maxBytes<=0 must mean default limit, got %v", err)
	}
}

func TestErrorFormatting(t *testing.T) {
	e := &Error{Reason: ReasonDuplicateKey, Field: "a.b", Detail: "duplicate object key \"b\""}
	msg := e.Error()
	for _, want := range []string{ErrCodeSchemaStrict, "reason=duplicate_key", "field=a.b"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("error message %q missing %q", msg, want)
		}
	}
}

func asError(t *testing.T, err error, target **Error) {
	t.Helper()
	if !IsStrictError(err, "") || err == nil {
		t.Fatalf("expected *schema.Error, got %v", err)
	}
	se, ok := err.(*Error)
	if !ok {
		t.Fatalf("concrete type is %T, want *schema.Error", err)
	}
	*target = se
	// JSON 可序列化便于日志排查与 HTTP 错误回写。
	b, jerr := json.Marshal(se)
	if jerr != nil || !strings.Contains(string(b), `"code":"`+ErrCodeSchemaStrict+`"`) {
		t.Fatalf("schema.Error must serialize with code: %v %s", jerr, b)
	}
}
