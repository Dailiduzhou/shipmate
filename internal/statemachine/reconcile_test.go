package statemachine

import (
	"strings"
	"testing"

	"github.com/Dailiduzhou/shipmate/internal/releaseauth"
)

// seedJournal 写入在途 WAL。
func (h *harness) seedJournal(t *testing.T, j *Journal) {
	t.Helper()
	j.InProgress = true
	if err := j.Save(h.paths.JournalFile, h.clk.Now()); err != nil {
		t.Fatal(err)
	}
}

// inFlightJournal 构造 gen18 → green 事务（可在其上改相位）。
func inFlightJournal() *Journal {
	return NewJournal("prod-r18-1", 18, strings.Repeat("ab", 32),
		SlotBlue, SlotGreen,
		"ghcr.io/shipmate-demo/student-app@sha256:"+strings.Repeat("22", 32),
		strings.Repeat("b", 40), releaseauth.MigrationExpand, 2, newFakeClock().Now())
}

func TestReconcileNoopWithoutJournal(t *testing.T) {
	h := newHarness(t)
	st := h.seedActiveState(t)
	res, err := h.m.Reconcile(applyCtx(), st)
	if err != nil {
		t.Fatal(err)
	}
	if res != nil {
		t.Fatalf("no journal: expected nil result, got %+v", res)
	}
}

func TestReconcileValidatedAndPreparedClearAndRePoll(t *testing.T) {
	for _, phase := range []Phase{PhaseValidated, PhasePrepared} {
		t.Run(string(phase), func(t *testing.T) {
			h := newHarness(t)
			st := h.seedActiveState(t)
			j := inFlightJournal()
			j.Phase = phase
			h.seedJournal(t, j)

			res, err := h.m.Reconcile(applyCtx(), st)
			if err != nil {
				t.Fatal(err)
			}
			if res == nil || res.Code != "" {
				t.Fatalf("expected benign convergence, got %+v", res)
			}
			if rj := h.reloadJournal(t); rj == nil || rj.InProgress {
				t.Fatalf("journal must be finalized: %+v", rj)
			}
			if st.IsFailedRelease("prod-r18-1") {
				t.Fatal("no container/db effects had begun → must not isolate release")
			}
			if h.docker.leftoverCalls == 0 {
				t.Fatal("leftover migrator containers must be cleaned on Prepared recovery")
			}
			if res.Message == "" {
				t.Fatal("convergence evidence message required")
			}
			// 清理后事务可立即幂等重启：verify→Apply 全链（此测试仅验证 Reconcile 不锁死）。
		})
	}
}

