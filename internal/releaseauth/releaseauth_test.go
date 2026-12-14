package releaseauth

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/schema"
)

func validManifestJSON() map[string]any {
	return map[string]any{
		"schema_version":           1,
		"app_id":                   "student-app",
		"environment":              "production",
		"release_id":               "prod-129845102-1",
		"generation":               18,
		"source_repository_id":     "881029384",
		"source_sha":               "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b",
		"build_run_id":             "129840019",
		"image":                    "ghcr.io/shipmate-demo/student-app@sha256:4b227777d4dd1fc61c6f884f48641d02a4d121d3fd328cb08b5531fcacdabf8a",
		"platform":                 "linux/amd64",
		"config_revision":          "prod-cfg-v2",
		"migration_mode":           "expand",
		"migration_target_version": 2,
		"migrations_sha256":        "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		"ops_commit":               "3c59dc048e8850243be8079a5c74d079782190ab",
		"approval_run_id":          "129845102",
		"approval_run_attempt":     1,
		"expires_at":               "2099-11-26T10:00:00Z",
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return raw
}

// ---- 严格解码（SEC08/SEC09 前置防线） ----

func TestStrictDecodeRejectsMalformedManifests(t *testing.T) {
	base := mustJSON(t, validManifestJSON())
	cases := []struct {
		name string
		mutS func(s string) string
	}{
		{"dup top key", func(s string) string {
			return strings.Replace(s, `"schema_version":1,`, `"schema_version":1,"schema_version":1,`, 1)
		}},
		{"dup nested key", func(s string) string {
			// manifest 顶层无嵌套对象；借 state/journal 之外的方式构造嵌套重复键用例在下方独立覆盖。
			return strings.Replace(s, `"platform":"linux/amd64",`, `"platform":"linux/amd64","extra_key":1,`, 1)
		}},
		{"unknown field", func(s string) string {
			return strings.Replace(s, `"platform":"linux/amd64",`, `"platform":"linux/amd64","command":"x",`, 1)
		}},
		{"trailing garbage", func(s string) string { return s + " {}" }},
		{"oversize", func(s string) string {
			return s[:len(s)-1] + "," + strings.Repeat(`"x":"`+strings.Repeat("a", 70_000)+`"}`, 1)
		}},
		{"bad json", func(s string) string { return "{" }},
		{"migration_mode contract", func(s string) string {
			return strings.Replace(s, `"migration_mode":"expand"`, `"migration_mode":"contract"`, 1)
		}},
		{"image without digest", func(s string) string {
			return strings.Replace(s, "@sha256:4b227777d4dd1fc61c6f884f48641d02a4d121d3fd328cb08b5531fcacdabf8a", ":latest", 1)
		}},
		{"inline compose forbidden shape", func(s string) string {
			return strings.Replace(s, `"config_revision":"prod-cfg-v2"`, `"config_revision":"prod-cfg-v2","sql_url":"postgres://x"`, 1)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mutated := tc.mutS(string(base))
			if _, err := StrictDecodeManifest([]byte(mutated)); err == nil {
				t.Fatalf("expected strict decode rejection, got acceptance")
			}
		})
	}
}

func TestStrictDecodeRejectsDuplicateNestedKeys(t *testing.T) {
	valid := string(mustJSON(t, validManifestJSON()))
	for _, field := range []string{`,"extra":{"x":1,"x":2}}`, `,"extra":["value"],"generation":18}`} {
		raw := []byte(strings.TrimSuffix(valid, "}") + field)
		if _, err := StrictDecodeManifest(raw); !schema.IsStrictError(err, schema.ReasonDuplicateKey) {
			t.Fatalf("expected duplicate-key rejection, got %v", err)
		}
	}
}

func TestStrictDecodeAcceptsValidManifest(t *testing.T) {
	m, err := StrictDecodeManifest(mustJSON(t, validManifestJSON()))
	if err != nil {
		t.Fatalf("valid manifest rejected: %v", err)
	}
	if m.ReleaseID != "prod-129845102-1" || m.Generation != 18 || !m.IsExpand() {
		t.Fatalf("unexpected decode result: %+v", m)
	}
	if _, err := m.ExpiryTime(); err != nil {
		t.Fatalf("expiry parse: %v", err)
	}
}

func TestCanonicalManifestHashIsOrderInsensitive(t *testing.T) {
	a := `{"a":1,"b":[3,2],"c":"x"}`
	b := `{
		"c":"x",
		"b":[3,2],
		"a":1
	}`
	ha, err := CanonicalManifestHash([]byte(a))
	if err != nil {
		t.Fatal(err)
	}
	hb, err := CanonicalManifestHash([]byte(b))
	if err != nil {
		t.Fatal(err)
	}
	if ha != hb {
		t.Fatalf("JCS hash must be key-order insensitive: %s vs %s", ha, hb)
	}
	if _, err := CanonicalManifestHash([]byte("not json")); err == nil {
		t.Fatal("non-JSON must not be canonicalized")
	}
}

// ---- 宿主策略静态核验 ----

func testPolicy() *HostPolicy {
	return &HostPolicy{
		SchemaVersion:          1,
		AppID:                  "student-app",
		Environment:            "production",
		OpsRepoID:              777,
		AppRepoID:              881029384,
		ReleaseWorkflowID:      55501,
		ImageRegistryPrefixes:  []string{"ghcr.io/shipmate-demo/"},
		AllowedConfigRevisions: []string{"prod-cfg-v1", "prod-cfg-v2"},
		OpsScriptsSHA256:       map[string]string{"scripts/backup-db.sh": strings.Repeat("0", 64)},
	}
}

func TestPolicyStaticChecks(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "prod-cfg-v2.yaml"), []byte("k: v"), 0o644); err != nil {
		t.Fatal(err)
	}
	pol := testPolicy()
	badImage := mustJSON(t, func() map[string]any {
		m := validManifestJSON()
		m["image"] = "docker.io/evil/student-app@sha256:" + strings.Repeat("a", 64)
		return m
	}())
	manBadImage, err := StrictDecodeManifest(badImage)
	if err != nil {
		t.Fatal(err)
	}
	if err := pol.CheckPolicyStatic(manBadImage, dir); err == nil || !strings.Contains(err.Error(), "registry") {
		t.Fatalf("non-allowlisted registry must be rejected, got %v", err)
	}

	m := validManifestJSON()
	m["config_revision"] = "prod-cfg-v9"
	manBadRev, _ := StrictDecodeManifest(mustJSON(t, m))
	if err := pol.CheckPolicyStatic(manBadRev, dir); err == nil || !strings.Contains(err.Error(), "config_revision") {
		t.Fatalf("non-allowlisted revision must be rejected, got %v", err)
	}

	m = validManifestJSON()
	m["source_repository_id"] = "111"
	manBadRepo, _ := StrictDecodeManifest(mustJSON(t, m))
	if err := pol.CheckPolicyStatic(manBadRepo, dir); err != nil {
		t.Fatalf("app id etc fine: %v", err)
	}

	// 宿主缺 config 文件 → 拒绝。
	dir2 := t.TempDir()
	man, _ := StrictDecodeManifest(mustJSON(t, validManifestJSON()))
	if err := pol.CheckPolicyStatic(man, dir2); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("missing host config file must be rejected, got %v", err)
	}
}

