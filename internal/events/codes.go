package events

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ---------------------------------------------------------------------------
// 全局标准错误码字典（与 implementation.md §2.2 逐字对齐）
// ---------------------------------------------------------------------------

// Broker 域错误码。
const (
	// ErrCodeAuthInvalid：缺失/无效 mTLS 证书、过期或已吊销 session_token、
	// 跨会话资源引用（HTTP 401/403，写哈希链 rejected 审计）。
	ErrCodeAuthInvalid = "ERR_AUTH_INVALID"
	// ErrCodeSchemaStrict：未知字段、重复 JSON 键、超 2MB 或不满足 JSON Schema
	// （HTTP 400 拒绝）。internal/schema 输出的错误与该码语义一致。
	ErrCodeSchemaStrict = "ERR_SCHEMA_STRICT"
	// ErrCodePolicyProtectedPath：触碰受保护控制路径、修改历史迁移或含破坏性 SQL
	// （写远端 Git 对象前拦截）。
	ErrCodePolicyProtectedPath = "ERR_POLICY_PROTECTED_PATH"
	// ErrCodeAuditUnavailable：本地哈希链 fsync 失败或 Outbox 积压超限
	//（Fail-Closed：HTTP 503）。internal/audit 输出的错误与该码语义一致。
	ErrCodeAuditUnavailable = "ERR_AUDIT_UNAVAILABLE"
)

// 迁移容器（/app/app migrate）错误码与精确退出码（41–44）。
const (
	ExitMigrationBundleMismatch = 41 // 镜像内迁移树哈希与 manifest.migrations_sha256 不符
	ExitMigrationLockBusy       = 42 // pg_try_advisory_lock 等待超 5s 未获锁
	ExitMigrationDriftOrTamper  = 43 // schema_migrations 历史 Checksum 漂移或高于 target
	ExitMigrationSQLFailed      = 44 // 新增 .up.sql 执行报错或超 statement_timeout=30s

	ErrCodeMigrationBundleMismatch = "ERR_MIGRATION_BUNDLE_MISMATCH"
	ErrCodeMigrationLockBusy       = "ERR_MIGRATION_LOCK_BUSY"
	ErrCodeMigrationDriftOrTamper  = "ERR_MIGRATION_DRIFT_OR_TAMPER"
	ErrCodeMigrationSQLFailed      = "ERR_MIGRATION_SQL_FAILED"
)

// Deployer 域状态码与错误码。
const (
	// CodeAlreadyApplied：当前已生效 release_id 且规范化 manifest_hash 一致，
	// 退出码 0，零副作用。
	CodeAlreadyApplied = "ALREADY_APPLIED"
	// ErrCodeManifestUnauthorized：来源仓/workflow/审批 Job 不符、ops_commit 绑定
	// 不符、过期、低序号或异哈希，拒绝拉取镜像与迁移。
	ErrCodeManifestUnauthorized = "ERR_MANIFEST_UNAUTHORIZED"
	// ErrCodeDependencyDBDown：预检或观察窗口判定共享 PostgreSQL 整体不可达，
	// 发送依赖故障告警，禁止盲乱切流。
	ErrCodeDependencyDBDown = "ERR_DEPENDENCY_DB_DOWN"
	// CodeInitialDeployFailed：空白环境首次部署失败，无历史 previous 槽位可回退。
	CodeInitialDeployFailed = "INITIAL_DEPLOY_FAILED"
	// CodeManualRequired：回滚时 previous 旧槽位亦不健康，冻结自动轮询并发送
	// P0_CRITICAL 人工值守告警。注意：字典原文为大小写混合形态。
	CodeManualRequired = "ManualRequired"
)

// ErrCodes 返回全部标准错误码（排序稳定），用于与 implementation.md 字典及
// student-ops/runbooks/ 一一对应性核对。
func ErrCodes() []string {
	return []string{
		ErrCodeAuthInvalid,
		ErrCodeSchemaStrict,
		ErrCodePolicyProtectedPath,
		ErrCodeAuditUnavailable,
		ErrCodeMigrationBundleMismatch,
		ErrCodeMigrationLockBusy,
		ErrCodeMigrationDriftOrTamper,
		ErrCodeMigrationSQLFailed,
		CodeAlreadyApplied,
		ErrCodeManifestUnauthorized,
		ErrCodeDependencyDBDown,
		CodeInitialDeployFailed,
		CodeManualRequired,
	}
}

// MigrateErrCode 将迁移容器退出码（41–44）映射为标准错误码；未知退出码返回 false。
func MigrateErrCode(exitCode int) (string, bool) {
	switch exitCode {
	case ExitMigrationBundleMismatch:
		return ErrCodeMigrationBundleMismatch, true
	case ExitMigrationLockBusy:
		return ErrCodeMigrationLockBusy, true
	case ExitMigrationDriftOrTamper:
		return ErrCodeMigrationDriftOrTamper, true
	case ExitMigrationSQLFailed:
		return ErrCodeMigrationSQLFailed, true
	default:
		return "", false
	}
}

// MigrateExitCode 将迁移错误码反查退出码；未知错误码返回 false。
func MigrateExitCode(errCode string) (int, bool) {
	switch errCode {
	case ErrCodeMigrationBundleMismatch:
		return ExitMigrationBundleMismatch, true
	case ErrCodeMigrationLockBusy:
		return ExitMigrationLockBusy, true
	case ErrCodeMigrationDriftOrTamper:
		return ExitMigrationDriftOrTamper, true
	case ErrCodeMigrationSQLFailed:
		return ExitMigrationSQLFailed, true
	default:
		return 0, false
	}
}

