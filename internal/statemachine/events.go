package statemachine

import (
	"fmt"
	"log/slog"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/events"
	"github.com/Dailiduzhou/shipmate/internal/releaseauth"
)

// 事件步骤常量（deploy-events.jsonl.step，PRD §8.4 契约子集 + 模块细分）。
const (
	StepReleasePoll            = "release_poll"
	StepVerifyAuthorization    = "verify_authorization"
	StepAlreadyAppliedCheck    = "already_applied_check"
	StepPreflightCheck         = "preflight_check"
	StepPullImage              = "pull_image"
	StepRunBackupGate          = "run_backup_gate"
	StepRunExpandMigration     = "run_expand_migration"
	StepVerifyOldSlotHealth    = "verify_old_slot_health"
	StepNoneModeSchemaCheck    = "verify_no_pending_migration"
	StepStartCandidateSlot     = "start_candidate_slot"
	StepWaitCandidateReady     = "wait_candidate_ready"
	StepSwitchCaddyRoute       = "switch_caddy_route"
	StepVerifyExternalEntry    = "verify_external_entry"
	StepObserveWindow          = "observe_window"
	StepCommitState            = "commit_state"
	StepPruneImages            = "prune_images"
	StepRollbackCaddyRoute     = "rollback_caddy_route"
	StepVerifyPreviousRestored = "verify_previous_restored"
	StepTeardownCandidate      = "teardown_candidate_slot"
	StepIsolateFailedRelease   = "isolate_failed_release"
	StepReconcileState         = "reconcile_state"
	StepSendAlarm              = "send_alarm"
	StepManualRollback         = "manual_rollback"
)

// 事件状态常量（deployer 内部状态语义，落盘前映射为契约状态 success|failure）。
const (
	EventStatusSuccess = "success"
	EventStatusFailed  = "failed"
	EventStatusSkipped = "skipped"
	EventStatusInfo    = "info"
)

// hostReleaseID 是尚未绑定 release 的主机级事件（如轮询阶段）在
// deploy-events.jsonl 中的 release_id：Schema 要求 release_id 非空且匹配
// ^[a-z0-9][a-z0-9._-]{0,127}$，空串不可落盘。
const hostReleaseID = "host"

// Event 是 deploy-events.jsonl 单行结构（与 internal/events.Event 同一线格式）。
type Event = events.Event

// EventLog 是 deploy-events.jsonl 与 timings.json 的薄适配层：Schema 校验、
// fsync 落盘与 timings 聚合全部委托 internal/events.Writer（foundation 单点）。
type EventLog struct {
	writer *events.Writer
	log    *slog.Logger
}

// NewEventLog 打开事件与计时日志（确保状态目录存在）。
func NewEventLog(eventsPath, timingsPath string) (*EventLog, error) {
	writer, err := events.Open(eventsPath, timingsPath)
	if err != nil {
		return nil, err
	}
	return &EventLog{writer: writer, log: slog.Default()}, nil
}

// Close 关闭底层写入器。
func (el *EventLog) Close() error {
	if el == nil || el.writer == nil {
		return nil
	}
	return el.writer.Close()
}

// Emit 把 deployer 状态映射为契约状态后落盘：
//
//	success -> success
//	failed  -> failure
//	skipped -> success（message 加 "[skipped] " 前缀）
//	info    -> success（message 加 "[info] " 前缀）
//
// skipped/info 若携带 err_code，则按 failure 落盘以保真错误，不放宽
// 「success.err_code 必空」约束。空 releaseID 映射为 hostReleaseID。
func (el *EventLog) Emit(now time.Time, releaseID, step, status string, duration time.Duration, errCode, message string) error {
	if el == nil || el.writer == nil {
		return nil
	}
	if releaseID == "" {
		releaseID = hostReleaseID
	}
	mapped := events.StatusSuccess
	switch status {
	case EventStatusSuccess:
	case EventStatusFailed:
		mapped = events.StatusFailure
	case EventStatusSkipped:
		message = "[skipped] " + message
		if errCode != "" {
			mapped = events.StatusFailure
		}
	case EventStatusInfo:
		message = "[info] " + message
		if errCode != "" {
			mapped = events.StatusFailure
		}
	default:
		return fmt.Errorf("statemachine: unknown event status %q for step %s", status, step)
	}
	// 契约要求 success 行 err_code 必空；deployer 的 isolate_failed_release 等
	// 步骤在成功行上携带原始失败码作为上下文，改写入 message 保真而不放宽约束。
	if mapped == events.StatusSuccess && errCode != "" {
		if message == "" {
			message = "(err_code=" + errCode + ")"
		} else {
			message += " (err_code=" + errCode + ")"
		}
		errCode = ""
	}
	err := el.writer.Emit(events.Event{
		Timestamp:  now.UTC().Format(time.RFC3339Nano),
		ReleaseID:  releaseID,
		Step:       step,
		Status:     mapped,
		DurationMS: duration.Milliseconds(),
		ErrCode:    errCode,
		Message:    message,
	})
	if err != nil {
		el.log.Warn("deploy event not persisted", "step", step, "status", mapped, "err_code", errCode, "error", err.Error())
	}
	return err
}

// emitFail 是 errs 便捷封装：req 秒级事件（失败必附 err_code）。
func (el *EventLog) emitFail(now time.Time, releaseID, step, errCode string, err error) {
	_ = el.Emit(now, releaseID, step, EventStatusFailed, 0, errCode, err.Error())
}

// alarmLevelFor 返回错误码对应的告警级别（独立告警通道策略）。
func alarmLevelFor(errCode string) string {
	switch errCode {
	case releaseauth.ErrCodeManualRequired,
		releaseauth.ErrCodeDependencyDBDown,
		releaseauth.ErrCodeMigrationDriftOrTamper,
		releaseauth.ErrCodeInitialDeployFailed:
		return "P0_CRITICAL"
	default:
		return "P1_MAJOR"
	}
}