func TestStatelessMigrationPolicy(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "prod-cfg-v2.yaml"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	p := testPolicy()
	p.AppProfile = AppProfileWebStateless
	for _, tc := range []struct {
		mode   string
		target int
		ok     bool
	}{{"expand", 1, false}, {"none", 1, false}, {"none", 0, true}} {
		raw := encodeManifestWithOverrides(t, func(m map[string]any) {
			m["migration_mode"], m["migration_target_version"] = tc.mode, tc.target
		})
		m, err := StrictDecodeManifest(raw)
		if err != nil {
			t.Fatal(err)
		}
		err = p.CheckPolicyStatic(m, dir)
		if (err == nil) != tc.ok || (err != nil && (!IsVerifyError(err) || !strings.Contains(err.Error(), "web-stateless"))) {
			t.Errorf("mode=%s target=%d: %v", tc.mode, tc.target, err)
		}
	}
}

// ---- ops_commit 逐字段绑定 ----

func TestProdBindsMatch(t *testing.T) {
	m, _ := StrictDecodeManifest(mustJSON(t, validManifestJSON()))
	rec := &ProdRecord{
		SchemaVersion: 1, AppID: m.AppID, SourceSha: m.SourceSha, BuildRunID: m.BuildRunID,
		Image: m.Image, ConfigRevision: m.ConfigRevision, MigrationMode: m.MigrationMode,
		MigrationTargetVersion: m.MigrationTargetVersion, MigrationsSha256: m.MigrationsSha256,
	}
	if ok, diff := ProdBindsMatch(rec, m); !ok {
		t.Fatalf("identical records must match, diff=%s", diff)
	}
	for _, field := range []struct {
		name string
		mut  func(r *ProdRecord)
	}{
		{"app_id", func(r *ProdRecord) { r.AppID = "other" }},
		{"source_sha", func(r *ProdRecord) { r.SourceSha = strings.Repeat("f", 40) }},
		{"build_run_id", func(r *ProdRecord) { r.BuildRunID = "1" }},
		{"image", func(r *ProdRecord) { r.Image = "ghcr.io/shipmate-demo/student-app@sha256:" + strings.Repeat("b", 64) }},
		{"config_revision", func(r *ProdRecord) { r.ConfigRevision = "prod-cfg-v1" }},
		{"migration_mode", func(r *ProdRecord) { r.MigrationMode = "none" }},
		{"migration_target_version", func(r *ProdRecord) { r.MigrationTargetVersion = 99 }},
		{"migrations_sha256", func(r *ProdRecord) { r.MigrationsSha256 = strings.Repeat("c", 64) }},
	} {
		mutated := *rec
		field.mut(&mutated)
		if ok, diff := ProdBindsMatch(&mutated, m); ok || !strings.Contains(diff, field.name+" mismatch") {
			t.Fatalf("field %s must diverge: ok=%v diff=%s", field.name, ok, diff)
		}
	}
}

