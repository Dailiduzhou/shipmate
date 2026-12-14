package releaseauth

import (
	"context"
	"strconv"
	"time"
)

// CurrentState 为核验所需的本地状态投影（由 statemachine.State 映射生成）。
type CurrentState struct {
	ActiveReleaseID          string
	ActiveManifestHash       string
	ActiveGeneration         int64
	FailedReleaseIDs         []string
	LastSuccessfulGeneration int64
}

// Outcome 为一次核验的判定结论。
type Outcome string

const (
	// OutcomeAuthorized：五项核验全部通过，进入部署事务。
	OutcomeAuthorized Outcome = "authorized"
	// OutcomeAlreadyApplied：release_id 已生效且 manifest_hash 一致，幂等占位（DEP06）。
	OutcomeAlreadyApplied Outcome = "already_applied"
	// OutcomeSkippedFailed：release_id 在 failed_release_ids 隔离列表，本轮跳过（SEC10）。
	OutcomeSkippedFailed Outcome = "skipped_failed_isolated"
	// OutcomeRejected：任一核验不符（SEC09/SEC10），错误码 ERR_MANIFEST_UNAUTHORIZED。
	OutcomeRejected Outcome = "rejected"
)

// VerifyResult 为核验结论载荷。
type VerifyResult struct {
	Outcome      Outcome
	ApprovalMode string
	Manifest     *Manifest
	ManifestHash string
	Reason       string // 判定依据（事件流 message）
	ErrCode      string // OutcomeRejected 时的错误码
	// ApprovalVerified/BindVerified 供事件与测试观测审批链/绑定核验确实执行。
	ApprovalVerified bool
	BindVerified     bool
}

// Verifier 聚合宿主策略、GitHub 只读客户端与本地核验时钟。
type Verifier struct {
	Policy    *HostPolicy
	GH        GHClient
	ConfigDir string // /etc/student-app/config
	Now       func() time.Time
}

// NewVerifier 构造核验器；now 为 nil 时取标准时钟。
func NewVerifier(policy *HostPolicy, gh GHClient, configDir string, now func() time.Time) *Verifier {
	if now == nil {
		now = time.Now
	}
	return &Verifier{Policy: policy, GH: gh, ConfigDir: configDir, Now: now}
}

func (v *Verifier) now() time.Time { return v.Now() }

