package statemachine

import (
	"context"
	"fmt"

	"github.com/Dailiduzhou/shipmate/internal/releaseauth"
)

// Reconcile 依据 journal.json + 真实代理/容器状态收敛在途事务
// （cmd/deployer/AGENTS.md §三 收敛动作列；获锁后先于任何新事务执行）。
//
// 返回值语义：
//   - (nil, nil)：无在途事务；
//   - (*Result{Message...}, nil)：已收敛，Message 说明处置；
//   - (*Result{Code...}, nil)：收敛产生终态裁定（隔离/回退完成/冻结）。
func (m *Machine) Reconcile(ctx context.Context, st *State) (*Result, error) {
	j, err := LoadJournal(m.Paths.JournalFile)
	if err != nil {
		return &Result{Code: releaseauth.ErrCodeStateDamaged, Message: err.Error()}, nil
	}
	if j == nil {
		return nil, nil
	}
	if err := m.recordMigration(st, j); err != nil {
		return &Result{Code: releaseauth.ErrCodeStateDamaged, Message: "recover migrated schema version: " + err.Error()}, nil
	}
	if !j.InProgress {
		return nil, nil
	}
	_ = m.Events.Emit(m.now(), j.ReleaseID, StepReconcileState, EventStatusInfo, 0, "",
		fmt.Sprintf("in-flight release=%s generation=%d phase=%s journal detected",
			j.ReleaseID, j.Generation, j.Phase))
	switch j.Phase {
	case PhaseValidated, PhasePrepared:
		return m.reconcilePreEffects(ctx, j)
	case PhaseMigrating:
		return m.reconcileMigrating(ctx, st, j)
	case PhaseCandidateReady:
		return m.reconcileCandidateReady(ctx, st, j)
	case PhaseSwitching:
		return m.reconcileSwitching(ctx, st, j)
	case PhaseSwitched:
		return m.resumeSwitched(ctx, st, j)
	case PhaseRollingBack:
		return m.reconcileRollingBack(ctx, st, j)
	case PhaseCommitted:
		if err := j.finish(m.Paths.JournalFile, m.now()); err != nil {
			return nil, fmt.Errorf("journal finalize: %w", err)
		}
		_ = m.Events.Emit(m.now(), j.ReleaseID, StepReconcileState, EventStatusSuccess, 0, "",
			"phase Committed finalized (in_progress=false), transaction converged")
		return &Result{Message: "committed transaction journal finalized"}, nil
	}
	return &Result{Code: releaseauth.ErrCodeStateDamaged,
		Message: fmt.Sprintf("journal has unknown phase %q", string(j.Phase))}, nil
}

// reconcilePreEffects：Validated/Prepared 阶段尚无容器/数据库副作用：
// 清理可能残留的未启动一次性 migrator 容器并清理挂起 journal，重新轮询。
func (m *Machine) reconcilePreEffects(ctx context.Context, j *Journal) (*Result, error) {
	if err := m.Docker.RemoveMigratorLeftovers(ctx); err != nil {
		_ = m.Events.Emit(m.now(), j.ReleaseID, StepReconcileState, EventStatusFailed, 0,
			releaseauth.ErrCodeMigrationFailed, "migrator leftover cleanup failed (will retry): "+err.Error())
		return &Result{Code: releaseauth.ErrCodeMigrationFailed,
			Message: "cannot clean leftover migrator containers: " + err.Error()}, nil
	}
	if err := j.finish(m.Paths.JournalFile, m.now()); err != nil {
		return nil, err
	}
	_ = m.Events.Emit(m.now(), j.ReleaseID, StepReconcileState, EventStatusSuccess, 0, "",
		fmt.Sprintf("phase %s had no durable effects; journal cleared, next poll re-enters idempotently", j.Phase))
	return &Result{Message: fmt.Sprintf("cleared pending journal at phase %s (no side effects had begun)", j.Phase)}, nil
}