// ---- GitHub 伪实现 ----

type fakeGH struct {
	repoErr    error
	run        WorkflowRun
	runErr     error
	jobs       []WorkflowJob
	jobsErr    error
	contentsFn func(path, ref string) ([]byte, error)
	releases   []Release
	assetFn    func(url, etag string) ([]byte, string, bool, error)
	dlCalls    []string
}

func (f *fakeGH) RepositoryRef(ctx context.Context, repoID int64) (string, string, error) {
	if f.repoErr != nil {
		return "", "", f.repoErr
	}
	return "shipmate-demo", "student-ops", nil
}

func (f *fakeGH) GetWorkflowRun(ctx context.Context, owner, repo string, runID int64) (WorkflowRun, error) {
	if f.runErr != nil {
		return WorkflowRun{}, f.runErr
	}
	return f.run, nil
}

func (f *fakeGH) ListWorkflowJobs(ctx context.Context, owner, repo string, runID, attempt int64) ([]WorkflowJob, error) {
	if f.jobsErr != nil {
		return nil, f.jobsErr
	}
	return f.jobs, nil
}

func (f *fakeGH) DownloadContents(ctx context.Context, owner, repo, path, ref string, maxBytes int64) ([]byte, error) {
	if f.contentsFn == nil {
		return nil, nil
	}
	return f.contentsFn(path, ref)
}

func (f *fakeGH) ListReleases(ctx context.Context, owner, repo string, pageLimit int) ([]Release, error) {
	return f.releases, nil
}

func (f *fakeGH) DownloadReleaseAsset(ctx context.Context, url, etag string, maxBytes int64) ([]byte, string, bool, error) {
	f.dlCalls = append(f.dlCalls, url)
	return f.assetFn(url, etag)
}

func fakeHappyGH(t *testing.T) *fakeGH {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(mustJSON(t, validManifestJSON()), &m); err != nil {
		t.Fatal(err)
	}
	rec := map[string]any{
		"schema_version": 1, "app_id": "student-app",
		"source_sha":   m["source_sha"],
		"build_run_id": m["build_run_id"],
		"image":        m["image"], "config_revision": m["config_revision"],
		"migration_mode": "expand", "migration_target_version": 2,
		"migrations_sha256": m["migrations_sha256"],
	}
	return &fakeGH{
		run: WorkflowRun{
			ID: 129845102, Status: "completed", Conclusion: "success",
			HeadSHA:    "3c59dc048e8850243be8079a5c74d079782190ab",
			WorkflowID: 55501, Attempt: 1, Number: 18, RepoID: 777, Event: "push", HeadBranch: "main",
		},
		jobs: []WorkflowJob{
			{Name: "verify-candidate", Status: "completed", Conclusion: "success", Attempt: 1},
			{Name: ApprovalJobNameFixed, Status: "completed", Conclusion: "success", Attempt: 1},
			{Name: "publish-manifest", Status: "completed", Conclusion: "success", Attempt: 1},
		},
		contentsFn: func(path, ref string) ([]byte, error) {
			if path != "requests/prod.json" || ref != "3c59dc048e8850243be8079a5c74d079782190ab" {
				t.Errorf("unexpected content fetch %s@%s", path, ref)
			}
			return mustJSON(t, rec), nil
		},
	}
}