// ---------------------------------------------------------------------------
// 独立人类告警严重级别（cmd/notifier 载荷契约）
// ---------------------------------------------------------------------------

const (
	SeverityP0Critical = "P0_CRITICAL"
	SeverityP1High     = "P1_HIGH"
	SeverityP2Warn     = "P2_WARN"
)

// ---------------------------------------------------------------------------
// 排障手册绑定与标准步骤名
// ---------------------------------------------------------------------------

// AlertCodes 返回可能进入人类告警载荷的 err_code 全集（notifier 的告警域 +
// Deployer 运营码）。每一码必须在 student-ops/runbooks/<code>.md 提供值守手册；
// 该对应关系由 events_test.go 强制，避免告警指向不存在的手册。
func AlertCodes() []string {
	return []string{
		ErrCodeAuthInvalid,
		ErrCodeSchemaStrict,
		ErrCodeAuditUnavailable,
		ErrCodePolicyProtectedPath,
		ErrCodeMigrationBundleMismatch,
		ErrCodeMigrationLockBusy,
		ErrCodeMigrationDriftOrTamper,
		ErrCodeMigrationSQLFailed,
		ErrCodeManifestUnauthorized,
		ErrCodeDependencyDBDown,
		CodeInitialDeployFailed,
		CodeManualRequired,
		// 运营/宿主与告警域码（notifier、Deployer 细分码）。
		"PRE_CUTOVER_BLOCKED",
		"AUTO_ROLLBACK_COMPLETED",
		"ERR_BACKUP_FAILED",
		"ERR_BACKUP_GATE_FAILED",
		"ERR_MIGRATION_FAILED",
		"ERR_HOST_DISK_USAGE_HIGH",
		"ERR_HOST_INODE_USAGE_HIGH",
		"ERR_TLS_CERT_EXPIRING",
		"ERR_CONTAINER_OOM",
		"ERR_WAKE_DELIVERY_FAILED",
		"ERR_ALERT_SPOOL_FAILED",
		"ERR_STATE_DAMAGED",
		"ERR_CANDIDATE_REJECTED",
		"ERR_CANDIDATE_ROLLED_BACK",
		"ERR_PREFLIGHT_FAILED",
		"ERR_MANIFEST_FETCH_FAILED",
		"ERR_HOST_LOCK_BUSY",
		"ERR_SLOT_CONFIG_MISSING",
	}
}

// RunbookPath 返回错误码一一对应的排障手册相对路径
// （student-ops/runbooks/<ERR_CODE>.md）。错误码非法（含路径穿越字符）时返回空串，
// 调用方必须跳过绑定而不是拼接任意路径。
func RunbookPath(errCode string) string {
	if !validErrCode(errCode) {
		return ""
	}
	return filepath.Join("runbooks", errCode+".md")
}

func validErrCode(code string) bool {
	if code == "" || len(code) > 64 {
		return false
	}
	for _, r := range code {
		if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_') {
			return false
		}
	}
	return true
}

// deploy-events.jsonl 标准步骤名（FR-07 与 PRD §8.4 示例；Deployer 可按需扩展
// 同形态步骤名）。
const (
	StepVerifyAuthorization = "verify_authorization"
	StepRunExpandMigration  = "run_expand_migration"
	StepSwitchCaddyRoute    = "switch_caddy_route"
	StepObserveWindow       = "observe_window"
	StepRollbackCaddyRoute  = "rollback_caddy_route"
	StepPreflight           = "preflight_check"
	StepStartCandidate      = "start_candidate_slot"
	StepReconcile           = "reconcile_journal"
)

// 事件状态枚举。
const (
	StatusSuccess = "success"
	StatusFailure = "failure"
)

// ---------------------------------------------------------------------------
// 通用原子文件写入（临时文件 + fsync + rename + 父目录 fsync）
// ---------------------------------------------------------------------------

// AtomicWriteFile 原子更新任意状态/WAL/配置文件：同目录创建临时文件 → 写入 →
// f.Sync → Close → Chmod → os.Rename(tmp, path) → 打开父目录执行 dir.Sync()。
// 任一步失败返回错误且不留临时文件残骸。journal.json、state.json、timings.json
// 等所有“进程被强杀后必须可读回”的文件更新统一走本函数。
func AtomicWriteFile(path string, data []byte, perm os.FileMode) error {
	if path == "" {
		return fmt.Errorf("events: AtomicWriteFile: empty path")
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-"+filepath.Base(path)+"-*")
	if err != nil {
		return fmt.Errorf("events: create temp in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	cleanup := func(remove bool) {
		tmp.Close()
		if remove {
			os.Remove(tmpName)
		}
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup(true)
		return fmt.Errorf("events: write temp %s: %w", tmpName, err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup(true)
		return fmt.Errorf("events: fsync temp %s: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("events: close temp %s: %w", tmpName, err)
	}
	if err := os.Chmod(tmpName, perm); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("events: chmod temp %s: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("events: rename %s -> %s: %w", tmpName, path, err)
	}
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("events: open dir %s: %w", dir, err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("events: fsync dir %s: %w", dir, err)
	}
	return nil
}

// TrimToLimit 将文本截断至不超过 maxRunes 个 UTF-32 字符（含结尾省略号），
// 与 JSON Schema maxLength 的字符计数语义一致，供事件 message 与日志切片统一限长。
func TrimToLimit(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return strings.TrimSpace(string(runes[:maxRunes-1])) + "…"
}