// reconcileMigrating：销毁残留 migrator；按迁移结果裁断。
func (m *Machine) reconcileMigrating(ctx context.Context, st *State, j *Journal) (*Result, error) {
	if err := m.Docker.RemoveMigratorLeftovers(ctx); err != nil {
		return &Result{Code: releaseauth.ErrCodeMigrationFailed,
			Message: "cannot clean leftover migrator containers: " + err.Error()}, nil
	}
	if j.MigrationExitCode != 0 {
		errCode, _ := releaseauth.MigrationExitCodeToErrCode(j.MigrationExitCode)
		msg := fmt.Sprintf("migrator had exited %d before crash; isolating release", j.MigrationExitCode)
		m.quarantine(ctx, st, j.ReleaseID, errCode, msg)
		m.sendAlarm(ctx, j.ReleaseID, errCode, msg)
		if err := j.finish(m.Paths.JournalFile, m.now()); err != nil {
			return nil, err
		}
		return &Result{Code: errCode, Message: msg}, nil
	}
	if j.MigrationCompleted && j.PreviousSlot != "" {
		// 迁移已幂等成功：旧槽位必须健康（expand 兼容铁律的 N-1 侧复验）。
		if err := m.verifySlotServing(ctx, j.PreviousSlot, ""); err != nil {
			msg := fmt.Sprintf("migration completed but old slot %s unhealthy after restart: %v", j.PreviousSlot, err)
			m.sendAlarm(ctx, j.ReleaseID, releaseauth.ErrCodeManualRequired, msg)
			if err := j.finish(m.Paths.JournalFile, m.now()); err != nil {
				return nil, err
			}
			return m.freezeManualRequired(ctx, st, j.ReleaseID, msg)
		}
		if err := j.finish(m.Paths.JournalFile, m.now()); err != nil {
			return nil, err
		}
		_ = m.Events.Emit(m.now(), j.ReleaseID, StepReconcileState, EventStatusSuccess, 0, "",
			"migration was already idempotently complete and old slot healthy; transaction re-entered next poll")
		return &Result{Message: "migration verified complete; old slot healthy; transaction restarts idempotently next poll"}, nil
	}
	if err := j.finish(m.Paths.JournalFile, m.now()); err != nil {
		return nil, err
	}
	_ = m.Events.Emit(m.now(), j.ReleaseID, StepReconcileState, EventStatusSuccess, 0, "",
		"migration outcome unknown after restart; journal cleared, next poll re-runs migrator idempotently")
	return &Result{Message: "migration outcome unknown; migrator re-runs idempotently next poll"}, nil
}

// reconcileCandidateReady：核实路由仍指向旧槽位后销毁候选并隔离失败版本。
func (m *Machine) reconcileCandidateReady(ctx context.Context, st *State, j *Journal) (*Result, error) {
	port, ok, err := m.Caddy.CurrentUpstream(ctx)
	if err != nil {
		// 无法核实路由：不触碰路由，仅销毁候选（对线上保守）。
		m.finishFailedCandidate(ctx, st, j, "cannot verify caddy upstream", err.Error(), true)
		return &Result{Code: releaseauth.ErrCodeCandidateRejected,
			Message: "cannot verify current route; candidate destroyed and release isolated"}, nil
	}
	if ok {
		if slot, isSlot := m.Paths.SlotFromPort(port); isSlot && slot == j.TargetSlot {
			// 路由已异常接管至候选：按 Switched 语义收敛（外探决定提交或回退）。
			j.Phase = PhaseSwitched
			if err := j.Save(m.Paths.JournalFile, m.now()); err != nil {
				return nil, err
			}
			return m.resumeSwitched(ctx, st, j)
		}
		m.finishFailedCandidate(ctx, st, j,
			fmt.Sprintf("route still on old slot (upstream port %d)", port),
			"crash-recovery: candidate slot destroyed and isolated per phase CandidateReady", false)
		return &Result{Code: releaseauth.ErrCodeCandidateRejected,
			Message: fmt.Sprintf("route verified on old slot (port %d); candidate destroyed and release isolated", port)}, nil
	}
	m.finishFailedCandidate(ctx, st, j, "no upstream route detected",
		"crash-recovery: candidate destroyed and isolated", false)
	return &Result{Code: releaseauth.ErrCodeCandidateRejected,
		Message: "no upstream route detected; candidate destroyed and release isolated"}, nil
}

func (m *Machine) finishFailedCandidate(ctx context.Context, st *State, j *Journal, evidence, detail string, quiet bool) {
	m.teardownCandidate(ctx, j)
	m.clearConsumedPrevious(st, j)
	m.quarantine(ctx, st, j.ReleaseID, releaseauth.ErrCodeCandidateRejected, evidence)
	if !quiet {
		m.sendAlarm(ctx, j.ReleaseID, releaseauth.ErrCodeCandidateRejected, evidence+": "+detail)
	}
	if err := j.finish(m.Paths.JournalFile, m.now()); err != nil {
		_ = m.Events.Emit(m.now(), j.ReleaseID, StepReconcileState, EventStatusFailed, 0,
			releaseauth.ErrCodeStateDamaged, "journal finalize failed: "+err.Error())
	}
}