// Verify 对原始 manifest 字执行 §二 全链五项核验。
// 返回的 VerifyResult.Outcome 语义见常量；基础设施级故障（如 GitHub 拒绝应答）
// 同样归为 OutcomeRejected（Fail-Closed：无法核验即拒绝部署），Reason 会标注证据。
func (v *Verifier) Verify(ctx context.Context, raw []byte, cur CurrentState) *VerifyResult {
	res := &VerifyResult{
		Outcome: OutcomeRejected, ErrCode: ErrCodeManifestUnauthorized,
		ApprovalMode: v.Policy.EffectiveApprovalMode(),
	}

	// 第 0 步：严格 Schema 解码 + 规范化哈希锁定。
	manifest, err := StrictDecodeManifest(raw)
	if err != nil {
		res.Reason = "manifest strict decode failed: " + err.Error()
		return res
	}
	res.Manifest = manifest
	hash, err := CanonicalManifestHash(raw)
	if err != nil {
		res.Reason = "manifest hash failed: " + err.Error()
		return res
	}
	res.ManifestHash = hash

	// 第 1+2 步：宿主策略静态匹配 + 严格 Schema 与时效。
	if err := v.Policy.CheckPolicyStatic(manifest, v.ConfigDir); err != nil {
		if IsVerifyError(err) {
			res.Reason = "host policy mismatch: " + err.(*VerifyError).Reason
			return res
		}
		res.Reason = "host policy check error: " + err.Error()
		return res
	}
	if manifest.SourceRepositoryID != i64toa(v.Policy.AppRepoID) {
		res.Reason = "source_repository_id " + manifest.SourceRepositoryID +
			" != host-fixed app_repo_id " + i64toa(v.Policy.AppRepoID)
		return res
	}
	expiry, err := manifest.ExpiryTime()
	if err != nil {
		res.Reason = "manifest expires_at invalid: " + err.Error()
		return res
	}
	if !v.now().Before(expiry) {
		res.Reason = "manifest expired at " + manifest.ExpiresAt + " (now " + v.now().UTC().Format(time.RFC3339) + ")"
		return res
	}

	// 第 5 步（先做防重放：避免对已命中隔离/幂等的清单做任何网络核验）。
	if containsID(cur.FailedReleaseIDs, manifest.ReleaseID) {
		res.Outcome = OutcomeSkippedFailed
		res.ErrCode = ""
		res.Reason = "release_id " + manifest.ReleaseID + " is isolated in failed_release_ids, skip retry"
		return res
	}
	if cur.ActiveReleaseID != "" && manifest.ReleaseID == cur.ActiveReleaseID {
		if cur.ActiveManifestHash != hash {
			res.Reason = "replayed release_id " + manifest.ReleaseID +
				" with divergent manifest_hash (state=" + cur.ActiveManifestHash + " new=" + hash + ")"
			return res
		}
		res.Outcome = OutcomeAlreadyApplied
		res.ErrCode = ""
		res.Reason = "release_id " + manifest.ReleaseID + " already applied with identical manifest_hash"
		return res
	}
	if manifest.Generation <= cur.LastSuccessfulGeneration {
		res.Reason = "generation replay rejected: new " + i64toa(manifest.Generation) +
			" <= last_successful_generation " + i64toa(cur.LastSuccessfulGeneration)
		return res
	}

	// 第 3 步：审批链真实性（GitHub API 反查 Workflow Run + approve-production Job）。
	if _, err := v.verifyApprovalChain(ctx, manifest); err != nil {
		if IsVerifyError(err) {
			res.Reason = err.(*VerifyError).Reason
			return res
		}
		res.Reason = "approval verification unavailable: " + err.Error()
		return res
	}
	res.ApprovalVerified = true

	// 第 4 步：不可变提交绑定（按 ops_commit 拉取 requests/prod.json 逐字段比对）。
	if err := v.verifyOpsCommitBinding(ctx, manifest); err != nil {
		if IsVerifyError(err) {
			res.Reason = err.(*VerifyError).Reason
			return res
		}
		res.Reason = "ops_commit binding unavailable: " + err.Error()
		return res
	}
	res.BindVerified = true

	res.Outcome = OutcomeAuthorized
	res.ErrCode = ""
	res.Reason = "verified ops run " + manifest.ApprovalRunID +
		" (attempt " + i64toa(int64(manifest.ApprovalRunAttempt)) + ")" +
		" and immutable commit " + manifest.OpsCommit[:10]
	if v.Policy.IsSolo() {
		res.Reason += " [approval_mode=solo]"
	}
	return res
}