func newVerifier(gh GHClient, policy *HostPolicy, configDir string) *Verifier {
	if policy == nil {
		policy = testPolicy()
	}
	return NewVerifier(policy, gh, configDir, func() time.Time {
		return time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)
	})
}

func emptyState() CurrentState { return CurrentState{} }

func encodeManifestWithOverrides(t *testing.T, mutate func(m map[string]any)) []byte {
	t.Helper()
	m := validManifestJSON()
	if mutate != nil {
		mutate(m)
	}
	return mustJSON(t, m)
}

// ---- Verifier 全面用例（SEC09 / SEC10 / DEP06） ----

func TestVerifyAuthorizedHappyPath(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "prod-cfg-v2.yaml"), []byte("k: v"), 0o644); err != nil {
		t.Fatal(err)
	}
	gh := fakeHappyGH(t)
	res := newVerifier(gh, nil, dir).Verify(context.Background(), encodeManifestWithOverrides(t, nil), emptyState())
	if res.Outcome != OutcomeAuthorized {
		t.Fatalf("expected authorized, got %+v", res)
	}
	if !res.ApprovalVerified || !res.BindVerified {
		t.Fatal("approval and binding must both be verified")
	}
	if !strings.Contains(res.Reason, "verified ops run 129845102") {
		t.Fatalf("reason must cite run evidence: %q", res.Reason)
	}
}

func TestApprovalModes(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "prod-cfg-v2.yaml"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	raw := mustJSON(t, validManifestJSON())
	for _, tc := range []struct {
		name           string
		patch          func(*fakeGH)
		teamOK, soloOK bool
	}{
		{"success", func(g *fakeGH) {}, true, true},
		{"skipped", func(g *fakeGH) { g.jobs[1].Conclusion = "skipped" }, false, true},
		{"omitted", func(g *fakeGH) { g.jobs = g.jobs[:1] }, false, true},
		{"failed", func(g *fakeGH) { g.jobs[1].Conclusion = "failure" }, false, false},
		{"pending", func(g *fakeGH) { g.jobs[1].Status = "queued" }, false, false},
		{"stale approval", func(g *fakeGH) { g.jobs[1].Attempt++ }, false, false},
		{"empty", func(g *fakeGH) { g.jobs = nil }, false, false},
		{"jobs unavailable", func(g *fakeGH) { g.jobsErr = errFakeTransport }, false, false},
		{"stale success", func(g *fakeGH) { g.jobs = g.jobs[:1]; g.jobs[0].Attempt++ }, false, false},
		{"incomplete", func(g *fakeGH) { g.jobs = g.jobs[:1]; g.jobs[0].Status = "in_progress" }, false, false},
		{"no success", func(g *fakeGH) { g.jobs = g.jobs[:1]; g.jobs[0].Conclusion = "skipped" }, false, false},
		{"workflow", func(g *fakeGH) { g.run.WorkflowID++ }, false, false},
		{"repository", func(g *fakeGH) { g.run.RepoID++ }, false, false},
		{"generation", func(g *fakeGH) { g.run.Number++ }, false, false},
		{"tampered request", func(g *fakeGH) {
			g.jobs = g.jobs[:1]
			fetch := g.contentsFn
			g.contentsFn = func(path, ref string) ([]byte, error) {
				raw, err := fetch(path, ref)
				return bytes.Replace(raw, []byte("prod-cfg-v2"), []byte("prod-cfg-v1"), 1), err
			}
		}, false, false},
	} {
		for _, mode := range []string{ApprovalModeTeam, ApprovalModeSolo} {
			want := tc.teamOK
			if mode == ApprovalModeSolo {
				want = tc.soloOK
			}
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				p, gh := testPolicy(), fakeHappyGH(t)
				p.ApprovalMode = mode
				tc.patch(gh)
				res := newVerifier(gh, p, dir).Verify(context.Background(), raw, emptyState())
				if res.ApprovalMode != mode || (res.Outcome == OutcomeAuthorized) != want {
					t.Fatalf("want authorized=%v, got %+v", want, res)
				}
				if !want {
					if res.Outcome != OutcomeRejected || res.ErrCode != ErrCodeManifestUnauthorized {
						t.Fatalf("expected unauthorized, got %+v", res)
					}
					if p.IsSolo() && tc.name == "tampered request" && !strings.Contains(res.Reason, "config_revision mismatch") {
						t.Fatalf("expected binding rejection, got %+v", res)
					}
					return
				}
				if !res.ApprovalVerified || !res.BindVerified || strings.HasSuffix(res.Reason, " [approval_mode=solo]") != p.IsSolo() {
					t.Fatalf("unexpected authorization evidence: %+v", res)
				}
			})
		}
	}
}

