package statemachine

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/releaseauth"
)

// ---------- 可注入伪实现 ----------

type fakeDocker struct {
	pullErr        error
	pulledImages   []string
	upFail         map[string]error // project → error
	upCalls        []string
	downCalls      []string
	downEnv        []map[string]string
	portProject    string
	portProjectErr error
	migrateExit    int
	migrateErr     error
	migrateCalls   int
	migrateEnv     []map[string]string
	removedImages  []string
	leftoverCalls  int
	removeImgErr   error
}

func newFakeDocker() *fakeDocker { return &fakeDocker{upFail: map[string]error{}} }

func (f *fakeDocker) PullImage(ctx context.Context, ref string) error {
	f.pulledImages = append(f.pulledImages, ref)
	return f.pullErr
}

func (f *fakeDocker) ComposeUpSlot(ctx context.Context, templatePath, project string, env map[string]string, waitTimeout time.Duration) error {
	f.upCalls = append(f.upCalls, project)
	if err, ok := f.upFail[project]; ok {
		return err
	}
	return nil
}

func (f *fakeDocker) ComposeDownSlot(ctx context.Context, templatePath, project string, env map[string]string) error {
	f.downEnv = append(f.downEnv, env)
	f.downCalls = append(f.downCalls, project)
	return nil
}

func (f *fakeDocker) PortProject(ctx context.Context, port int) (string, error) {
	return f.portProject, f.portProjectErr
}

func (f *fakeDocker) ComposeRunMigrator(ctx context.Context, templatePath string, env map[string]string) (int, error) {
	f.migrateCalls++
	f.migrateEnv = append(f.migrateEnv, env)
	return f.migrateExit, f.migrateErr
}

func (f *fakeDocker) RemoveMigratorLeftovers(ctx context.Context) error {
	f.leftoverCalls++
	return nil
}

func (f *fakeDocker) RemoveImage(ctx context.Context, ref string) error {
	f.removedImages = append(f.removedImages, ref)
	return f.removeImgErr
}

type fakeCaddy struct {
	switchCalls  []int
	switchErr    error
	restoreCalls int
	restoreErr   error
	hasPrev      bool
	upstreamPort int
	upstreamOK   bool
}

func (f *fakeCaddy) CurrentUpstream(ctx context.Context) (int, bool, error) {
	return f.upstreamPort, f.upstreamOK, nil
}
func (f *fakeCaddy) Switch(ctx context.Context, port int) error {
	f.switchCalls = append(f.switchCalls, port)
	return f.switchErr
}
func (f *fakeCaddy) Restore(ctx context.Context) error {
	f.restoreCalls++
	return f.restoreErr
}
func (f *fakeCaddy) HasPrevious() bool { return f.hasPrev }

// slotProbe 描述单个槽位的探针响应；*Fn 为动态钩子（返回 nil 表示用静态 err）。
type slotProbe struct {
	readyzErr  error
	smokeErr   error
	readErr    error
	version    VersionInfo
	versionErr error
	readyzFn   func() error
	readFn     func() error
	smokeFn    func() error
}

func healthySlot(sha string) *slotProbe {
	return &slotProbe{version: VersionInfo{AppID: "student-app", SourceSha: sha, BuildID: "b1"}}
}

func (sp *slotProbe) broken() *slotProbe {
	sp.readyzErr = &ProbeError{Kind: ProbeUnreachable, Detail: "conn refused"}
	return sp
}

type extProbe struct {
	readyErr    error
	ver         VersionInfo
	verErr      error
	writeErr    error
	readErr     error
	internalErr error
}

type fakeProber struct {
	slots    map[Slot]*slotProbe
	external extProbe
	// 计数器供断言。
	externalVersionCalls int
	localReadCalls       map[Slot]int
	// restoredFn 为真（典型：Caddyfile.prev 已恢复）后，外部入口改按
	// “旧版本已恢复健康”应答，用于回滚复验场景。
	restoredFn   func() bool
	restoredVer  VersionInfo
	extReadCalls int
	extReadAfter int // >0 时：第 N 次业务读之后开始 503（窗口中途依赖断连）
}

func newFakeProber() *fakeProber {
	return &fakeProber{slots: map[Slot]*slotProbe{}, localReadCalls: map[Slot]int{}}
}

func (f *fakeProber) slot(slot Slot) *slotProbe {
	if sp, ok := f.slots[slot]; ok {
		return sp
	}
	return (&slotProbe{}).broken()
}