func TestReconcileMigratingBranches(t *testing.T) {
	// 已完成迁移 + 旧槽位健康 → 清理待下轮幂等推进。
	t.Run("completed_old_healthy", func(t *testing.T) {
		h := newHarness(t)
		st := h.seedActiveState(t)
		j := inFlightJournal()
		j.Phase = PhaseMigrating
		j.MigrationCompleted = true
		h.seedJournal(t, j)
		h.prober.slots[SlotBlue] = healthySlot(st.ActiveSourceSHA)

		res, err := h.m.Reconcile(applyCtx(), st)
		if err != nil {
			t.Fatal(err)
		}
		if res == nil || res.Code != "" {
			t.Fatalf("healthy converge expected, got %+v", res)
		}
		if rj := h.reloadJournal(t); rj.InProgress {
			t.Fatal("journal must be finalized")
		}
		if got := h.reloadState(t).AppliedSchemaVersion; got != j.MigrationTargetVersion {
			t.Fatalf("migration WAL not replayed: version=%d", got)
		}
		if h.docker.leftoverCalls == 0 {
			t.Fatal("migrator leftovers must be destroyed")
		}
	})

	// 未完成（崩溃于迁移执行中）→ 不知情则交由下次幂等重跑；不误隔离。
	t.Run("unknown_outcome", func(t *testing.T) {
		h := newHarness(t)
		st := h.seedActiveState(t)
		j := inFlightJournal()
		j.Phase = PhaseMigrating
		h.seedJournal(t, j)

		res, err := h.m.Reconcile(applyCtx(), st)
		if err != nil {
			t.Fatal(err)
		}
		if res == nil || res.Code != "" {
			t.Fatalf("outcome-unknown converge must be benign, got %+v", res)
		}
		if st.IsFailedRelease("prod-r18-1") {
			t.Fatal("unknown outcome must NOT quarantine (migrator is idempotent)")
		}
		if rj := h.reloadJournal(t); rj.InProgress {
			t.Fatal("journal must be finalized")
		}
	})

	// 迁移容器已报 41 → 隔离 release + 独立告警。
	t.Run("exit_41_isolated", func(t *testing.T) {
		h := newHarness(t)
		st := h.seedActiveState(t)
		j := inFlightJournal()
		j.Phase = PhaseMigrating
		j.MigrationExitCode = 41
		h.seedJournal(t, j)

		res, err := h.m.Reconcile(applyCtx(), st)
		if err != nil {
			t.Fatal(err)
		}
		if res == nil || res.Code != releaseauth.ErrCodeMigrationBundleMismatch {
			t.Fatalf("exit 41 must surface ERR_MIGRATION_BUNDLE_MISMATCH, got %+v", res)
		}
		if !h.reloadState(t).IsFailedRelease("prod-r18-1") {
			t.Fatal("migrator exit 41 crash must quarantine release")
		}
		if len(h.alerts.alerts) == 0 {
			t.Fatal("independent alarm expected")
		}
	})

	// 已完成迁移但旧槽位异常 → 冻结人工。
	t.Run("completed_old_unhealthy", func(t *testing.T) {
		h := newHarness(t)
		st := h.seedActiveState(t)
		j := inFlightJournal()
		j.Phase = PhaseMigrating
		j.MigrationCompleted = true
		h.seedJournal(t, j)
		h.prober.slots[SlotBlue] = (&slotProbe{}).broken()

		res, err := h.m.Reconcile(applyCtx(), st)
		if err != nil {
			t.Fatal(err)
		}
		if res == nil || res.Code != releaseauth.ErrCodeManualRequired {
			t.Fatalf("broken old slot after migration must freeze, got %+v", res)
		}
		if !h.reloadState(t).ManualRequired {
			t.Fatal("manual_required must persist")
		}
	})
}

func TestReconcileCandidateReadyDestroysIfRouteStillOld(t *testing.T) {
	h := newHarness(t)
	st := h.seedActiveState(t)
	j := inFlightJournal()
	j.Phase = PhaseCandidateReady
	h.seedJournal(t, j)
	h.caddy.upstreamOK = true
	h.caddy.upstreamPort = SlotBlue.Port()

	res, err := h.m.Reconcile(applyCtx(), st)
	if err != nil {
		t.Fatal(err)
	}
	if res.Code != releaseauth.ErrCodeCandidateRejected {
		t.Fatalf("route-still-old candidate must be destroyed+isolated, got %+v", res)
	}
	if len(h.docker.downCalls) != 1 || h.docker.downCalls[0] != SlotGreen.ComposeProject() {
		t.Fatalf("candidate slot must be torn down: %v", h.docker.downCalls)
	}
	if !st.IsFailedRelease("prod-r18-1") {
		t.Fatal("release must be isolated")
	}
	if rj := h.reloadJournal(t); rj.InProgress {
		t.Fatal("journal must be finalized")
	}
	if len(h.alerts.alerts) == 0 {
		t.Fatal("alarm must be sent")
	}
}

func TestReconcileCandidateReadyRouteSeizedResumesAsSwitched(t *testing.T) {
	h := newHarness(t)
	st := h.seedActiveState(t)
	j := inFlightJournal()
	j.Phase = PhaseCandidateReady
	h.seedJournal(t, j)
	// 路由已异常指向候选且外部健康 → 视同 Switched 推进至提交。
	h.caddy.upstreamOK = true
	h.caddy.upstreamPort = SlotGreen.Port()
	h.prober.slots[SlotGreen] = healthySlot(j.TargetSourceSHA)
	h.prober.external = extProbe{ver: VersionInfo{SourceSha: j.TargetSourceSHA}}

	res, err := h.m.Reconcile(applyCtx(), st)
	if err != nil {
		t.Fatal(err)
	}
	if res == nil || res.Code != "" {
		t.Fatalf("route-seized candidate must converge to commit, got %+v", res)
	}
	final := h.reloadState(t)
	if final.ActiveSlot != SlotGreen || final.ActiveGeneration != 18 {
		t.Fatalf("state must flip to candidate: %+v", final)
	}
	if rj := h.reloadJournal(t); rj.InProgress || rj.Phase != PhaseCommitted {
		t.Fatalf("journal must end Committed: %+v", rj)
	}
}