func TestVerifyRejections(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "prod-cfg-v2.yaml"), []byte("k: v"), 0o644); err != nil {
		t.Fatal(err)
	}
	expiredMut := func(m map[string]any) { m["expires_at"] = "2020-01-01T00:00:00Z" }
	cases := []struct {
		name    string
		mutate  func(m map[string]any)
		ghPatch func(gh *fakeGH)
		state   CurrentState
	}{
		{name: "expired manifest", mutate: expiredMut},
		{name: "low generation replay", mutate: func(m map[string]any) { m["generation"] = 17 },
			state: CurrentState{LastSuccessfulGeneration: 17}},
		{name: "equal generation replay", mutate: nil,
			state: CurrentState{LastSuccessfulGeneration: 18}},
		{name: "same release id different hash", mutate: func(m map[string]any) {
			m["image"] = "ghcr.io/shipmate-demo/student-app@sha256:" + strings.Repeat("9", 64)
		},
			state: CurrentState{ActiveReleaseID: "prod-129845102-1", ActiveManifestHash: "deadbeef" + strings.Repeat("0", 56)}},
		{name: "run not completed", ghPatch: func(gh *fakeGH) { gh.run.Status = "in_progress" }},
		{name: "run conclusion failure", ghPatch: func(gh *fakeGH) { gh.run.Conclusion = "failure" }},
		{name: "approval job failed", ghPatch: func(gh *fakeGH) {
			gh.jobs[1] = WorkflowJob{Name: ApprovalJobNameFixed, Status: "completed", Conclusion: "failure"}
		}},
		{name: "approval job missing", ghPatch: func(gh *fakeGH) {
			gh.jobs[1] = WorkflowJob{Name: "other-job", Status: "completed", Conclusion: "success"}
		}},
		{name: "wrong workflow", ghPatch: func(gh *fakeGH) { gh.run.WorkflowID = 99999 }},
		{name: "wrong run repo", ghPatch: func(gh *fakeGH) { gh.run.RepoID = 12345 }},
		{name: "missing workflow", ghPatch: func(gh *fakeGH) { gh.run.WorkflowID = 0 }},
		{name: "missing run repo", ghPatch: func(gh *fakeGH) { gh.run.RepoID = 0 }},
		{name: "wrong run id", ghPatch: func(gh *fakeGH) { gh.run.ID++ }},
		{name: "untrusted event", ghPatch: func(gh *fakeGH) { gh.run.Event = "pull_request" }},
		{name: "wrong branch", ghPatch: func(gh *fakeGH) { gh.run.HeadBranch = "dev" }},
		{name: "generation not bound", ghPatch: func(gh *fakeGH) { gh.run.Number++ }},
		{name: "approval job from different attempt", ghPatch: func(gh *fakeGH) { gh.jobs[1].Attempt++ }},
		{name: "attempt drift", mutate: func(m map[string]any) { m["approval_run_attempt"] = 2 }},
		{name: "run head_sha mismatch", mutate: func(m map[string]any) { m["ops_commit"] = strings.Repeat("a", 40) }},
		{name: "prod binding diverged", ghPatch: func(gh *fakeGH) {
			inner := gh.contentsFn
			gh.contentsFn = func(path, ref string) ([]byte, error) {
				raw, _ := inner(path, ref)
				var m map[string]any
				_ = json.Unmarshal(raw, &m)
				m["image"] = "ghcr.io/shipmate-demo/student-app@sha256:" + strings.Repeat("e", 64)
				return mustJSON(t, m), nil
			}
		}},
		{name: "ops commit contents unreachable", ghPatch: func(gh *fakeGH) {
			gh.contentsFn = func(path, ref string) ([]byte, error) { return nil, errFakeTransport }
		}},
		{name: "app repo id mismatch", mutate: func(m map[string]any) { m["source_repository_id"] = "42" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gh := fakeHappyGH(t)
			if tc.ghPatch != nil {
				tc.ghPatch(gh)
			}
			raw := encodeManifestWithOverrides(t, tc.mutate)
			res := newVerifier(gh, nil, dir).Verify(context.Background(), raw, tc.state)
			if res.Outcome != OutcomeRejected {
				t.Fatalf("expected rejected, got %+v", res)
			}
			if res.ErrCode != ErrCodeManifestUnauthorized {
				t.Fatalf("rejected code must be ERR_MANIFEST_UNAUTHORIZED, got %q", res.ErrCode)
			}
			if res.Reason == "" {
				t.Fatal("rejection reason must carry evidence")
			}
		})
	}
}

