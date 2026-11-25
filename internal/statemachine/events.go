package statemachine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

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

// 事件状态常量。
const (
	EventStatusSuccess = "success"
	EventStatusFailed  = "failed"
	EventStatusSkipped = "skipped"
	EventStatusInfo    = "info"
)

// Event 为 deploy-events.jsonl 单行结构（PRD §8.4）。
type Event struct {
	Timestamp  string `json:"timestamp"`
	ReleaseID  string `json:"release_id"`
	Step       string `json:"step"`
	Status     string `json:"status"`
	DurationMs int64  `json:"duration_ms"`
	ErrCode    string `json:"err_code"`
	Message    string `json:"message"`
}

// TimingAccumulator 为 timings.json 单步聚合。
type TimingAccumulator struct {
	Count   int   `json:"count"`
	TotalMs int64 `json:"total_ms"`
	LastMs  int64 `json:"last_ms"`
}

// TimingLog 为 timings.json 顶层结构。
type TimingLog struct {
	SchemaVersion int                           `json:"schema_version"`
	Steps         map[string]*TimingAccumulator `json:"steps"`
	UpdatedAt     string                        `json:"updated_at"`
}

// EventLog 追加写 deploy-events.jsonl（每行 fsync）并维护 timings.json 聚合。
// 这是 internal/events 契约的本地装配缝：foundation 交付后应替换为
// events 包写入器（字段契约完全一致）。
type EventLog struct {
	mu          sync.Mutex
	eventsPath  string
	timingsPath string
	timings     *TimingLog
}

// NewEventLog 打开/初始化事件与计时日志（确保状态目录存在）。
func NewEventLog(eventsPath, timingsPath string) (*EventLog, error) {
	if dir := filepath.Dir(eventsPath); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	el := &EventLog{eventsPath: eventsPath, timingsPath: timingsPath}
	if raw, err := os.ReadFile(timingsPath); err == nil && len(raw) > 0 {
		var tl TimingLog
		if err := json.Unmarshal(raw, &tl); err == nil && tl.Steps != nil {
			el.timings = &tl
		}
	}
	if el.timings == nil {
		el.timings = &TimingLog{SchemaVersion: 1, Steps: map[string]*TimingAccumulator{}}
	}
	return el, nil
}

// Emit 写一行事件（step 失败时 err_code 必填）并同步 timings.json。
func (el *EventLog) Emit(now time.Time, releaseID, step, status string, duration time.Duration, errCode, message string) error {
	ev := Event{
		Timestamp:  now.UTC().Format(time.RFC3339Nano),
		ReleaseID:  releaseID,
		Step:       step,
		Status:     status,
		DurationMs: duration.Milliseconds(),
		ErrCode:    errCode,
		Message:    message,
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	el.mu.Lock()
	defer el.mu.Unlock()
	f, err := os.OpenFile(el.eventsPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(append(raw, '\n')); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	acc, ok := el.timings.Steps[step]
	if !ok {
		acc = &TimingAccumulator{}
		el.timings.Steps[step] = acc
	}
	acc.Count++
	acc.TotalMs += ev.DurationMs
	acc.LastMs = ev.DurationMs
	el.timings.UpdatedAt = ev.Timestamp
	tRaw, err := json.Marshal(el.timings)
	if err != nil {
		return err
	}
	return AtomicWriteFile(el.timingsPath, tRaw, 0o600)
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