func TestReconcileSwitchingByExternalEvidence(t *testing.T) {
	// 外部已在候选 → 推进至 Switched 并完成窗口与提交。
	t.Run("external_on_candidate", func(t *testing.T) {
		h := newHarness(t)
		st := h.seedActiveState(t)
		j := inFlightJournal()
		j.Phase = PhaseSwitching
		h.seedJournal(t, j)
		h.prober.external = extProbe{ver: VersionInfo{SourceSha: j.TargetSourceSHA}}

		res, err := h.m.Reconcile(applyCtx(), st)
		if err != nil {
			t.Fatal(err)
		}
		if res == nil || res.Code != "" {
			t.Fatalf("healthy switch must converge to commit, got %+v", res)
		}
		if h.reloadState(t).ActiveSlot != SlotGreen {
			t.Fatal("state must flip")
		}
		if h.caddy.restoreCalls != 0 {
			t.Fatal("healthy switch must not restore")
		}
	})

	// 外部仍在旧版本 → 恢复 prev 并转 RollingBack 收敛。
	t.Run("external_on_previous", func(t *testing.T) {
		h := newHarness(t)
		st := h.seedActiveState(t)
		j := inFlightJournal()
		j.Phase = PhaseSwitching
		h.seedJournal(t, j)
		h.prober.external = extProbe{ver: VersionInfo{SourceSha: st.ActiveSourceSHA}}
		h.bindRestoredMode(st.ActiveSourceSHA)
		h.prober.slots[SlotGreen] = healthySlot(j.TargetSourceSHA)
		h.prober.slots[SlotBlue] = healthySlot(st.ActiveSourceSHA)

		res, err := h.m.Reconcile(applyCtx(), st)
		if err != nil {
			t.Fatal(err)
		}
		if res == nil || !res.RolledBack {
			t.Fatalf("switch never took effect → must converge via rollback, got %+v", res)
		}
		if h.caddy.restoreCalls == 0 {
			t.Fatal("Caddyfile.prev must be restored")
		}
		if h.reloadState(t).ActiveSlot != SlotBlue {
			t.Fatal("state must not flip")
		}
		if !h.reloadState(t).IsFailedRelease("prod-r18-1") {
			t.Fatal("crashed-at-switching release must be isolated")
		}
		if len(h.docker.downCalls) != 1 || h.docker.downCalls[0] != SlotGreen.ComposeProject() {
			t.Fatalf("candidate must be torn down: %v", h.docker.downCalls)
		}
	})
}

