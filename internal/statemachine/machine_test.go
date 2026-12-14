package statemachine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/releaseauth"
)

// applyCtx 返回默认测试 context。
func applyCtx() context.Context { return context.Background() }

func TestApplyHappyPathExpandCommits(t *testing.T) {
	h := newHarness(t)
	h.seedActiveState(t)
	m := testManifest()
	h.auth.result = authorized(m, "")
	sha := m.SourceSha
	h.prepareHealthyDeployPipeline(t, sha)

	res, err := h.m.Execute(applyCtx(), CmdApply)
	if err != nil {
		t.Fatal(err)
	}
	if res.Code != "" {
		t.Fatalf("apply failed: %+v", res)
	}
	if res.AlreadyApplied || res.Skipped || res.NotModified {
		t.Fatalf("expected a real deploy run, got %+v", res)
	}

	// 状态翻转断言（gen17 blue → gen18 green，previous 归 blue，Gen16 镜像被置换清理）。
	final := h.reloadState(t)
	if final.ActiveSlot != SlotGreen || final.ActiveReleaseID != "prod-r18-1" ||
		final.ActiveGeneration != 18 || final.LastSuccessfulGeneration != 18 {
		t.Fatalf("state not flipped to green/gen18: %+v", final)
	}
	if final.PreviousSlot != SlotBlue || final.PreviousReleaseID != "prod-r17-1" {
		t.Fatalf("previous must record old active: %+v", final)
	}
	if final.AppliedSchemaVersion != 2 {
		t.Fatalf("applied schema version must advance to 2: %+v", final)
	}
	if final.LastETag != `"e18"` || final.LastPolledReleaseID != "prod-r18-1" {
		t.Fatalf("etag/last-polled not persisted: %+v", final)
	}
	if len(final.FailedReleaseIDs) != 0 {
		t.Fatalf("no release should be isolated: %v", final.FailedReleaseIDs)
	}

	// WAL 终态：Committed & in_progress=false。
	j := h.reloadJournal(t)
	if j.InProgress || j.Phase != PhaseCommitted {
		t.Fatalf("journal not finalized: %+v", j)
	}
	if j.MigrationMode != releaseauth.MigrationExpand || !j.MigrationCompleted {
		t.Fatalf("journal migration bookkeeping wrong: %+v", j)
	}

	// 副作用断言：精确 digest 拉取、迁移容器执行、镜像置换清理严格保留两个角色。
	if len(h.docker.pulledImages) != 1 || h.docker.pulledImages[0] != m.Image {
		t.Fatalf("exact digest image must be pulled once: %v", h.docker.pulledImages)
	}
	if h.docker.migrateCalls != 1 {
		t.Fatalf("migrator must run exactly once: %d", h.docker.migrateCalls)
	}
	migrEnv := h.docker.migrateEnv[0]
	if migrEnv[EnvAppImage] != m.Image || migrEnv[EnvMigrationTargetVersion] != "2" ||
		migrEnv[EnvMigrationsSHA256] != m.MigrationsSha256 || migrEnv[EnvReleaseID] != m.ReleaseID {
		t.Fatalf("migrator env binding wrong: %v", migrEnv)
	}
	if h.backup.calls != 1 {
		t.Fatalf("backup gate must run before expand migration: %d", h.backup.calls)
	}
	if len(h.docker.upCalls) != 1 || h.docker.upCalls[0] != SlotGreen.ComposeProject() {
		t.Fatalf("only the non-active candidate slot may be launched: %v", h.docker.upCalls)
	}
	if len(h.docker.downCalls) != 1 || h.docker.downCalls[0] != SlotGreen.ComposeProject() {
		t.Fatalf("only the owned target slot may be recycled: %v", h.docker.downCalls)
	}
	if len(h.docker.removedImages) != 1 ||
		h.docker.removedImages[0] != "ghcr.io/shipmate-demo/student-app@sha256:"+strings.Repeat("66", 32) {
		t.Fatalf("only the displaced gen16 digest may be removed: %v", h.docker.removedImages)
	}
	if len(h.caddy.switchCalls) != 1 || h.caddy.switchCalls[0] != SlotGreen.Port() {
		t.Fatalf("route must switch to candidate exactly once: %v", h.caddy.switchCalls)
	}

	// 事件覆盖关键步骤。
	events := h.readEvents(t)
	for _, want := range []string{StepReleasePoll, StepVerifyAuthorization, StepPreflightCheck, StepPullImage,
		StepRunBackupGate, StepRunExpandMigration, StepVerifyOldSlotHealth, StepStartCandidateSlot,
		StepSwitchCaddyRoute, StepVerifyExternalEntry, StepObserveWindow, StepCommitState} {
		found := false
		for _, ev := range events {
			if ev.Step == want && ev.Status == EventStatusSuccess {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing success event for step %s; events=%+v", want, eventSteps(events))
		}
	}
}

func eventSteps(events []Event) []string {
	steps := make([]string, len(events))
	for i, ev := range events {
		steps[i] = ev.Step + ":" + ev.Status
	}
	return steps
}

func TestApplyHappyPathNoneModeSkipsMigrator(t *testing.T) {
	h := newHarness(t)
	st := h.seedActiveState(t)
	st.AppliedSchemaVersion = 3
	if err := st.Save(h.paths.StateFile, h.clk.Now()); err != nil {
		t.Fatal(err)
	}
	m := testManifest()
	m.MigrationMode = releaseauth.MigrationNone
	m.MigrationTargetVersion = 3
	h.auth.result = authorized(m, "")
	h.prepareHealthyDeployPipeline(t, m.SourceSha)

	res, err := h.m.Execute(applyCtx(), CmdApply)
	if err != nil {
		t.Fatal(err)
	}
	if res.Code != "" {
		t.Fatalf("none-mode apply failed: %+v", res)
	}
	if h.docker.migrateCalls != 0 || h.backup.calls != 0 {
		t.Fatalf("none mode must not run migrator/backup: migrate=%d backup=%d", h.docker.migrateCalls, h.backup.calls)
	}
	final := h.reloadState(t)
	if final.AppliedSchemaVersion != 3 {
		t.Fatalf("schema version must remain 3: %+v", final)
	}
}

func TestNoneModeSchemaMismatchRejected(t *testing.T) {
	h := newHarness(t)
	st := h.seedActiveState(t)
	st.AppliedSchemaVersion = 1
	if err := st.Save(h.paths.StateFile, h.clk.Now()); err != nil {
		t.Fatal(err)
	}
	m := testManifest()
	m.MigrationMode = releaseauth.MigrationNone
	m.MigrationTargetVersion = 2 // 请求 target=2 但宿主已在 1：存在待跑迁移 → none 模式违规
	h.auth.result = authorized(m, "")
	h.prepareHealthyDeployPipeline(t, m.SourceSha)

	res, err := h.m.Execute(applyCtx(), CmdApply)
	if err != nil {
		t.Fatal(err)
	}
	if res.Code != releaseauth.ErrCodeManifestUnauthorized || res.ExitCode() != 3 {
		t.Fatalf("none-mode mismatch must be rejected, got %+v", res)
	}
	if h.docker.migrateCalls != 0 || len(h.docker.upCalls) != 0 || len(h.caddy.switchCalls) != 0 {
		t.Fatalf("rejected release must have zero side effects")
	}
	j := h.reloadJournal(t)
	if j != nil && j.InProgress {
		t.Fatalf("journal must be finalized after rejection: %+v", j)
	}
}

func TestApplyRejectedManifestStopsBeforeAnySideEffect(t *testing.T) {
	h := newHarness(t)
	h.seedActiveState(t)
	h.auth.result = &releaseauth.VerifyResult{
		Outcome: releaseauth.OutcomeRejected, ErrCode: releaseauth.ErrCodeManifestUnauthorized,
		Reason: "forged manifest: approval run not found"}
	h.src.body = []byte(`{}`)

	res, err := h.m.Execute(applyCtx(), CmdApply)
	if err != nil {
		t.Fatal(err)
	}
	if res.Code != releaseauth.ErrCodeManifestUnauthorized || res.ExitCode() != 3 {
		t.Fatalf("SEC09 rejection expected, got %+v", res)
	}
	if h.docker.migrateCalls != 0 || len(h.docker.pulledImages) != 0 || len(h.docker.upCalls) != 0 {
		t.Fatal("rejected manifest must never touch docker")
	}
	// 未接受清单 → ETag 不锁定，下一轮重新核验。
	if h.reloadState(t).LastETag != "" {
		t.Fatal("rejected manifest must not lock etag")
	}
}

func TestApplySkipsIsolatedAndAlreadyAppliedVariants(t *testing.T) {
	m := testManifest()

	// SEC10：失败隔离列表命中 → 跳过。
	h := newHarness(t)
	h.seedActiveState(t)
	h.auth.result = &releaseauth.VerifyResult{
		Outcome: releaseauth.OutcomeSkippedFailed, Manifest: m,
		Reason: "release had failed earlier and is isolated"}
	h.src.body = []byte(`{}`)
	res, err := h.m.Execute(applyCtx(), CmdApply)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Skipped || res.Code != "" {
		t.Fatalf("isolated release must be skipped with exit 0, got %+v", res)
	}
	if h.docker.migrateCalls != 0 || len(h.docker.upCalls) != 0 {
		t.Fatal("isolated release must not redeploy")
	}
}

func TestAlreadyAppliedVerifiesHealthAndReturnsIdempotently(t *testing.T) {
	h := newHarness(t)
	st := h.seedActiveState(t)
	st.ActiveManifestHash = strings.Repeat("ab", 32)
	if err := st.Save(h.paths.StateFile, h.clk.Now()); err != nil {
		t.Fatal(err)
	}
	// 幂等场景：同一 release_id（prod-r17-1）与哈希再次到达。
	m := testManifest()
	m.ReleaseID = "prod-r17-1"
	m.Generation = 17
	m.SourceSha = st.ActiveSourceSHA
	h.auth.result = &releaseauth.VerifyResult{
		Outcome: releaseauth.OutcomeAlreadyApplied, Manifest: m,
		ManifestHash: strings.Repeat("ab", 32),
		Reason:       "identical manifest_hash for active release"}
	h.src.body = []byte(`{}`)
	// 本地槽位 + 外部路由全部健康且 serving 同一 source_sha。
	h.prober.slots[SlotBlue] = healthySlot(st.ActiveSourceSHA)
	h.prober.external = extProbe{ver: VersionInfo{SourceSha: st.ActiveSourceSHA}}

	res, err := h.m.Execute(applyCtx(), CmdApply)
	if err != nil {
		t.Fatal(err)
	}
	if !res.AlreadyApplied || res.Code != "" {
		t.Fatalf("DEP06: identical manifest must return ALREADY_APPLIED/0, got %+v", res)
	}
	if h.docker.migrateCalls != 0 || len(h.docker.upCalls) != 0 || len(h.caddy.switchCalls) != 0 ||
		len(h.docker.pulledImages) != 0 {
		t.Fatal("ALREADY_APPLIED must have zero side effects")
	}
	events := h.readEvents(t)
	found := false
	for _, ev := range events {
		if ev.Step == StepAlreadyAppliedCheck && ev.Status == EventStatusSuccess {
			found = true
		}
	}
	if !found {
		t.Fatal("already_applied_check success event missing")
	}
}

func TestAlreadyAppliedWithDBDownAlertsAndOmitsDeploy(t *testing.T) {
	h := newHarness(t)
	st := h.seedActiveState(t)
	st.ActiveManifestHash = strings.Repeat("ab", 32)
	if err := st.Save(h.paths.StateFile, h.clk.Now()); err != nil {
		t.Fatal(err)
	}
	m := testManifest()
	h.auth.result = &releaseauth.VerifyResult{
		Outcome: releaseauth.OutcomeAlreadyApplied, Manifest: m, ManifestHash: strings.Repeat("ab", 32)}
	h.src.body = []byte(`{}`)
	// 应用活着但依赖断连：readyz 503，业务读 503。
	sp := &slotProbe{readyzErr: &ProbeError{Kind: ProbeUnhealthy, Detail: "db ping failed"}}
	sp.readErr = &ProbeError{Kind: ProbeUnhealthy, Detail: "db down"}
	h.prober.slots[SlotBlue] = sp

	res, err := h.m.Execute(applyCtx(), CmdApply)
	if err != nil {
		t.Fatal(err)
	}
	if res.Code != releaseauth.ErrCodeDependencyDBDown || res.ExitCode() != 4 {
		t.Fatalf("shared DB down during already-applied verify must exit 4, got %+v", res)
	}
	if len(h.alerts.alerts) != 1 || h.alerts.alerts[0].Level != "P0_CRITICAL" {
		t.Fatalf("P0 dependency alarm expected: %+v", h.alerts.alerts)
	}
	if len(h.docker.upCalls) != 0 || len(h.caddy.switchCalls) != 0 {
		t.Fatal("DB-down path must not switch anything")
	}
}

func TestAlreadyAppliedWithDeadActiveFreezesManualRequired(t *testing.T) {
	h := newHarness(t)
	st := h.seedActiveState(t)
	st.ActiveManifestHash = strings.Repeat("ab", 32)
	if err := st.Save(h.paths.StateFile, h.clk.Now()); err != nil {
		t.Fatal(err)
	}
	m := testManifest()
	h.auth.result = &releaseauth.VerifyResult{
		Outcome: releaseauth.OutcomeAlreadyApplied, Manifest: m, ManifestHash: strings.Repeat("ab", 32)}
	// 槽位容器死亡（连接拒绝）→ 冻结人工。
	h.src.body = []byte(`{}`)

	res, err := h.m.Execute(applyCtx(), CmdApply)
	if err != nil {
		t.Fatal(err)
	}
	if res.Code != releaseauth.ErrCodeManualRequired {
		t.Fatalf("dead active slot must freeze automation, got %+v", res)
	}
	if !h.reloadState(t).ManualRequired {
		t.Fatal("state.manual_required must be persisted")
	}
	// 冻结后：apply 被拦截且不再轮询。
	h.auth.calls = 0
	h.src.calls = 0
	res2, err := h.m.Execute(applyCtx(), CmdApply)
	if err != nil {
		t.Fatal(err)
	}
	if res2.Code != releaseauth.ErrCodeManualRequired || h.src.calls != 0 {
		t.Fatalf("frozen state must refuse polling: %+v srcCalls=%d", res2, h.src.calls)
	}
	// --force 解除。
	h.m.AllowManualOverride = true
	m2 := authorized(m, "")
	h.auth.result = m2
	h.prepareHealthyDeployPipeline(t, m.SourceSha)
	res3, err := h.m.Execute(applyCtx(), CmdApply)
	if err != nil {
		t.Fatal(err)
	}
	if res3.Code != "" && res3.Code != releaseauth.ErrCodePreflightFailed {
		t.Fatalf("--force should proceed past freeze (got %+v)", res3)
	}
}

// DEP01：候选槽位不就绪 → 切流前中止并清理候选，线上零中断。
func TestDEP01CandidateNotReadyAbortsBeforeSwitch(t *testing.T) {
	h := newHarness(t)
	h.seedActiveState(t)
	m := testManifest()
	h.auth.result = authorized(m, "")
	h.prepareHealthyDeployPipeline(t, m.SourceSha)
	// 候选槽位 readyz 始终 503。
	cand := h.prober.slots[SlotGreen]
	cand.readyzErr = &ProbeError{Kind: ProbeUnhealthy, Detail: "candidate db wiring broken"}

	res, err := h.m.Execute(applyCtx(), CmdApply)
	if err != nil {
		t.Fatal(err)
	}
	if res.Code != releaseauth.ErrCodeCandidateRejected || res.ExitCode() != 8 {
		t.Fatalf("candidate rejection expected, got %+v", res)
	}
	if len(h.caddy.switchCalls) != 0 {
		t.Fatal("切流绝不能发生在候选未就绪时")
	}
	if len(h.docker.downCalls) != 2 || h.docker.downCalls[0] != SlotGreen.ComposeProject() ||
		h.docker.downCalls[1] != SlotGreen.ComposeProject() {
		t.Fatalf("target must be recycled and failed candidate torn down: %v", h.docker.downCalls)
	}
	final := h.reloadState(t)
	if final.AppliedSchemaVersion != 2 {
		t.Fatalf("traffic failure lost committed migration: %+v", final)
	}
	if !final.IsFailedRelease("prod-r18-1") {
		t.Fatalf("failed release must be isolated: %+v", final)
	}
	if final.ActiveSlot != SlotBlue || final.ActiveGeneration != 17 {
		t.Fatalf("live slot must be untouched: %+v", final)
	}
	if final.PreviousSlot != "" || final.PreviousReleaseID != "" {
		t.Fatalf("consumed previous container must not remain in state: %+v", final)
	}
	foundAlarm := false
	for _, a := range h.alerts.alerts {
		if a.ErrCode == releaseauth.ErrCodeCandidateRejected {
			foundAlarm = true
		}
	}
	if !foundAlarm {
		t.Fatalf("candidate rejection must trigger independent alarm: %+v", h.alerts.alerts)
	}
}

// DEP02：切流后观察窗口候选故障 → ≤120s 自动回退 N-1。
func TestDEP02WindowFaultRollsBackWithinBudget(t *testing.T) {
	h := newHarness(t)
	h.seedActiveState(t)
	m := testManifest()
	h.auth.result = authorized(m, "")
	sha := m.SourceSha
	h.prepareHealthyDeployPipeline(t, sha)

	// 外部入口第一次探版本成功（切流验证），随后业务读故障 → 触发窗口回退；
	// 旧槽位本地依旧健康 → 判定为候选故障。Caddy 恢复后外部入口应答旧版本健康。
	h.prober.external.readErr = &ProbeError{Kind: ProbeUnreachable, Detail: "upstream reset by peer"}
	h.bindRestoredMode(strings.Repeat("a", 40))

	res, err := h.m.Execute(applyCtx(), CmdApply)
	if err != nil {
		t.Fatal(err)
	}
	if res.Code != releaseauth.ErrCodeCandidateRolledBack || !res.RolledBack || res.ExitCode() != 7 {
		t.Fatalf("candidate rolled back expected, got %+v", res)
	}
	if h.caddy.restoreCalls == 0 {
		t.Fatal("route must be restored from Caddyfile.prev")
	}
	if len(h.docker.downCalls) != 2 || h.docker.downCalls[0] != SlotGreen.ComposeProject() ||
		h.docker.downCalls[1] != SlotGreen.ComposeProject() {
		t.Fatalf("target must be recycled and rolled-back candidate torn down: %v", h.docker.downCalls)
	}
	final := h.reloadState(t)
	if final.ActiveSlot != SlotBlue || final.ActiveGeneration != 17 {
		t.Fatalf("rollback must keep N-1 active: %+v", final)
	}
	if final.AppliedSchemaVersion != 2 {
		t.Fatalf("traffic failure lost committed migration: %+v", final)
	}
	if !final.IsFailedRelease("prod-r18-1") {
		t.Fatal("rolled-back release must be isolated")
	}
	if final.PreviousSlot != "" || final.PreviousReleaseID != "" {
		t.Fatalf("consumed previous container must not remain in state: %+v", final)
	}
	j := h.reloadJournal(t)
	if j.InProgress || j.Phase != PhaseRollingBack {
		t.Fatalf("journal must finalize rollback: %+v", j)
	}
	next := testManifest()
	next.MigrationMode = releaseauth.MigrationNone
	next.MigrationTargetVersion = 2
	if failure := h.m.migrationGate(applyCtx(), final, j, next, true); failure != nil || h.docker.migrateCalls != 1 {
		t.Fatalf("same-version none after rollback must skip DDL: %+v calls=%d", failure, h.docker.migrateCalls)
	}
}

// 共享 PostgreSQL 断连（旧槽位亦 503）→ 依赖告警，绝不盲目切流。
func TestDBDownDuringWindowAlertsInsteadOfFlipBack(t *testing.T) {
	h := newHarness(t)
	h.seedActiveState(t)
	m := testManifest()
	h.auth.result = authorized(m, "")
	h.prepareHealthyDeployPipeline(t, m.SourceSha)

	// 切流后的首次外部核验读仍健康；随后观察窗口内共享 DB 整体断连。
	h.prober.extReadAfter = 1
	blue := h.prober.slots[SlotBlue]
	// 窗口期旧槽位 readyz/业务读也 503（共享 DB 判定依据）。
	switchCutover := func() bool { return len(h.caddy.switchCalls) > 0 }
	blue.readyzFn = func() error {
		if switchCutover() {
			return &ProbeError{Kind: ProbeUnhealthy, Detail: "db ping failed"}
		}
		return nil
	}
	blue.readFn = func() error {
		if switchCutover() {
			return &ProbeError{Kind: ProbeUnhealthy, Detail: "db down"}
		}
		return nil
	}

	res, err := h.m.Execute(applyCtx(), CmdApply)
	if err != nil {
		t.Fatal(err)
	}
	if res.Code != releaseauth.ErrCodeDependencyDBDown || res.ExitCode() != 4 {
		t.Fatalf("DB-down must not flip back and forth, got %+v", res)
	}
	if h.caddy.restoreCalls != 0 {
		t.Fatal("DB down must NOT trigger route restore (candidate remains routed)")
	}
	if len(h.docker.downCalls) != 1 || h.docker.downCalls[0] != SlotGreen.ComposeProject() {
		t.Fatalf("DB down must only recycle the old target, not tear down the candidate: %v", h.docker.downCalls)
	}
	found := false
	for _, a := range h.alerts.alerts {
		if a.Level == "P0_CRITICAL" && a.ErrCode == releaseauth.ErrCodeDependencyDBDown {
			found = true
		}
	}
	if !found {
		t.Fatalf("P0 DB-down alarm expected: %+v", h.alerts.alerts)
	}
	// 非候选原因 → release 不被误隔离（修复 DB 后同 release 幂等重入）。
	if h.reloadState(t).IsFailedRelease("prod-r18-1") {
		t.Fatal("dependency outage must not quarantine the release")
	}
}

func TestApplyComposeRecyclesOwnedPreviousSlot(t *testing.T) {
	h := newHarness(t)
	h.seedActiveState(t)
	m := testManifest()
	h.auth.result = authorized(m, "")
	h.prepareHealthyDeployPipeline(t, m.SourceSha)

	// N-1 容器仍绑定目标端口；仅同一 compose project 可以回收。
	h.m.ListenPort = func(port int) (io.Closer, error) { return nil, syscall.EADDRINUSE }
	h.docker.portProject = SlotGreen.ComposeProject()

	res, err := h.m.Execute(applyCtx(), CmdApply)
	if err != nil {
		t.Fatal(err)
	}
	if res.Code != "" {
		t.Fatalf("owned previous slot must be recycled by compose: %+v", res)
	}
	if len(h.docker.downCalls) == 0 || h.docker.downCalls[0] != SlotGreen.ComposeProject() ||
		len(h.docker.upCalls) != 1 || h.docker.upCalls[0] != SlotGreen.ComposeProject() {
		t.Fatalf("compose must recycle the owned target slot: down=%v up=%v",
			h.docker.downCalls, h.docker.upCalls)
	}
}

// DEP03：预检分类退避（端口占用 / 磁盘不足 / 镜像拉取失败）。
func TestDEP03PreflightPortOccupied(t *testing.T) {
	h := newHarness(t)
	h.seedActiveState(t)
	m := testManifest()
	h.auth.result = authorized(m, "")

	// 即使 state 登记过 N-1，其他 project 占用仍按外部冲突处理。
	h.m.ListenPort = func(port int) (io.Closer, error) { return nil, syscall.EADDRINUSE }
	h.docker.portProject = "unrelated-project"

	res, err := h.m.Execute(applyCtx(), CmdApply)
	if err != nil {
		t.Fatal(err)
	}
	if res.Code != releaseauth.ErrCodePreflightFailed || res.ExitCode() != 9 {
		t.Fatalf("occupied target port must classify as preflight failure, got %+v", res)
	}
	if len(h.docker.pulledImages) != 0 {
		t.Fatal("no image may be pulled before port preflight passes")
	}
	// 不杀无关进程：现有容器零操作。
	if len(h.docker.downCalls) != 0 || len(h.docker.upCalls) != 0 {
		t.Fatalf("preflight failure must not touch containers: %v / %v", h.docker.downCalls, h.docker.upCalls)
	}
	if j := h.reloadJournal(t); j != nil && j.InProgress {
		t.Fatalf("journal must be finalized: %+v", j)
	}
}

func TestDEP03ImagePullFailure(t *testing.T) {
	h := newHarness(t)
	h.seedActiveState(t)
	m := testManifest()
	h.auth.result = authorized(m, "")
	h.prepareHealthyDeployPipeline(t, m.SourceSha)
	h.docker.pullErr = errors.New("registry unreachable: dial tcp 443: connection refused")

	res, err := h.m.Execute(applyCtx(), CmdApply)
	if err != nil {
		t.Fatal(err)
	}
	if res.Code != releaseauth.ErrCodeImagePullFailed {
		t.Fatalf("registry unreachable must classify as image pull failure, got %+v", res)
	}
	if h.docker.migrateCalls != 0 || len(h.docker.upCalls) != 0 {
		t.Fatal("failed pull must not migrate or launch slots")
	}
}

// DEP04：排他锁串行。
func TestDEP04HostLockSerialization(t *testing.T) {
	h := newHarness(t)
	lock, err := AcquireHostLock(applyCtx(), h.paths.LockFile, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()

	h.m.LockWait = 200 * time.Millisecond
	res, err := h.m.Execute(applyCtx(), CmdStatus)
	if err != nil {
		t.Fatal(err)
	}
	if res.Code != releaseauth.ErrCodeHostLockBusy || res.ExitCode() != 13 {
		t.Fatalf("concurrent command must serialize and fail fast, got %+v", res)
	}
	lock.Release()
	res2, err := h.m.Execute(applyCtx(), CmdStatus)
	if err != nil {
		t.Fatal(err)
	}
	if res2.Code != "" {
		t.Fatalf("after lock release status must work: %+v", res2)
	}
}

// 迁移容器 41–44 退出码映射、隔离与告警。
func TestMigratorExitCodeClassification(t *testing.T) {
	cases := []struct {
		exit       int
		wantCode   string
		quarantine bool
	}{
		{41, releaseauth.ErrCodeMigrationBundleMismatch, true},
		{42, releaseauth.ErrCodeMigrationLockBusy, true},
		{43, releaseauth.ErrCodeMigrationDriftOrTamper, true},
		{44, releaseauth.ErrCodeMigrationSQLFailed, true},
		{9, releaseauth.ErrCodeMigrationFailed, true},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("exit%d", tc.exit), func(t *testing.T) {
			h := newHarness(t)
			h.seedActiveState(t)
			m := testManifest()
			h.auth.result = authorized(m, "")
			h.prepareHealthyDeployPipeline(t, m.SourceSha)
			h.docker.migrateExit = tc.exit

			res, err := h.m.Execute(applyCtx(), CmdApply)
			if err != nil {
				t.Fatal(err)
			}
			if res.Code != tc.wantCode || res.ExitCode() != 11 {
				t.Fatalf("exit %d must map to %s/11, got %+v", tc.exit, tc.wantCode, res)
			}
			if tc.quarantine && !h.reloadState(t).IsFailedRelease("prod-r18-1") {
				t.Fatalf("exit %d release must be quarantined", tc.exit)
			}
			if len(h.docker.upCalls) != 0 || len(h.caddy.switchCalls) != 0 {
				t.Fatal("migration failure must never launch candidate or switch route")
			}
		})
	}
}

// 备份门禁失败 → 终止发布，旧槽位零影响。
func TestBackupGateFailureAborts(t *testing.T) {
	h := newHarness(t)
	h.seedActiveState(t)
	m := testManifest()
	h.auth.result = authorized(m, "")
	h.prepareHealthyDeployPipeline(t, m.SourceSha)
	h.backup.err = errors.New("pg_dump: connection refused")

	res, err := h.m.Execute(applyCtx(), CmdApply)
	if err != nil {
		t.Fatal(err)
	}
	if res.Code != releaseauth.ErrCodeBackupGateFailed || res.ExitCode() != 10 {
		t.Fatalf("backup gate failure must abort release, got %+v", res)
	}
	if h.docker.migrateCalls != 0 || len(h.docker.upCalls) != 0 {
		t.Fatal("no migration/slot activity allowed after failed backup")
	}
	found := false
	for _, a := range h.alerts.alerts {
		if a.ErrCode == releaseauth.ErrCodeBackupGateFailed {
			found = true
		}
	}
	if !found {
		t.Fatal("backup failure must alarm")
	}
}

// expand 迁移后旧槽位不健康 → 冻结人工并 P0 告警（不盲目继续）。
func TestPostMigrationOldSlotUnhealthyFreezes(t *testing.T) {
	h := newHarness(t)
	h.seedActiveState(t)
	m := testManifest()
	h.auth.result = authorized(m, "")
	h.prepareHealthyDeployPipeline(t, m.SourceSha)
	blue := h.prober.slots[SlotBlue]
	blue.readyzErr = &ProbeError{Kind: ProbeUnhealthy, Detail: "readyz 503 after expand"}

	res, err := h.m.Execute(applyCtx(), CmdApply)
	if err != nil {
		t.Fatal(err)
	}
	if res.Code != releaseauth.ErrCodeManualRequired {
		t.Fatalf("old-slot post-migration failure must freeze, got %+v", res)
	}
	if !h.reloadState(t).ManualRequired {
		t.Fatal("manual_required must be set")
	}
	if len(h.docker.upCalls) != 0 || len(h.caddy.switchCalls) != 0 {
		t.Fatal("candidate must not launch when old slot is broken")
	}
	p0 := false
	for _, a := range h.alerts.alerts {
		if a.Level == "P0_CRITICAL" {
			p0 = true
		}
	}
	if !p0 {
		t.Fatal("P0 alarm expected for N-1 compat suspicion")
	}
}

// 手工 rollback：翻转 active/previous 并隔离当前 release。
func TestManualRollbackCommand(t *testing.T) {
	h := newHarness(t)
	st := h.seedActiveState(t)
	h.caddy.upstreamOK = true
	h.caddy.upstreamPort = SlotBlue.Port()
	h.caddy.hasPrev = true
	// 回退后外部入口服务于旧版本（green / prod-r16-1）。
	h.prober.external = extProbe{ver: VersionInfo{SourceSha: st.PreviousSourceSHA}}

	res, err := h.m.Execute(applyCtx(), CmdRollback)
	if err != nil {
		t.Fatal(err)
	}
	if !res.RolledBack || res.Code != releaseauth.ErrCodeCandidateRolledBack {
		t.Fatalf("manual rollback expected, got %+v", res)
	}
	final := h.reloadState(t)
	if final.ActiveSlot != SlotGreen || final.ActiveReleaseID != "prod-r16-1" ||
		final.PreviousSlot != SlotBlue || final.PreviousReleaseID != "prod-r17-1" {
		t.Fatalf("manual rollback must swap roles: %+v", final)
	}
	if !final.IsFailedRelease("prod-r17-1") {
		t.Fatal("rolled-back current release must be quarantined (timer must not redeploy it)")
	}
	if len(h.docker.downCalls) != 1 || h.docker.downCalls[0] != SlotBlue.ComposeProject() {
		t.Fatalf("old active containers must be torn down: %v", h.docker.downCalls)
	}
}

func TestManualRollbackWithoutPreviousFails(t *testing.T) {
	h := newHarness(t)
	st := NewState()
	st.ActiveSlot = SlotBlue
	st.ActiveReleaseID = "prod-r17-1"
	st.ActiveGeneration = 17
	st.ActiveSourceSHA = strings.Repeat("a", 40)
	st.ActiveImage = "ghcr.io/shipmate-demo/student-app@sha256:" + strings.Repeat("11", 32)
	st.LastSuccessfulGeneration = 17
	if err := st.Save(h.paths.StateFile, h.clk.Now()); err != nil {
		t.Fatal(err)
	}
	res, err := h.m.Execute(applyCtx(), CmdRollback)
	if err != nil {
		t.Fatal(err)
	}
	if res.Code != releaseauth.ErrCodeInitialDeployFailed {
		t.Fatalf("no-previous rollback must fail closed, got %+v", res)
	}
}

// 回滚复验无法在 120s 预算内恢复 → ManualRequired 冻结 + P0。
func TestRollbackBudgetExceededFreezes(t *testing.T) {
	h := newHarness(t)
	st := h.seedActiveState(t)
	m := testManifest()
	h.auth.result = authorized(m, "")
	h.prepareHealthyDeployPipeline(t, m.SourceSha)
	h.prober.external.readErr = &ProbeError{Kind: ProbeUnreachable, Detail: "still broken"}

	res, err := h.m.Execute(applyCtx(), CmdApply)
	if err != nil {
		t.Fatal(err)
	}
	if res.Code != releaseauth.ErrCodeManualRequired || res.ExitCode() != 6 {
		t.Fatalf("unrecoverable rollback must freeze, got %+v", res)
	}
	final := h.reloadState(t)
	if !final.ManualRequired {
		t.Fatal("rollback budget exhaustion must persist manual_required")
	}
	if final.PreviousSlot != "" || final.PreviousReleaseID != "" {
		t.Fatalf("consumed previous container must not remain in state: %+v", final)
	}
	p0 := false
	for _, a := range h.alerts.alerts {
		if a.Level == "P0_CRITICAL" && a.ErrCode == releaseauth.ErrCodeManualRequired {
			p0 = true
		}
	}
	if !p0 {
		t.Fatalf("P0 manual alarm expected: %+v", h.alerts.alerts)
	}
	_ = st
}

// 手工 rollback 成功后必须把 last_successful_generation 同步到回退后的
// active generation；否则下一次 apply 会被 generation replay 拦截。
func TestRollbackSyncsLastSuccessfulGeneration(t *testing.T) {
	h := newHarness(t)
	h.seedActiveState(t) // active=blue gen17，previous=green gen16，last_successful=17
	h.prober.slots[SlotGreen] = healthySlot(strings.Repeat("9", 40))
	h.bindRestoredMode(strings.Repeat("9", 40))

	res, err := h.m.Execute(applyCtx(), CmdRollback)
	if err != nil {
		t.Fatal(err)
	}
	if res.Code != releaseauth.ErrCodeCandidateRolledBack {
		t.Fatalf("expected successful rollback, got %+v", res)
	}
	final := h.reloadState(t)
	if final.ActiveGeneration != 16 {
		t.Fatalf("rollback must make previous gen16 active, got %d", final.ActiveGeneration)
	}
	if final.LastSuccessfulGeneration != 16 {
		t.Fatalf("rollback must sync last_successful_generation to 16, got %d", final.LastSuccessfulGeneration)
	}
}

type statelessDocker struct {
	*fakeDocker
	upTemplate    string
	upEnv         map[string]string
	downTemplates []string
}

func (d *statelessDocker) ComposeUpSlot(ctx context.Context, path, project string, env map[string]string, timeout time.Duration) error {
	d.upTemplate, d.upEnv = path, env
	return d.fakeDocker.ComposeUpSlot(ctx, path, project, env, timeout)
}

func (d *statelessDocker) ComposeDownSlot(ctx context.Context, path, project string, env map[string]string) error {
	d.downTemplates = append(d.downTemplates, path)
	return d.fakeDocker.ComposeDownSlot(ctx, path, project, env)
}

type statelessProber struct {
	*fakeProber
	ready, blocked, failBlockedAt int
}

func (p *statelessProber) ExternalReady(ctx context.Context) error {
	p.ready++
	return p.fakeProber.ExternalReady(ctx)
}

func (p *statelessProber) ExternalInternalBlocked(ctx context.Context) error {
	p.blocked++
	if p.blocked == p.failBlockedAt {
		return errors.New("internal endpoint exposed")
	}
	return p.fakeProber.ExternalInternalBlocked(ctx)
}

func newStatelessHarness(t *testing.T) (*harness, *statelessDocker, *statelessProber) {
	t.Helper()
	h := newHarness(t)
	st := h.seedActiveState(t)
	st.AppliedSchemaVersion = 0
	if err := st.Save(h.paths.StateFile, h.clk.Now()); err != nil {
		t.Fatal(err)
	}
	m := testManifest()
	m.MigrationMode, m.MigrationTargetVersion = releaseauth.MigrationNone, 0
	h.auth.result = authorized(m, "")
	h.prepareHealthyDeployPipeline(t, m.SourceSha)
	h.m.Policy = &releaseauth.HostPolicy{AppProfile: releaseauth.AppProfileWebStateless}
	h.m.Backup = nil
	h.prober.slots[SlotGreen].smokeFn = func() error { t.Fatal("unexpected local smoke"); return nil }
	h.prober.external.writeErr = errors.New("unexpected business write")
	h.prober.external.readErr = errors.New("unexpected business read")
	d := &statelessDocker{fakeDocker: h.docker}
	p := &statelessProber{fakeProber: h.prober}
	h.m.Docker, h.m.Prober = d, p
	return h, d, p
}

func TestStatelessApply(t *testing.T) {
	h, d, p := newStatelessHarness(t)
	start := h.clk.Now()
	res, err := h.m.Execute(applyCtx(), CmdApply)
	if err != nil || !res.OK() {
		t.Fatalf("apply: %+v %v", res, err)
	}
	path := filepath.Join(h.paths.TemplateDir, "compose.stateless.yaml")
	m := h.auth.result.Manifest
	if d.upTemplate != path || len(d.downTemplates) != 1 || d.downTemplates[0] != path ||
		!maps.Equal(d.upEnv, map[string]string{EnvAppImage: m.Image, EnvSlotPort: "18081", EnvConfigRevision: m.ConfigRevision, EnvConfigDir: h.paths.ConfigDir}) ||
		len(d.downEnv[0]) != 4 || d.migrateCalls != 0 {
		t.Fatalf("unexpected compose calls: %+v down=%v", d, d.downEnv)
	}
	if p.ready < 3 || p.blocked != p.ready || p.externalVersionCalls == 0 || p.extReadCalls != 0 ||
		len(p.localReadCalls) != 0 || h.clk.Now().Sub(start) < h.m.ObservedWindow {
		t.Fatalf("unexpected stateless probes: %+v", p)
	}
	st, j := h.reloadState(t), h.reloadJournal(t)
	if st.ActiveSlot != SlotGreen || st.ActiveReleaseID != m.ReleaseID || st.PreviousSlot != SlotBlue ||
		st.AppliedSchemaVersion != 0 || j.InProgress || j.Phase != PhaseCommitted {
		t.Fatalf("stateless commit: %+v %+v", st, j)
	}
}

func TestStatelessObservationFault(t *testing.T) {
	for _, healthy := range []bool{true, false} {
		t.Run(fmt.Sprintf("previousHealthy=%t", healthy), func(t *testing.T) {
			h, d, p := newStatelessHarness(t)
			p.failBlockedAt = 3 // 切流后复验与首轮观察通过，第二轮封禁失效。
			oldChecked := false
			h.prober.slots[SlotBlue].readyzFn = func() error {
				oldChecked = true
				if !healthy {
					return &ProbeError{Kind: ProbeUnhealthy}
				}
				return nil
			}
			want := releaseauth.ErrCodeCandidateRolledBack
			if healthy {
				h.bindRestoredMode(h.prober.slots[SlotBlue].version.SourceSha)
			} else {
				want = releaseauth.ErrCodeManualRequired
			}
			res, err := h.m.Execute(applyCtx(), CmdApply)
			if err != nil || res.Code != want || res.RolledBack != healthy || h.caddy.restoreCalls != 1 ||
				!oldChecked || len(p.localReadCalls) != 0 || p.extReadCalls != 0 ||
				len(d.downTemplates) != 2 || d.downTemplates[1] != h.paths.StatelessSlotTemplate {
				t.Fatalf("rollback: %+v %v, docker=%+v probes=%+v", res, err, d, p)
			}
			if st := h.reloadState(t); st.ActiveSlot != SlotBlue || st.ActiveGeneration != 17 || st.ManualRequired != !healthy {
				t.Fatalf("unexpected rollback state: %+v", st)
			}
		})
	}
}

func TestStatelessAlreadyAppliedUnhealthy(t *testing.T) {
	h, _, p := newStatelessHarness(t)
	st := h.reloadState(t)
	p.slots[st.ActiveSlot].readyzErr = &ProbeError{Kind: ProbeUnhealthy}
	res, err := h.m.verifyAlreadyApplied(applyCtx(), st)
	if err != nil || res.Code != releaseauth.ErrCodeManualRequired || len(p.localReadCalls) != 0 || !h.reloadState(t).ManualRequired {
		t.Fatalf("unhealthy stateless release: %+v %v", res, err)
	}
}

func TestStatusPolicyAndCustomPorts(t *testing.T) {
	h := newHarness(t)
	h.m.Paths.SlotPortBlue, h.m.Paths.SlotPortGreen = 28080, 28081
	h.caddy.upstreamOK = true
	for _, tc := range []struct {
		policy        releaseauth.HostPolicy
		port          int
		slot          Slot
		mode, profile string
	}{
		{releaseauth.HostPolicy{}, 28080, SlotBlue, "team", "postgres-app"},
		{releaseauth.HostPolicy{ApprovalMode: "solo", AppProfile: "web-stateless"}, 28081, SlotGreen, "solo", "web-stateless"},
	} {
		h.m.Policy = &tc.policy
		h.caddy.upstreamPort = tc.port
		res, err := h.m.Execute(applyCtx(), CmdStatus)
		if err != nil {
			t.Fatal(err)
		}
		var report map[string]any
		if err := json.Unmarshal([]byte(res.Message), &report); err != nil {
			t.Fatal(err)
		}
		if report["approval_mode"] != tc.mode || report["app_profile"] != tc.profile || res.Report.RouteSlot != tc.slot || res.Report.RoutePort != tc.port {
			t.Fatalf("unexpected status: %s", res.Message)
		}
	}
}

func TestStatelessCustomPortReconcileCandidateReady(t *testing.T) {
	h, d, _ := newStatelessHarness(t)
	h.m.Paths.SlotPortGreen = 28081
	h.caddy.upstreamPort = 28081
	m := h.auth.result.Manifest
	j := NewJournal(m.ReleaseID, m.Generation, h.auth.result.ManifestHash, SlotBlue, SlotGreen, m.Image, m.SourceSha, m.MigrationMode, 0, h.clk.Now())
	j.Phase = PhaseCandidateReady
	if err := j.Save(h.paths.JournalFile, h.clk.Now()); err != nil {
		t.Fatal(err)
	}
	res, err := h.m.Execute(applyCtx(), CmdReconcile)
	if err != nil || !res.OK() || len(d.downCalls) != 0 || h.reloadState(t).ActiveSlot != SlotGreen {
		t.Fatalf("custom candidate route lost: %+v %v", res, err)
	}
}

func TestStatelessFirstDeployVersionMismatch(t *testing.T) {
	h, d, p := newStatelessHarness(t)
	if err := NewState().Save(h.paths.StateFile, h.clk.Now()); err != nil {
		t.Fatal(err)
	}
	h.caddy.upstreamOK = false
	p.external.ver.SourceSha = strings.Repeat("c", 40)
	res, err := h.m.Execute(applyCtx(), CmdApply)
	if err != nil || res.Code != releaseauth.ErrCodeInitialDeployFailed || h.caddy.restoreCalls != 1 ||
		len(d.downTemplates) != 2 || d.downTemplates[1] != h.paths.StatelessSlotTemplate {
		t.Fatalf("first deploy rollback: %+v %v, docker=%+v", res, err, d)
	}
}

func TestStatelessInterruptedObservationPreservesJournal(t *testing.T) {
	h, _, _ := newStatelessHarness(t)
	for _, cmd := range []Command{CmdApply, CmdReconcile} {
		ctx, cancel := context.WithCancel(applyCtx())
		h.m.Sleep = func(context.Context, time.Duration) { cancel() }
		_, err := h.m.Execute(ctx, cmd)
		cancel()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("%s: expected canceled observation, got %v", cmd, err)
		}
	}
	if j := h.reloadJournal(t); !j.InProgress || j.Phase != PhaseSwitched || h.caddy.restoreCalls != 0 || len(h.alerts.alerts) != 0 {
		t.Fatalf("interrupted observation must retain Switched without DB alert: %+v", j)
	}
}

func TestSlotTemplateSelection(t *testing.T) {
	for _, paths := range []Paths{DefaultPaths(), NewTestPaths(t.TempDir())} {
		want := filepath.Join(paths.TemplateDir, "compose.stateless.yaml")
		if paths.StatelessSlotTemplate != want || paths.SlotTemplateFor(false) != paths.SlotTemplate {
			t.Fatalf("wrong slot templates: %+v", paths)
		}
		paths.StatelessSlotTemplate = ""
		if paths.SlotTemplateFor(true) != want {
			t.Fatalf("missing derived path %s", want)
		}
	}
}

func TestStatelessLocalVersionMismatch(t *testing.T) {
	h, _, p := newStatelessHarness(t)
	p.slots[SlotGreen].version.SourceSha = strings.Repeat("c", 40)
	res, err := h.m.Execute(applyCtx(), CmdApply)
	if err != nil || res.Code != releaseauth.ErrCodeCandidateRejected || len(h.caddy.switchCalls) != 0 {
		t.Fatalf("wrong local source must stop before switching: %+v %v", res, err)
	}
}