func (f *fakeProber) LocalReady(ctx context.Context, slot Slot) error {
	sp := f.slot(slot)
	if sp.readyzFn != nil {
		return sp.readyzFn()
	}
	return sp.readyzErr
}
func (f *fakeProber) LocalVersion(ctx context.Context, slot Slot) (VersionInfo, error) {
	sp := f.slot(slot)
	return sp.version, sp.versionErr
}
func (f *fakeProber) LocalSmoke(ctx context.Context, slot Slot) error {
	sp := f.slot(slot)
	if sp.smokeFn != nil {
		return sp.smokeFn()
	}
	return sp.smokeErr
}
func (f *fakeProber) LocalRead(ctx context.Context, slot Slot) error {
	f.localReadCalls[slot]++
	sp := f.slot(slot)
	if sp.readFn != nil {
		return sp.readFn()
	}
	return sp.readErr
}
func (f *fakeProber) ExternalReady(ctx context.Context) error {
	if f.restoredFn != nil && f.restoredFn() {
		return nil
	}
	return f.external.readyErr
}
func (f *fakeProber) ExternalVersion(ctx context.Context) (VersionInfo, error) {
	f.externalVersionCalls++
	if f.restoredFn != nil && f.restoredFn() {
		return f.restoredVer, nil
	}
	return f.external.ver, f.external.verErr
}
func (f *fakeProber) ExternalBusinessWrite(ctx context.Context) error {
	if f.restoredFn != nil && f.restoredFn() {
		return nil
	}
	return f.external.writeErr
}
func (f *fakeProber) ExternalBusinessRead(ctx context.Context) error {
	f.extReadCalls++
	// extReadAfter>0：前 N 次业务读健康，其后转为 503（窗口中途依赖断连场景）。
	if f.extReadAfter > 0 && f.extReadCalls > f.extReadAfter {
		return &ProbeError{Kind: ProbeUnhealthy, Detail: "db down (window)"}
	}
	if f.restoredFn != nil && f.restoredFn() {
		return nil
	}
	return f.external.readErr
}
func (f *fakeProber) ExternalInternalBlocked(ctx context.Context) error {
	return f.external.internalErr
}

type fakeSource struct {
	calls       int
	etagIn      string
	body        []byte
	etag        string
	notModified bool
	err         error
	fetchHook   func(etag string) ([]byte, string, bool, error)
}

func (f *fakeSource) Fetch(ctx context.Context, etag string) ([]byte, string, bool, error) {
	f.calls++
	f.etagIn = etag
	if f.fetchHook != nil {
		return f.fetchHook(etag)
	}
	if f.notModified {
		return nil, f.etag, true, nil
	}
	return f.body, f.etag, false, f.err
}

type fakeAuthorizer struct {
	calls  int
	result *releaseauth.VerifyResult
	hook   func() *releaseauth.VerifyResult
}

func (f *fakeAuthorizer) Verify(ctx context.Context, raw []byte, cur releaseauth.CurrentState) *releaseauth.VerifyResult {
	f.calls++
	if f.hook != nil {
		return f.hook()
	}
	return f.result
}

type fakeBackup struct {
	err   error
	calls int
}

func (f *fakeBackup) Run(ctx context.Context) error {
	f.calls++
	return f.err
}

type fakeAlerter struct {
	alerts []Alert
}

func (f *fakeAlerter) Send(ctx context.Context, a Alert) error {
	f.alerts = append(f.alerts, a)
	return nil
}

// ---------- 测试时钟与装配 ----------

type fakeClock struct{ now time.Time }

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)}
}
func (c *fakeClock) Now() time.Time          { return c.now }
func (c *fakeClock) Advance(d time.Duration) { c.now = c.now.Add(d) }

type harness struct {
	m      *Machine
	paths  Paths
	docker *fakeDocker
	caddy  *fakeCaddy
	prober *fakeProber
	src    *fakeSource
	auth   *fakeAuthorizer
	backup *fakeBackup
	alerts *fakeAlerter
	clk    *fakeClock
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	paths := NewTestPaths(t.TempDir())
	events, err := NewEventLog(paths.EventsFile, paths.TimingsFile)
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{
		paths:  paths,
		docker: newFakeDocker(),
		caddy:  &fakeCaddy{},
		prober: newFakeProber(),
		src:    &fakeSource{},
		auth:   &fakeAuthorizer{},
		backup: &fakeBackup{},
		alerts: &fakeAlerter{},
		clk:    newFakeClock(),
	}
	h.m = &Machine{
		Paths:      paths,
		Authorizer: h.auth,
		Source:     h.src,
		Docker:     h.docker,
		Caddy:      h.caddy,
		Prober:     h.prober,
		Backup:     h.backup,
		Alerter:    h.alerts,
		Events:     events,
		Now:        h.clk.Now,
		Sleep: func(ctx context.Context, d time.Duration) {
			h.clk.Advance(d)
		},
		ListenPort: func(port int) (io.Closer, error) {
			return io.NopCloser(strings.NewReader("")), nil
		},
	}
	return h
}