func TestReconcileSwitchedFullBranches(t *testing.T) {
	// 健康候选 → 补完窗口并提交。
	t.Run("healthy_completes", func(t *testing.T) {
		h := newHarness(t)
		st := h.seedActiveState(t)
		j := inFlightJournal()
		j.Phase = PhaseSwitched
		h.seedJournal(t, j)
		h.prober.external = extProbe{ver: VersionInfo{SourceSha: j.TargetSourceSHA}}

		res, err := h.m.Reconcile(applyCtx(), st)
		if err != nil {
			t.Fatal(err)
		}
		if res == nil || res.Code != "" {
			t.Fatalf("resumed Switched must commit, got %+v", res)
		}
		final := h.reloadState(t)
		if final.ActiveSlot != SlotGreen || final.LastSuccessfulGeneration != 18 || final.AppliedSchemaVersion != 2 {
			t.Fatalf("commit must record schema/generation state: %+v", final)
		}
		if rj := h.reloadJournal(t); rj.InProgress || rj.Phase != PhaseCommitted {
			t.Fatalf("journal must be Committed: %+v", rj)
		}
	})

	// 候选故障（旧槽位健康）→ RollingBack 自动回退。
	t.Run("candidate_fault_rolls_back", func(t *testing.T) {
		h := newHarness(t)
		st := h.seedActiveState(t)
		j := inFlightJournal()
		j.Phase = PhaseSwitched
		h.seedJournal(t, j)
		h.prober.slots[SlotBlue] = healthySlot(st.ActiveSourceSHA)
		h.prober.external.readErr = &ProbeError{Kind: ProbeUnreachable, Detail: "candidate crash"}
		h.bindRestoredMode(st.ActiveSourceSHA)

		res, err := h.m.Reconcile(applyCtx(), st)
		if err != nil {
			t.Fatal(err)
		}
		if res == nil || res.Code != releaseauth.ErrCodeCandidateRolledBack || !res.RolledBack {
			t.Fatalf("resumed Switched candidate fault must roll back, got %+v", res)
		}
		if h.reloadState(t).ActiveSlot != SlotBlue {
			t.Fatal("state must not flip after rollback")
		}
	})

	// 共享 DB 断连（旧槽位亦 503）→ 依赖告警，不切流。
	t.Run("db_down_alerts_no_flip", func(t *testing.T) {
		h := newHarness(t)
		st := h.seedActiveState(t)
		j := inFlightJournal()
		j.Phase = PhaseSwitched
		h.seedJournal(t, j)
		h.prober.external.readErr = &ProbeError{Kind: ProbeUnhealthy, Detail: "db"}
		blue := healthySlot(st.ActiveSourceSHA)
		blue.readyzFn = func() error { return &ProbeError{Kind: ProbeUnhealthy, Detail: "db"} }
		blue.readFn = func() error { return &ProbeError{Kind: ProbeUnhealthy, Detail: "db"} }
		h.prober.slots[SlotBlue] = blue

		res, err := h.m.Reconcile(applyCtx(), st)
		if err != nil {
			t.Fatal(err)
		}
		if res == nil || res.Code != releaseauth.ErrCodeDependencyDBDown || res.ExitCode() != 4 {
			t.Fatalf("resumed Switched with DB down must alert, got %+v", res)
		}
		if h.caddy.restoreCalls != 0 || len(h.docker.downCalls) != 0 {
			t.Fatal("DB-down path must not touch routes or containers")
		}
		found := false
		for _, a := range h.alerts.alerts {
			if a.ErrCode == releaseauth.ErrCodeDependencyDBDown && a.Level == "P0_CRITICAL" {
				found = true
			}
		}
		if !found {
			t.Fatalf("P0 dependency alarm expected: %+v", h.alerts.alerts)
		}
		if h.reloadState(t).IsFailedRelease("prod-r18-1") {
			t.Fatal("DB outage must not isolate release")
		}
	})
}

