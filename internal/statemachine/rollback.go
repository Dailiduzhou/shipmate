package statemachine

import (
	"context"
	"fmt"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/releaseauth"
)

// rollbackFlow 执行 §三 RollingBack 行：
//   - 无历史版本（首发布无 previous）→ 销毁候选 + INITIAL_DEPLOY_FAILED；
//   - 有历史版本 → 恢复 Caddyfile.prev 并 reload → 经真实外部入口复验旧槽位恢复
//     （预算 ≤ m.RollbackBudget，绝不执行逆向删列 SQL）→ 销毁候选 → 隔离 + 告警；
//   - 旧槽位亦不健康 → ManualRequired 冻结 + P0 告警（不再来回切流）。
//
// prevSourceSHA 为旧槽位期望服务的 source_sha（在途事务 = 翻转前的 active）。
func (m *Machine) rollbackFlow(ctx context.Context, st *State, j *Journal, cause string) (*Result, error) {
	detectedAt := m.now()
	if j.PreviousSlot == "" {
		// 首次部署失败：无历史版本可回退，但切流可能已经发生过
		// （切流后外部复验失败 → 本路径）。必须把路由恢复到切流前的空白面，
		// 否则 Caddy 会永久指向即将被销毁的候选端口：外部入口持续 502，
		// 下一次 apply 还会把死槽位误判成「在役 N-1」（resolveActiveSlot）。
		rStart := m.now()
		if err := m.Caddy.Restore(ctx); err != nil {
			_ = m.Events.Emit(m.now(), j.ReleaseID, StepRollbackCaddyRoute, EventStatusFailed,
				m.now().Sub(rStart), releaseauth.ErrCodeInitialDeployFailed,
				"restore pre-switch route failed: "+err.Error())
		} else {
			_ = m.Events.Emit(m.now(), j.ReleaseID, StepRollbackCaddyRoute, EventStatusSuccess,
				m.now().Sub(rStart), "", "route restored to pre-switch (blank) plane and reloaded")
		}
		if err := m.Docker.ComposeDownSlot(ctx, m.Paths.SlotTemplate,
			m.Paths.ComposeProject(j.TargetSlot), teardownEnv(j, m.Paths)); err != nil {
			_ = m.Events.Emit(m.now(), j.ReleaseID, StepTeardownCandidate, EventStatusFailed, 0,
				releaseauth.ErrCodeInitialDeployFailed, "compose down candidate failed: "+err.Error())
		} else {
			_ = m.Events.Emit(m.now(), j.ReleaseID, StepTeardownCandidate, EventStatusSuccess, 0, "",
				fmt.Sprintf("failed first-deploy candidate %s destroyed", j.TargetSlot))
		}
		m.quarantine(ctx, st, j.ReleaseID, releaseauth.ErrCodeInitialDeployFailed, cause)
		if err := j.finish(m.Paths.JournalFile, m.now()); err != nil {
			return nil, fmt.Errorf("journal finish: %w", err)
		}
		msg := fmt.Sprintf("INITIAL_DEPLOY_FAILED: first deployment failed with no previous slot to restore; candidate destroyed; logs retained: %s", j.ReleaseID)
		m.sendAlarm(ctx, j.ReleaseID, releaseauth.ErrCodeInitialDeployFailed, msg)
		return &Result{Code: releaseauth.ErrCodeInitialDeployFailed, Message: msg}, nil
	}

	j.Phase = PhaseRollingBack
	if err := j.Save(m.Paths.JournalFile, m.now()); err != nil {
		return nil, err
	}
	rStart := m.now()
	if err := m.Caddy.Restore(ctx); err != nil {
		// prev 锚点缺失（异常但可渲染恢复）或 reload 失败：先记录，继续走复验裁断。
		_ = m.Events.Emit(m.now(), j.ReleaseID, StepRollbackCaddyRoute, EventStatusFailed, m.now().Sub(rStart),
			releaseauth.ErrCodeCandidateRolledBack, "restore Caddyfile.prev failed: "+err.Error())
	} else {
		_ = m.Events.Emit(m.now(), j.ReleaseID, StepRollbackCaddyRoute, EventStatusSuccess, m.now().Sub(rStart), "",
			fmt.Sprintf("route restored to previous slot %s and reloaded", j.PreviousSlot))
	}

	// 复验旧槽位对外恢复，预算 ≤120s（DEP02）。
	restored := false
	var lastVerify error = fmt.Errorf("no verify attempt made")
	for !m.now().After(detectedAt.Add(m.RollbackBudget)) {
		if err := m.verifyExternalEntry(ctx, prevSourceSHA(st, j), false); err == nil {
			restored = true
			break
		} else {
			lastVerify = err
		}
		m.sleep(ctx, 2*time.Second)
		if ctx.Err() != nil {
			break
		}
	}
	elapsed := m.now().Sub(detectedAt)
	if !restored {
		m.teardownCandidate(ctx, j)
		m.clearConsumedPrevious(st, j)
		msg := fmt.Sprintf("previous slot %s NOT healthy within %s rollback budget (last verify: %v) — freezing automation",
			j.PreviousSlot, m.RollbackBudget, lastVerify)
		_ = m.finishJournalEmit(j, StepVerifyPreviousRestored, EventStatusFailed,
			releaseauth.ErrCodeManualRequired, msg)
		_ = j.finish(m.Paths.JournalFile, m.now())
		return m.freezeManualRequired(ctx, st, j.ReleaseID, msg)
	}
	_ = m.Events.Emit(m.now(), j.ReleaseID, StepVerifyPreviousRestored, EventStatusSuccess, 0, "",
		fmt.Sprintf("previous slot %s restored via external entry in %s (budget %s)", j.PreviousSlot, elapsed, m.RollbackBudget))

	m.teardownCandidate(ctx, j)
	m.clearConsumedPrevious(st, j)
	m.quarantine(ctx, st, j.ReleaseID, releaseauth.ErrCodeCandidateRolledBack, cause)
	if err := j.finish(m.Paths.JournalFile, m.now()); err != nil {
		return nil, fmt.Errorf("journal finish: %w", err)
	}
	msg := fmt.Sprintf("candidate %s rolled back to %s within %s (cause: %s)",
		j.TargetSlot, j.PreviousSlot, elapsed, cause)
	m.sendAlarm(ctx, j.ReleaseID, releaseauth.ErrCodeCandidateRolledBack, msg)
	return &Result{Code: releaseauth.ErrCodeCandidateRolledBack, RolledBack: true, Message: msg}, nil
}