// verifyApprovalChain 校验 approval_run_id 对应 Workflow Run：
//  1. 归属固定的 ops 仓库与固定 release workflow ID；
//  2. status == completed 且 conclusion == success；
//  3. run attempt 与 manifest 记录一致（防挂起/重跑后的漂移）；
//  4. 触发提交 == ops_commit（Run 与清单同源）；
//  5. 按宿主审批模式核对本次 attempt 的 Jobs。
func (v *Verifier) verifyApprovalChain(ctx context.Context, m *Manifest) (WorkflowRun, error) {
	runID, err := strconv.ParseInt(m.ApprovalRunID, 10, 64)
	if err != nil || runID <= 0 {
		return WorkflowRun{}, NewVerifyError("approval_run_id " + m.ApprovalRunID + " is not a valid run id")
	}
	owner, repo, err := v.GH.RepositoryRef(ctx, v.Policy.OpsRepoID)
	if err != nil {
		return WorkflowRun{}, NewVerifyError("ops repository " + i64toa(v.Policy.OpsRepoID) + " unresolvable: " + err.Error())
	}
	run, err := v.GH.GetWorkflowRun(ctx, owner, repo, runID)
	if err != nil {
		return WorkflowRun{}, NewVerifyError("approval run " + m.ApprovalRunID + " not found: " + err.Error())
	}
	if run.ID != runID || run.Event != "push" || run.HeadBranch != "main" || run.Number != m.Generation {
		return WorkflowRun{}, NewVerifyError("approval run ID, main push, or generation did not match")
	}
	if run.RepoID != v.Policy.OpsRepoID {
		return WorkflowRun{}, NewVerifyError("approval run " + m.ApprovalRunID + " belongs to repository " + i64toa(run.RepoID) +
			", expected ops repo " + i64toa(v.Policy.OpsRepoID))
	}
	if run.WorkflowID != v.Policy.ReleaseWorkflowID {
		return WorkflowRun{}, NewVerifyError("approval run triggered workflow " + i64toa(run.WorkflowID) +
			", expected host-fixed release_workflow_id " + i64toa(v.Policy.ReleaseWorkflowID))
	}
	if run.Status != "completed" || run.Conclusion != "success" {
		return WorkflowRun{}, NewVerifyError("approval run " + m.ApprovalRunID + " is " + run.Status + "/" + run.Conclusion +
			", expected completed/success")
	}
	if run.Attempt != m.ApprovalRunAttempt {
		return WorkflowRun{}, NewVerifyError("approval run attempt is " + i64toa(run.Attempt) +
			", manifest claims " + i64toa(m.ApprovalRunAttempt))
	}
	if run.HeadSHA != m.OpsCommit {
		return WorkflowRun{}, NewVerifyError("approval run head_sha " + run.HeadSHA + " != manifest ops_commit " + m.OpsCommit)
	}

	jobs, err := v.GH.ListWorkflowJobs(ctx, owner, repo, runID, m.ApprovalRunAttempt)
	if err != nil {
		return WorkflowRun{}, NewVerifyError("approval jobs listing failed: " + err.Error())
	}
	solo := v.Policy.IsSolo()
	found, hasSuccess := false, false
	for _, job := range jobs {
		completed := job.Attempt == m.ApprovalRunAttempt && job.Status == "completed"
		success := completed && job.Conclusion == "success"
		if job.Name != ApprovalJobNameFixed {
			hasSuccess = hasSuccess || success
			continue
		}
		found = true
		if success || (solo && completed && job.Conclusion == "skipped") {
			continue
		}
		expected := "completed/success"
		if solo {
			expected += " or completed/skipped in the release attempt"
		}
		return WorkflowRun{}, NewVerifyError("approval job " + ApprovalJobNameFixed + " is " +
			job.Status + "/" + job.Conclusion + ", expected " + expected)
	}
	if !found && !solo {
		return WorkflowRun{}, NewVerifyError("approval job " + ApprovalJobNameFixed + " missing from run " + m.ApprovalRunID)
	}
	if !found && !hasSuccess {
		return WorkflowRun{}, NewVerifyError("solo release attempt has no completed/success job")
	}
	return run, nil
}

// verifyOpsCommitBinding 按 ops_commit 拉取 requests/prod.json 做逐字段绑定。
func (v *Verifier) verifyOpsCommitBinding(ctx context.Context, m *Manifest) error {
	owner, repo, err := v.GH.RepositoryRef(ctx, v.Policy.OpsRepoID)
	if err != nil {
		return NewVerifyError("ops repository unresolvable: " + err.Error())
	}
	raw, err := v.GH.DownloadContents(ctx, owner, repo, "requests/prod.json", m.OpsCommit, maxProdRecordBytes)
	if err != nil {
		return NewVerifyError("fetch requests/prod.json@" + m.OpsCommit + " failed: " + err.Error())
	}
	rec, err := StrictDecodeProdRecord(raw)
	if err != nil {
		return NewVerifyError("prod.json strict decode failed: " + err.Error())
	}
	if ok, diff := ProdBindsMatch(rec, m); !ok {
		return NewVerifyError("immutable ops_commit binding diverged: " + diff)
	}
	return nil
}

func containsID(ids []string, id string) bool {
	for _, item := range ids {
		if item == id {
			return true
		}
	}
	return false
}

// i64toa 统一数字字面量输出。
func i64toa(i int64) string { return strconv.FormatInt(i, 10) }