func (h *harness) reloadState(t *testing.T) *State {
	t.Helper()
	st, err := LoadState(h.paths.StateFile)
	if err != nil {
		t.Fatalf("reload state: %v", err)
	}
	return st
}

func (h *harness) reloadJournal(t *testing.T) *Journal {
	t.Helper()
	j, err := LoadJournal(h.paths.JournalFile)
	if err != nil {
		t.Fatalf("reload journal: %v", err)
	}
	return j
}

// bindRestoredMode 让外部探针在 caddy 恢复后应答旧版本健康（DEP02 复验）。
func (h *harness) bindRestoredMode(oldSHA string) {
	h.prober.restoredFn = func() bool { return h.caddy.restoreCalls > 0 }
	h.prober.restoredVer = VersionInfo{SourceSha: oldSHA}
}

// seedActiveState 预置线上 state：active=blue gen17(sha A)，previous=green gen16(sha P)。
func (h *harness) seedActiveState(t *testing.T) *State {
	t.Helper()
	st := NewState()
	st.ActiveSlot = SlotBlue
	st.ActiveReleaseID = "prod-r17-1"
	st.ActiveManifestHash = strings.Repeat("17", 32)
	st.ActiveImage = "ghcr.io/shipmate-demo/student-app@sha256:" + strings.Repeat("11", 32)
	st.ActiveSourceSHA = strings.Repeat("a", 40)
	st.ActiveGeneration = 17
	st.PreviousSlot = SlotGreen
	st.PreviousReleaseID = "prod-r16-1"
	st.PreviousManifestHash = strings.Repeat("16", 32)
	st.PreviousImage = "ghcr.io/shipmate-demo/student-app@sha256:" + strings.Repeat("66", 32)
	st.PreviousSourceSHA = strings.Repeat("9", 40)
	st.PreviousGeneration = 16
	st.AppliedSchemaVersion = 1
	st.LastSuccessfulGeneration = 17
	if err := st.Save(h.paths.StateFile, h.clk.Now()); err != nil {
		t.Fatal(err)
	}
	return st
}

// testManifest 返回 gen18 候选（green 槽位，expand → target 2）。
func testManifest() *releaseauth.Manifest {
	return &releaseauth.Manifest{
		SchemaVersion:          1,
		AppID:                  "student-app",
		Environment:            "production",
		ReleaseID:              "prod-r18-1",
		Generation:             18,
		SourceRepositoryID:     "881029384",
		SourceSha:              strings.Repeat("b", 40),
		BuildRunID:             "129840019",
		Image:                  "ghcr.io/shipmate-demo/student-app@sha256:" + strings.Repeat("22", 32),
		Platform:               "linux/amd64",
		ConfigRevision:         "prod-cfg-v2",
		MigrationMode:          releaseauth.MigrationExpand,
		MigrationTargetVersion: 2,
		MigrationsSha256:       strings.Repeat("e", 64),
		OpsCommit:              strings.Repeat("3", 40),
		ApprovalRunID:          "129845102",
		ApprovalRunAttempt:     1,
		ExpiresAt:              newFakeClock().now.Add(24 * time.Hour).UTC().Format(time.RFC3339),
	}
}

func authorized(m *releaseauth.Manifest, hash string) *releaseauth.VerifyResult {
	if hash == "" {
		hash = strings.Repeat("ab", 32)
	}
	return &releaseauth.VerifyResult{
		Outcome: releaseauth.OutcomeAuthorized, Manifest: m, ManifestHash: hash,
		Reason: "test authorized"}
}

func (h *harness) prepareHealthyDeployPipeline(t *testing.T, sha string) {
	t.Helper()
	// Caddy 现行路由指向 blue（18080）。
	h.caddy.upstreamOK = true
	h.caddy.upstreamPort = SlotBlue.Port()
	// 旧槽位 blue 健康；候选 green 依 sha 应答。
	h.prober.slots[SlotBlue] = healthySlot(strings.Repeat("a", 40))
	h.prober.slots[SlotGreen] = healthySlot(sha)
	// 切流后外部全绿。
	h.prober.external = extProbe{ver: VersionInfo{SourceSha: sha}}
	h.src.body = []byte(`{"release_id":"prod-r18-1"}`)
	h.src.etag = `"e18"`
}

// readEvents 读取事件流便于断言步骤序列。
func (h *harness) readEvents(t *testing.T) []Event {
	t.Helper()
	raw := readEventsTail(h.paths.EventsFile, 1<<20)
	events := make([]Event, 0, len(raw))
	for _, line := range raw {
		var ev Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("bad event line: %v", err)
		}
		events = append(events, ev)
	}
	return events
}
