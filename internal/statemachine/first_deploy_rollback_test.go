package statemachine

import (
	"testing"

	"github.com/Dailiduzhou/shipmate/internal/releaseauth"
)

// 首发布在「切流成功但外部复验失败」时回退：必须先恢复切流前的空白路由，
// 再销毁候选。旧实现只销毁候选、留下指向已死端口的 Caddyfile —— 外部入口
// 永久 502，且下一次 apply 会把死槽位误判成在役 N-1（resolveActiveSlot）。
func TestFirstDeployFailureRestoresRouteBeforeTeardown(t *testing.T) {
	h := newHarness(t)
	m := testManifest() // 空白状态：无 active，等于首次部署
	h.auth.result = authorized(m, "")
	h.docker.migrateExit = 0
	// 候选自身健康（容器/readyz/version/smoke 全绿），但切流后外部入口不可达
	// → 走首发布回退路径。
	h.prober.slots[SlotGreen] = healthySlot(m.SourceSha)
	h.prober.external = extProbe{readErr: &ProbeError{Kind: ProbeUnreachable,
		Detail: "external entry unreachable"}}
	h.caddy.switchErr = nil

	res, err := h.m.Execute(applyCtx(), CmdApply)
	if err != nil {
		t.Fatal(err)
	}
	if res.Code != releaseauth.ErrCodeInitialDeployFailed && res.Code != releaseauth.ErrCodeCandidateRolledBack {
		t.Fatalf("expected first-deploy failure classification, got %+v", res)
	}
	if h.caddy.restoreCalls == 0 {
		t.Fatal("first-deploy failure must restore the pre-switch (blank) route")
	}
	steps := h.readEvents(t)
	restored := false
	for _, ev := range steps {
		if ev.Step == StepRollbackCaddyRoute && ev.Status == EventStatusSuccess {
			restored = true
		}
	}
	if !restored {
		t.Fatal("rollback_caddy_route success event missing")
	}
	if j := h.reloadJournal(t); j != nil && j.InProgress {
		t.Fatalf("journal must be finalized: %+v", j)
	}
}
