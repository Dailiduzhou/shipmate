package statemachine

import (
	"errors"
	"os"
	"testing"

	"github.com/Dailiduzhou/shipmate/internal/releaseauth"
)

func TestDispatchStopsOnDamagedJournal(t *testing.T) {
	for _, cmd := range []Command{CmdApply, CmdRollback} {
		t.Run(string(cmd), func(t *testing.T) {
			h := newHarness(t)
			h.seedActiveState(t)
			if err := os.WriteFile(h.paths.JournalFile, []byte(`{}`), 0o600); err != nil {
				t.Fatal(err)
			}
			res, err := h.m.Execute(applyCtx(), cmd)
			if err != nil || res.Code != releaseauth.ErrCodeStateDamaged || h.src.calls != 0 || h.caddy.restoreCalls != 0 {
				t.Fatalf("damaged WAL must stop dispatch: result=%+v err=%v poll=%d restore=%d", res, err, h.src.calls, h.caddy.restoreCalls)
			}
		})
	}
}

func TestTransientPullFailureRetriesUnchangedRelease(t *testing.T) {
	h := newHarness(t)
	st := h.seedActiveState(t)
	m := testManifest()
	h.auth.result = authorized(m, "")
	h.prepareHealthyDeployPipeline(t, m.SourceSha)
	// Simulate state persisted by a previous release before its commit.
	st.LastPolledReleaseID, st.LastETag = m.ReleaseID, `"candidate"`
	if err := st.Save(h.paths.StateFile, h.clk.Now()); err != nil {
		t.Fatal(err)
	}
	h.src.fetchHook = func(etag string) ([]byte, string, bool, error) {
		return []byte(`{}`), `"candidate"`, etag == `"candidate"`, nil
	}
	h.docker.pullErr = errors.New("registry temporarily unavailable")
	res, err := h.m.Execute(applyCtx(), CmdApply)
	if err != nil || res.Code != releaseauth.ErrCodePreflightFailed || h.src.etagIn != "" {
		t.Fatalf("first poll should reach the registry with an unconditional fetch: %+v %v", res, err)
	}
	h.docker.pullErr = nil
	res, err = h.m.Execute(applyCtx(), CmdApply)
	if err != nil || res.Code != "" || h.reloadState(t).ActiveReleaseID != m.ReleaseID || h.src.etagIn != "" {
		t.Fatalf("second poll should deploy the same release: %+v %v", res, err)
	}
	res, err = h.m.Execute(applyCtx(), CmdApply)
	if err != nil || !res.AlreadyApplied || h.src.etagIn != `"candidate"` {
		t.Fatalf("terminal 304 still verifies active health: %+v %v", res, err)
	}
}
