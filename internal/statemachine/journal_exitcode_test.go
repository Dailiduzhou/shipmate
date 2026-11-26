package statemachine

import (
	"testing"

	"github.com/Dailiduzhou/shipmate/internal/releaseauth"
)

// journal 的 migration_exit_code 只允许 {0,41,42,43,44}（internal/schema）。
// 旧实现把 migrator 的任何非零退出码写进去：compose/app 的意外退出码（如 1）
// 会让下一次 LoadJournal 直接 ERR_STATE_DAMAGED，一次失败迁移就能把宿主锁死
// 到人工删 journal。契约外的退出码必须归类为 ERR_MIGRATION_FAILED 且不落盘。
func TestUnexpectedMigratorExitKeepsJournalLoadable(t *testing.T) {
	h := newHarness(t)
	h.seedActiveState(t)
	m := testManifest()
	h.auth.result = authorized(m, "")
	h.prepareHealthyDeployPipeline(t, m.SourceSha)
	h.docker.migrateExit = 1 // 非契约退出码（compose 失败 / app panic）

	res, err := h.m.Execute(applyCtx(), CmdApply)
	if err != nil {
		t.Fatal(err)
	}
	if res.Code != releaseauth.ErrCodeMigrationFailed || res.ExitCode() != 11 {
		t.Fatalf("unexpected exit code must classify as ERR_MIGRATION_FAILED/11, got %+v", res)
	}
	j, err := LoadJournal(h.paths.JournalFile)
	if err != nil {
		t.Fatalf("journal must stay strictly decodable after an unexpected exit code: %v", err)
	}
	if j != nil && j.MigrationExitCode != 0 {
		t.Fatalf("out-of-contract exit code must not be persisted, got %d", j.MigrationExitCode)
	}
	if !h.reloadState(t).IsFailedRelease("prod-r18-1") {
		t.Fatal("release must still be quarantined even though the code is not persisted")
	}
}

// 契约内的 41–44 仍必须落盘：reconcile 靠它区分「迁移已完成/失败类型」。
func TestContractMigratorExitCodeIsPersisted(t *testing.T) {
	h := newHarness(t)
	h.seedActiveState(t)
	m := testManifest()
	h.auth.result = authorized(m, "")
	h.prepareHealthyDeployPipeline(t, m.SourceSha)
	h.docker.migrateExit = 43

	if _, err := h.m.Execute(applyCtx(), CmdApply); err != nil {
		t.Fatal(err)
	}
	j, err := LoadJournal(h.paths.JournalFile)
	if err != nil {
		t.Fatalf("journal must load: %v", err)
	}
	if j == nil || j.MigrationExitCode != 43 {
		t.Fatalf("contract exit code must be persisted for reconcile, got %+v", j)
	}
}
