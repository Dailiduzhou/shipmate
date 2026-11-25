package main

// errcodes.go — 全局统一 err_code 常量、默认严重级别映射与排障手册索引。
// 字典来源：implementation.md「全局统一状态码与错误码字典」及本模块必达告警场景清单。

// Severity 标准告警级别（对齐 cmd/notifier/AGENTS.md §三.2）。
type Severity string

const (
	SevP0 Severity = "P0_CRITICAL"
	SevP1 Severity = "P1_HIGH"
	SevP2 Severity = "P2_WARN"
)

func (s Severity) Valid() bool {
	return s == SevP0 || s == SevP1 || s == SevP2
}

// 全局统一错误码（与 implementation.md 错误码字典及 student-ops/runbooks/<code>.md 一一对应）。
const (
	ErrAuthInvalid             = "ERR_AUTH_INVALID"
	ErrSchemaStrict            = "ERR_SCHEMA_STRICT"
	ErrAuditUnavailable        = "ERR_AUDIT_UNAVAILABLE"
	ErrManifestUnauthorized    = "ERR_MANIFEST_UNAUTHORIZED"
	ErrMigrationBundleMismatch = "ERR_MIGRATION_BUNDLE_MISMATCH" // 退出码 41
	ErrMigrationLockBusy       = "ERR_MIGRATION_LOCK_BUSY"       // 退出码 42
	ErrMigrationDriftOrTamper  = "ERR_MIGRATION_DRIFT_OR_TAMPER" // 退出码 43
	ErrMigrationSQLFailed      = "ERR_MIGRATION_SQL_FAILED"      // 退出码 44
	ErrDependencyDBDown        = "ERR_DEPENDENCY_DB_DOWN"
	ErrInitialDeployFailed     = "INITIAL_DEPLOY_FAILED"
	ErrManualRequired          = "ManualRequired"
	ErrPreCutoverBlocked       = "PRE_CUTOVER_BLOCKED"     // 切流前阻断（迁移/校验/授权门禁）
	ErrAutoRollbackCompleted   = "AUTO_ROLLBACK_COMPLETED" // 观察期自动回滚完成
	ErrBackupFailed            = "ERR_BACKUP_FAILED"
	ErrHostDiskUsageHigh       = "ERR_HOST_DISK_USAGE_HIGH"
	ErrHostInodeUsageHigh      = "ERR_HOST_INODE_USAGE_HIGH"
	ErrTLSCertExpiring         = "ERR_TLS_CERT_EXPIRING"
	ErrContainerOOM            = "ERR_CONTAINER_OOM"
	ErrWakeDeliveryFailed      = "ERR_WAKE_DELIVERY_FAILED" // notifier 自身：唤醒重试预算耗尽
	ErrAlertSpoolFailed        = "ERR_ALERT_SPOOL_FAILED"   // 告警无法落盘兜底（CLI 退出码 5）
	ErrSessionClosed           = "ERR_SESSION_CLOSED"
	ErrSessionHeadRewind       = "ERR_SESSION_HEAD_REWIND"
)

// defaultSeverity 已知错误码的默认级别；未登记的错误码按 P1_HIGH 处理（必达），
// 调用方可用 --severity 显式覆盖。
func defaultSeverity(errCode string) Severity {
	switch errCode {
	case ErrManualRequired, ErrMigrationDriftOrTamper, ErrManifestUnauthorized,
		ErrAuthInvalid, ErrAuditUnavailable:
		return SevP0
	case ErrHostDiskUsageHigh, ErrHostInodeUsageHigh, ErrTLSCertExpiring:
		return SevP2
	default:
		// INITIAL_DEPLOY_FAILED / ERR_DEPENDENCY_DB_DOWN / ERR_MIGRATION_* / 备份失败 /
		// OOM / 回滚完成 / 切流前阻断 / 唤醒预算耗尽及一切未知码。
		return SevP1
	}
}

// runbookPath 返回与错误码一一映射的排障手册索引。
func runbookPath(errCode string) string {
	return "student-ops/runbooks/" + errCode + ".md"
}

// validErrCode 校验错误码可用作 runbook 文件名（防路径注入），允许 ManualRequired 混合大小写。
func validErrCode(s string) bool {
	if len(s) < 3 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '_':
		default:
			return false
		}
	}
	return true
}

func truncateBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