// prevSourceSHA 返回回滚复验期望的旧版本 source_sha：
// 在途事务（state 尚未翻转）为 active；已提交/手工回滚场景为 previous。
func prevSourceSHA(st *State, j *Journal) string {
	if st.ActiveReleaseID != j.ReleaseID {
		return st.ActiveSourceSHA
	}
	return st.PreviousSourceSHA
}

// finishJournalEmit 为收敛/回滚路径的简化事件记录。
func (m *Machine) finishJournalEmit(j *Journal, step, status, errCode, message string) error {
	return m.Events.Emit(m.now(), j.ReleaseID, step, status, 0, errCode, message)
}

// rollbackCommand 为 `deployer rollback` 手工命令：
// 将当前活跃槽位回退至 state 记录的 previous，并隔离当前 release。
func (m *Machine) rollbackCommand(ctx context.Context, st *State) (*Result, error) {
	if st.ActiveSlot == "" || st.ActiveReleaseID == "" {
		return &Result{Code: releaseauth.ErrCodeInitialDeployFailed,
			Message: "no active deployment to roll back"}, nil
	}
	if st.PreviousSlot == "" || st.PreviousReleaseID == "" {
		msg := fmt.Sprintf("active %s (%s) has no previous slot; refusing rollback (INITIAL_DEPLOY semantics)", st.ActiveSlot, st.ActiveReleaseID)
		m.sendAlarm(ctx, st.ActiveReleaseID, releaseauth.ErrCodeInitialDeployFailed, msg)
		return &Result{Code: releaseauth.ErrCodeInitialDeployFailed, Message: msg}, nil
	}
	// 合成 WAL 事务：target = 当前活跃（将被销毁），previous = state.previous。
	j := NewJournal(st.ActiveReleaseID, st.ActiveGeneration, st.ActiveManifestHash,
		st.PreviousSlot, st.ActiveSlot, st.ActiveImage, st.ActiveSourceSHA, "none", st.AppliedSchemaVersion, m.now())
	if err := j.Save(m.Paths.JournalFile, m.now()); err != nil {
		return nil, err
	}
	// 语义反转：手工回退的是“当前活跃”槽位，成功后翻转 active <-> previous；
	// 失败隔离名单已由 rollbackFlow 写入当前 release。
	res, err := m.rollbackFlow(ctx, st, j, "manual rollback command")
	if err == nil && res.RolledBack {
		// active=旧 previous，previous=刚被回退的版本（容器已销毁）。
		if err := m.swapActiveWithPrevious(st); err != nil {
			return nil, err
		}
		_ = m.Events.Emit(m.now(), j.ReleaseID, StepManualRollback, EventStatusSuccess, 0, "",
			fmt.Sprintf("manual rollback committed: active=%s gen=%d previous=%s",
				st.ActiveSlot, st.ActiveGeneration, st.PreviousSlot))
	}
	return res, err
}

// swapActiveWithPrevious 翻转 active 与 previous 角色并持久化。
func (m *Machine) swapActiveWithPrevious(st *State) error {
	oldActive := *st
	st.ActiveSlot = oldActive.PreviousSlot
	st.ActiveReleaseID = oldActive.PreviousReleaseID
	st.ActiveManifestHash = oldActive.PreviousManifestHash
	st.ActiveImage = oldActive.PreviousImage
	st.ActiveSourceSHA = oldActive.PreviousSourceSHA
	st.ActiveGeneration = oldActive.PreviousGeneration
	st.PreviousSlot = oldActive.ActiveSlot
	st.PreviousReleaseID = oldActive.ActiveReleaseID
	st.PreviousManifestHash = oldActive.ActiveManifestHash
	st.PreviousImage = oldActive.ActiveImage
	st.PreviousSourceSHA = oldActive.ActiveSourceSHA
	st.PreviousGeneration = oldActive.ActiveGeneration
	// 回退后 last_successful_generation 必须同步为回退后的 active generation，
	// 否则后续 apply 会因 generation replay（new <= last_successful）被拦截。
	st.LastSuccessfulGeneration = st.ActiveGeneration
	if err := st.Save(m.Paths.StateFile, m.now()); err != nil {
		return fmt.Errorf("persist rollback state: %w", err)
	}
	return nil
}