func TestReconcileRollingBackConvergesByPreviousHealth(t *testing.T) {
	// 在途事务回滚中断：旧槽位恢复 → 收敛为已回退。
	t.Run("inflight_previous_restored", func(t *testing.T) {
		h := newHarness(t)
		st := h.seedActiveState(t)
		j := inFlightJournal()
		j.Phase = PhaseRollingBack
		h.seedJournal(t, j)
		h.bindRestoredMode(st.ActiveSourceSHA)

		res, err := h.m.Reconcile(applyCtx(), st)
		if err != nil {
			t.Fatal(err)
		}
		if res == nil || !res.RolledBack {
			t.Fatalf("interrupted rollback must converge, got %+v", res)
		}
		if h.reloadState(t).ActiveSlot != SlotBlue {
			t.Fatal("in-flight rollback must NOT swap active roles")
		}
		if !h.reloadState(t).IsFailedRelease("prod-r18-1") {
			t.Fatal("release must be isolated after converged rollback")
		}
		if len(h.docker.downCalls) != 1 || h.docker.downCalls[0] != SlotGreen.ComposeProject() {
			t.Fatalf("candidate teardown expected: %v", h.docker.downCalls)
		}
	})

	// 手工回滚中断恢复：active 原是被回退对象 → 成功后交换角色。
	t.Run("manual_interrupted_swaps", func(t *testing.T) {
		h := newHarness(t)
		st := h.seedActiveState(t)
		j := NewJournal(st.ActiveReleaseID, st.ActiveGeneration, st.ActiveManifestHash,
			st.PreviousSlot, st.ActiveSlot, st.ActiveImage, st.ActiveSourceSHA,
			releaseauth.MigrationNone, st.AppliedSchemaVersion, h.clk.Now())
		j.Phase = PhaseRollingBack
		j.Generation = 17
		h.seedJournal(t, j)
		h.bindRestoredMode(st.PreviousSourceSHA)

		res, err := h.m.Reconcile(applyCtx(), st)
		if err != nil {
			t.Fatal(err)
		}
		if res == nil || !res.RolledBack {
			t.Fatalf("manual interrupted rollback must converge, got %+v", res)
		}
		final := h.reloadState(t)
		if final.ActiveSlot != SlotGreen || final.ActiveReleaseID != "prod-r16-1" {
			t.Fatalf("manual rollback must swap roles: %+v", final)
		}
		if !final.IsFailedRelease("prod-r17-1") {
			t.Fatal("rolled-back release must be quarantined")
		}
	})

	// 旧槽位亦无法恢复 → ManualRequired + P0。
	t.Run("previous_unreachable_freezes", func(t *testing.T) {
		h := newHarness(t)
		st := h.seedActiveState(t)
		j := inFlightJournal()
		j.Phase = PhaseRollingBack
		h.seedJournal(t, j)
		h.prober.external = extProbe{ver: VersionInfo{SourceSha: ""}}

		res, err := h.m.Reconcile(applyCtx(), st)
		if err != nil {
			t.Fatal(err)
		}
		if res == nil || res.Code != releaseauth.ErrCodeManualRequired {
			t.Fatalf("unrecoverable rollback must freeze, got %+v", res)
		}
		if !h.reloadState(t).ManualRequired {
			t.Fatal("manual_required must persist after failed converge")
		}
		p0 := false
		for _, a := range h.alerts.alerts {
			if a.Level == "P0_CRITICAL" && a.ErrCode == releaseauth.ErrCodeManualRequired {
				p0 = true
			}
		}
		if !p0 {
			t.Fatalf("P0 alarm expected: %+v", h.alerts.alerts)
		}
	})
}

func TestReconcileCommittedFinalizes(t *testing.T) {
	h := newHarness(t)
	st := h.seedActiveState(t)
	j := inFlightJournal()
	j.Phase = PhaseCommitted
	j.InProgress = true // 崩溃恰好发生于终写前
	h.seedJournal(t, j)

	res, err := h.m.Reconcile(applyCtx(), st)
	if err != nil {
		t.Fatal(err)
	}
	if res == nil || res.Code != "" {
		t.Fatalf("Committed converge is benign, got %+v", res)
	}
	if rj := h.reloadJournal(t); rj.InProgress {
		t.Fatalf("journal must be finalized: %+v", rj)
	}
}

// DEP07：AgentKit 与上游不可用期间的本地自愈/告警全链可运行（本套件全部
// 仅依赖本地文件与注入伪实现，不触网）；此处显式验证告警走本地外发队列。
func TestAlarmsGoToLocalOutboxWithoutNetwork(t *testing.T) {
	h := newHarness(t)
	h.m.sendAlarm(applyCtx(), "prod-r18-1", releaseauth.ErrCodeManualRequired, "manual required during outage")
	if len(h.alerts.alerts) != 1 {
		t.Fatalf("alarm must be delivered to local channel, got %+v", h.alerts.alerts)
	}
	a := h.alerts.alerts[0]
	if a.Level != "P0_CRITICAL" || a.Runbook != "runbooks/ManualRequired.md" {
		t.Fatalf("alarm must cite runbook and P0 level: %+v", a)
	}
	events := h.readEvents(t)
	found := false
	for _, ev := range events {
		if ev.Step == StepSendAlarm && ev.Status == EventStatusSuccess {
			found = true
		}
	}
	if !found {
		t.Fatal("send_alarm event must be recorded")
	}
}