var errFakeTransport = &strictFakeErr{}

type strictFakeErr struct{}

func (e *strictFakeErr) Error() string { return "transport down" }

func TestVerifyAlreadyAppliedAndIsolated(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "prod-cfg-v2.yaml"), []byte("k: v"), 0o644); err != nil {
		t.Fatal(err)
	}
	raw := encodeManifestWithOverrides(t, nil)
	hash, err := CanonicalManifestHash(raw)
	if err != nil {
		t.Fatal(err)
	}

	// DEP06：同 release 同哈希 → 幂等。
	res := newVerifier(fakeHappyGH(t), nil, dir).Verify(context.Background(), raw, CurrentState{
		ActiveReleaseID: "prod-129845102-1", ActiveManifestHash: hash,
	})
	if res.Outcome != OutcomeAlreadyApplied {
		t.Fatalf("expected already_applied, got %+v", res)
	}

	// SEC10：失败隔离列表 → 跳过不重试。
	res = newVerifier(nil, nil, dir).Verify(context.Background(), raw, CurrentState{
		FailedReleaseIDs: []string{"prod-129845102-1"},
	})
	if res.Outcome != OutcomeSkippedFailed {
		t.Fatalf("expected skipped_failed_isolated, got %+v", res)
	}
	gh := newVerifier(nil, nil, dir)
	_ = gh // already-covered path
}

// ---- ManifestSource：ETag 条件请求与抖动退避 ----

func TestGitHubAssetSourceFetchWithRetryAndETag(t *testing.T) {
	manifestRaw := mustJSON(t, validManifestJSON())
	gh := &fakeGH{
		releases: []Release{{
			ID: 7, Assets: []Asset{{ID: 9, Name: "manifest.json", URL: "https://api.github.com/repos/example/ops/releases/assets/9"}},
		}},
	}
	attempts := 0
	gh.assetFn = func(url, etag string) ([]byte, string, bool, error) {
		attempts++
		if etag == "\"v1\"" {
			return nil, "\"v1\"", true, nil
		}
		if attempts < 3 {
			return nil, "", false, errFakeTransport // 前两次瞬时故障
		}
		return manifestRaw, "\"v1\"", false, nil
	}
	src := NewGitHubAssetSource(gh, 777)
	body, etag, notMod, err := src.FetchWithRetry(context.Background(), "", 3, time.Millisecond)
	if err != nil || notMod || etag != "\"v1\"" || !bytes.Equal(body, manifestRaw) {
		t.Fatalf("fetch: body=%v etag=%q notMod=%v err=%v", len(body), etag, notMod, err)
	}
	if attempts != 3 {
		t.Fatalf("expected 3 attempts (jittered retry), got %d", attempts)
	}

	// 二次轮询命中 ETag → 304 短路（零重复下载解析）。
	attempts = 0
	body, etag, notMod, err = src.FetchWithRetry(context.Background(), etag, 3, time.Millisecond)
	if err != nil || !notMod || body != nil || attempts != 1 {
		t.Fatalf("etag cond: body=%v etag=%q notMod=%v attempts=%d err=%v", body, etag, notMod, attempts, err)
	}

	// 重试耗尽 → Fail-Closed。
	attempts = 0
	gh.assetFn = func(url, etag string) ([]byte, string, bool, error) { return nil, "", false, errFakeTransport }
	if _, _, _, err := src.FetchWithRetry(context.Background(), "", 2, time.Millisecond); err == nil {
		t.Fatal("exhausted retries must surface error")
	}
}

