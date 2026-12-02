// Package releaseauth 实现生产 Deployer 的发布清单授权核验域：
// 多重来源核验、不可变 ops_commit 绑定、审批链真实性、单调序号与防重放。
//
// 错误码遵循 implementation.md 全局统一错误码字典；本模块补充的细分码
// （ERR_CANDIDATE_*、ERR_PREFLIGHT_FAILED 等）在 codes.go 中集中定义并由
// tests/acceptance 引用，退出码映射见 ExitCodeOf。
package releaseauth

import "errors"

// 全局统一错误码（见 implementation.md §二.2）。
const (
	ErrCodeManifestUnauthorized = "ERR_MANIFEST_UNAUTHORIZED"
	ErrCodeAlreadyApplied       = "ALREADY_APPLIED"
	ErrCodeDependencyDBDown     = "ERR_DEPENDENCY_DB_DOWN"
	ErrCodeInitialDeployFailed  = "INITIAL_DEPLOY_FAILED"
	ErrCodeManualRequired       = "ManualRequired"

	// 一次性迁移容器 /app/app migrate 的精确退出码 41-44。
	ErrCodeMigrationBundleMismatch = "ERR_MIGRATION_BUNDLE_MISMATCH" // 41
	ErrCodeMigrationLockBusy       = "ERR_MIGRATION_LOCK_BUSY"       // 42
	ErrCodeMigrationDriftOrTamper  = "ERR_MIGRATION_DRIFT_OR_TAMPER" // 43
	ErrCodeMigrationSQLFailed      = "ERR_MIGRATION_SQL_FAILED"      // 44
)

// Deployer 模块细分错误码（补充字典之外的部署阶段分类，DEP01/DEP03 判据）。
const (
	ErrCodeCandidateRejected   = "ERR_CANDIDATE_REJECTED"    // 切流前候选未就绪，已中止并清理
	ErrCodeCandidateRolledBack = "ERR_CANDIDATE_ROLLED_BACK" // 切流后候选故障，已自动回退 N-1
	ErrCodePreflightFailed     = "ERR_PREFLIGHT_FAILED"      // 端口占用/磁盘余量预检失败
	ErrCodeImagePullFailed     = "ERR_IMAGE_PULL_FAILED"     // 镜像拉取失败（独立于预检分类）
	ErrCodeBackupGateFailed    = "ERR_BACKUP_GATE_FAILED"    // 发布前快速备份门禁失败
	ErrCodeMigrationFailed     = "ERR_MIGRATION_FAILED"      // 迁移容器以未知退出码失败
	ErrCodeManifestFetchFailed = "ERR_MANIFEST_FETCH_FAILED" // 清单拉取（含抖动退避重试）失败
	ErrCodeHostLockBusy        = "ERR_HOST_LOCK_BUSY"        // 排他文件锁超时
	ErrCodeStateDamaged        = "ERR_STATE_DAMAGED"         // state.json/journal.json 解析失败
	ErrCodeSlotConfigMissing   = "ERR_SLOT_CONFIG_MISSING"   // 宿主缺少 manifest.config_revision 配置
)

// MigrationExitCodeToErrCode 将一次性迁移容器的 41-44 退出码映射为标准错误码。
// 其余非零退出码统一归类为 ERR_MIGRATION_FAILED。
func MigrationExitCodeToErrCode(exitCode int) (string, bool) {
	switch exitCode {
	case 41:
		return ErrCodeMigrationBundleMismatch, true
	case 42:
		return ErrCodeMigrationLockBusy, true
	case 43:
		return ErrCodeMigrationDriftOrTamper, true
	case 44:
		return ErrCodeMigrationSQLFailed, true
	}
	return ErrCodeMigrationFailed, false
}

// ExitCodeOf 返回错误码对应的进程退出码：
// 0 成功/幂等/跳过；1 内部错误；3 拒绝；4 数据库依赖断连；5 首次部署失败；
// 6 需人工；7 候选已回退；8 切流前中止；9 预检失败；10 备份门禁失败；
// 11 迁移失败（含 41-44）；12 清单拉取失败；13 排他锁超时。
func ExitCodeOf(code string) int {
	switch code {
	case ErrCodeManifestUnauthorized:
		return 3
	case ErrCodeDependencyDBDown:
		return 4
	case ErrCodeInitialDeployFailed:
		return 5
	case ErrCodeManualRequired:
		return 6
	case ErrCodeCandidateRolledBack:
		return 7
	case ErrCodeCandidateRejected:
		return 8
	case ErrCodePreflightFailed, ErrCodeImagePullFailed:
		return 9
	case ErrCodeBackupGateFailed:
		return 10
	case ErrCodeMigrationFailed, ErrCodeMigrationBundleMismatch, ErrCodeMigrationLockBusy, ErrCodeMigrationDriftOrTamper, ErrCodeMigrationSQLFailed:
		return 11
	case ErrCodeManifestFetchFailed:
		return 12
	case ErrCodeHostLockBusy:
		return 13
	}
	return 1
}

// VerifyError 描述一次被拒绝的授权核验；Code 固定为
// ERR_MANIFEST_UNAUTHORIZED（SEC09/SEC10 各拦截路径的 Reason 有所区别）。
type VerifyError struct {
	Reason string
}

func (e *VerifyError) Error() string { return "ERR_MANIFEST_UNAUTHORIZED: " + e.Reason }

// NewVerifyError 构造拒绝原因错误。
func NewVerifyError(reason string) error { return &VerifyError{Reason: reason} }

// IsVerifyError 判定 err 是否为授权拒绝。
func IsVerifyError(err error) bool {
	var ve *VerifyError
	return errors.As(err, &ve)
}