// reconcileSwitching：探测真实外部入口 —— 已指向新槽位且健康则推进至 Switched，
// 否则恢复 Caddyfile.prev 并 转 RollingBack。
func (m *Machine) reconcileSwitching(ctx context.Context, st *State, j *Journal) (*Result, error) {
	ver, err := m.Prober.ExternalVersion(ctx)
	if err == nil && ver.SourceSha == j.TargetSourceSHA {
		if err := m.verifyExternalEntry(ctx, j.TargetSourceSHA, false); err == nil {
			j.Phase = PhaseSwitched
			if err := j.Save(m.Paths.JournalFile, m.now()); err != nil {
				return nil, err
			}
			_ = m.Events.Emit(m.now(), j.ReleaseID, StepReconcileState, EventStatusSuccess, 0, "",
				"external entry already serving candidate; advancing to Switched")
			return m.resumeSwitched(ctx, st, j)
		}
		_ = m.Events.Emit(m.now(), j.ReleaseID, StepReconcileState, EventStatusFailed, 0,
			releaseauth.ErrCodeCandidateRolledBack, "external entry on candidate but not fully healthy; rolling back")
	} else {
		_ = m.Events.Emit(m.now(), j.ReleaseID, StepReconcileState, EventStatusInfo, 0, "",
			fmt.Sprintf("external entry still on previous version (%s); rolling back", describeVersion(err, ver)))
	}
	return m.rollbackFlow(ctx, st, j, "recovering from crash at phase Switching (route not verifiably switched)")
}

func describeVersion(err error, ver VersionInfo) string {
	if err != nil {
		return "probe failed: " + err.Error()
	}
	return ver.SourceSha
}

// resumeSwitched 承接 Switched 相位（崩溃恢复或 CandidateReady 异常接管）：
// 探测外部 → 健康补完观察窗口并提交收敛；候选故障 → RollingBack；
// 共享数据库整体断连 → ERR_DEPENDENCY_DB_DOWN 告警，不盲目切流。
func (m *Machine) resumeSwitched(ctx context.Context, st *State, j *Journal) (*Result, error) {
	oStart := m.now()
	observed := m.observeWindow(ctx, j)
	dur := m.now().Sub(oStart)
	switch observed {
	case observeInterrupted:
		return nil, ctx.Err()
	case observePassed:
		_ = m.Events.Emit(m.now(), j.ReleaseID, StepObserveWindow, EventStatusSuccess, dur, "",
			"observation window recompleted after restart: external healthy")
		return m.commitTransaction(ctx, st, j)
	case observeDBDown:
		msg := "shared PostgreSQL down while resuming Switched phase; refusing blind flip (route left as-is)"
		_ = m.Events.Emit(m.now(), j.ReleaseID, StepObserveWindow, EventStatusFailed, dur,
			releaseauth.ErrCodeDependencyDBDown, msg)
		// 保留 Switched WAL，下一轮在原路由上复验；此轮不得启动新事务。
		m.sendAlarm(ctx, j.ReleaseID, releaseauth.ErrCodeDependencyDBDown, msg)
		return &Result{Code: releaseauth.ErrCodeDependencyDBDown, Message: msg}, nil
	case observeCandidateFault:
		return m.rollbackFlow(ctx, st, j,
			"candidate fault observed while resuming Switched phase after crash")
	}
	return nil, fmt.Errorf("unreachable observe outcome")
}

// reconcileRollingBack：幂等重入回滚收敛，成功后翻转手工回滚场景的角色。
func (m *Machine) reconcileRollingBack(ctx context.Context, st *State, j *Journal) (*Result, error) {
	res, err := m.rollbackFlow(ctx, st, j, "resuming interrupted rollback after crash")
	if err != nil {
		return res, err
	}
	// 手工回滚中断恢复：state 尚未翻转，成功后需交换 active/previous。
	if res.RolledBack && st.ActiveReleaseID == j.ReleaseID {
		if err := m.swapActiveWithPrevious(st); err != nil {
			return nil, err
		}
		_ = m.Events.Emit(m.now(), j.ReleaseID, StepManualRollback, EventStatusSuccess, 0, "",
			fmt.Sprintf("interrupted manual rollback converged: active=%s gen=%d",
				st.ActiveSlot, st.ActiveGeneration))
	}
	return res, nil
}