func TestGitHubAssetSourceNoManifest(t *testing.T) {
	gh := &fakeGH{releases: []Release{{ID: 8, Assets: []Asset{{ID: 10, Name: "other.bin"}}}}}
	src := NewGitHubAssetSource(gh, 777)
	if _, _, _, err := src.Fetch(context.Background(), ""); err != ErrNoManifest {
		t.Fatalf("expected ErrNoManifest, got %v", err)
	}
}

// ---- 迁移退出码映射 ----

func TestMigrationExitCodeMapping(t *testing.T) {
	want := map[int]string{41: ErrCodeMigrationBundleMismatch, 42: ErrCodeMigrationLockBusy,
		43: ErrCodeMigrationDriftOrTamper, 44: ErrCodeMigrationSQLFailed}
	for code, errCode := range want {
		got, dict := MigrationExitCodeToErrCode(code)
		if got != errCode || !dict {
			t.Fatalf("exit %d: got %s dict=%v", code, got, dict)
		}
		if ExitCodeOf(got) != 11 {
			t.Fatalf("exit code mapping for %s must be 11", got)
		}
	}
	got, dict := MigrationExitCodeToErrCode(9)
	if got != ErrCodeMigrationFailed || dict {
		t.Fatalf("unknown exit must map to ERR_MIGRATION_FAILED, got %s", got)
	}
}

// ---- 宿主策略文件严格加载 ----

func TestLoadHostPolicyStrict(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "host-policy.json")
	sha := strings.Repeat("a", 64)
	good := `{
  "schema_version": 1,
  "app_id": "student-app",
  "environment": "production",
  "app_repo_id": "881029384",
  "ops_repo_id": "881029385",
  "release_workflow_id": "104211893",
  "image_registry_prefixes": ["ghcr.io/shipmate-demo/"],
  "allowed_config_revisions": ["prod-cfg-v1", "prod-cfg-v2"],
  "ops_scripts_sha256": {"scripts/backup-db.sh": "` + sha + `"}
}`
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(good)
	pol, err := LoadHostPolicy(path)
	if err != nil {
		t.Fatalf("valid host policy must load: %v", err)
	}
	if pol.ApprovalMode != ApprovalModeTeam || pol.AppProfile != AppProfilePostgres {
		t.Fatalf("unexpected defaults: %+v", pol)
	}
	write(strings.Replace(good, "{", `{"approval_mode":"solo","app_profile":"web-stateless",`, 1))
	solo, err := LoadHostPolicy(path)
	if err != nil || !solo.IsSolo() || !solo.IsStateless() {
		t.Fatalf("solo policy: %+v, err=%v", solo, err)
	}
	if pol.AppRepoID != 881029384 || pol.OpsRepoID != 881029385 || pol.ReleaseWorkflowID != 104211893 {
		t.Fatalf("decimal ids not parsed: %+v", pol)
	}
	if sum, ok := pol.ScriptSHA("scripts/backup-db.sh"); !ok || sum != sha {
		t.Fatalf("pinned script sha lost: %q %v", sum, ok)
	}
	if _, ok := pol.ScriptSHA("scripts/unknown.sh"); ok {
		t.Fatal("unknown script must not resolve")
	}

	for _, bad := range []struct{ name, body string }{
		{"unknown_field", strings.Replace(good, `"environment": "production",`, `"environment": "production", "extra": 1,`, 1)},
		{"duplicate_key", strings.Replace(good, `"app_id": "student-app",`, `"app_id": "student-app", "app_id": "evil",`, 1)},
		{"zero_scaffold", `{"schema_version":1,"app_id":"student-app","environment":"production","app_repo_id":"0","ops_repo_id":"0","release_workflow_id":"0","image_registry_prefixes":[],"allowed_config_revisions":[],"ops_scripts_sha256":{}}`},
		{"empty_prefixes", strings.Replace(good, `["ghcr.io/shipmate-demo/"]`, `[]`, 1)},
		{"non_production", strings.Replace(good, `"environment": "production"`, `"environment": "staging"`, 1)},
		{"non_decimal_id", strings.Replace(good, `"881029384"`, `"88e384"`, 1)},
		{"bad_script_sha", strings.Replace(good, sha, strings.Repeat("z", 64), 1)},
	} {
		write(bad.body)
		if _, err := LoadHostPolicy(path); err == nil {
			t.Fatalf("%s must be rejected", bad.name)
		}
	}
	if _, err := LoadHostPolicy(filepath.Join(dir, "absent.json")); err == nil {
		t.Fatal("missing host policy must fail closed")
	}
}
