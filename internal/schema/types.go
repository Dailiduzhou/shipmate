package schema

// 本文件定义各 JSON 契约文件对应的强类型结构。字段名与 JSON 键一一对应
// （snake_case），与内嵌 Schema 同步演进；DecodeStrict 完成严格校验后，
// 调用方直接使用结构体，禁止在内部链路重复校验。

// Manifest 是获批发布清单 manifest.json（PRD §8.1）。
type Manifest struct {
	SchemaVersion          int    `json:"schema_version"`
	AppID                  string `json:"app_id"`
	Environment            string `json:"environment"`
	ReleaseID              string `json:"release_id"`
	Generation             int64  `json:"generation"`
	SourceRepositoryID     string `json:"source_repository_id"`
	SourceSha              string `json:"source_sha"`
	BuildRunID             string `json:"build_run_id"`
	Image                  string `json:"image"`
	Platform               string `json:"platform"`
	ConfigRevision         string `json:"config_revision"`
	MigrationMode          string `json:"migration_mode"`
	MigrationTargetVersion int64  `json:"migration_target_version"`
	MigrationsSha256       string `json:"migrations_sha256"`
	OpsCommit              string `json:"ops_commit"`
	ApprovalRunID          string `json:"approval_run_id"`
	ApprovalRunAttempt     int64  `json:"approval_run_attempt"`
	ExpiresAt              string `json:"expires_at"`
}

// Candidate 是上游构建候选 candidate.json（PRD §8.2）。
type Candidate struct {
	SchemaVersion           int    `json:"schema_version"`
	AppID                   string `json:"app_id"`
	SourceRepositoryID      string `json:"source_repository_id"`
	SourceSha               string `json:"source_sha"`
	BuildRunID              string `json:"build_run_id"`
	Image                   string `json:"image"`
	Platform                string `json:"platform"`
	MigrationsSha256        string `json:"migrations_sha256"`
	HighestMigrationVersion int64  `json:"highest_migration_version"`
}

// ProdRequest 是发布请求 requests/prod.json（PRD §8.2）。
type ProdRequest struct {
	SchemaVersion          int    `json:"schema_version"`
	AppID                  string `json:"app_id"`
	SourceSha              string `json:"source_sha"`
	BuildRunID             string `json:"build_run_id"`
	Image                  string `json:"image"`
	ConfigRevision         string `json:"config_revision"`
	MigrationMode          string `json:"migration_mode"`
	MigrationTargetVersion int64  `json:"migration_target_version"`
	MigrationsSha256       string `json:"migrations_sha256"`
}

// Journal 是 Deployer 预写日志 journal.json（PRD §8.3）。
// Phase 取值见下方 Phase* 常量；槽位取值 blue / green。
const (
	PhaseValidated      = "Validated"
	PhasePrepared       = "Prepared"
	PhaseMigrating      = "Migrating"
	PhaseCandidateReady = "CandidateReady"
	PhaseSwitching      = "Switching"
	PhaseSwitched       = "Switched"
	PhaseRollingBack    = "RollingBack"
	PhaseCommitted      = "Committed"

	SlotBlue  = "blue"
	SlotGreen = "green"
)

type Journal struct {
	SchemaVersion          int    `json:"schema_version"`
	InProgress             bool   `json:"in_progress"`
	ReleaseID              string `json:"release_id"`
	Generation             int64  `json:"generation"`
	ManifestHash           string `json:"manifest_hash"`
	Phase                  string `json:"phase"`         // PhaseValidated..PhaseCommitted
	PreviousSlot           string `json:"previous_slot"` // blue|green
	TargetSlot             string `json:"target_slot"`   // blue|green
	TargetImage            string `json:"target_image"`
	TargetSourceSHA        string `json:"target_source_sha"` // Switching 收敛时与 /version 比对的源提交
	MigrationMode          string `json:"migration_mode"`    // none|expand
	MigrationTargetVersion int    `json:"migration_target_version"`
	MigrationCompleted     bool   `json:"migration_completed"`
	MigrationExitCode      int    `json:"migration_exit_code"` // 0 或 student-app migrate 的 41–44
	UpdatedAt              string `json:"updated_at"`
}

// DeployerState 是 Deployer 状态 state.json（active/previous 双版本记账、
// 单调 generation、失败隔离列表与人工冻结标志）。
// 首版部署无 previous 槽位，因此槽位字段允许空串。
type DeployerState struct {
	SchemaVersion            int      `json:"schema_version"`
	ActiveSlot               string   `json:"active_slot"`
	ActiveReleaseID          string   `json:"active_release_id"`
	ActiveManifestHash       string   `json:"active_manifest_hash"`
	ActiveImage              string   `json:"active_image"`
	ActiveSourceSHA          string   `json:"active_source_sha"`
	ActiveGeneration         int64    `json:"active_generation"`
	PreviousSlot             string   `json:"previous_slot"`
	PreviousReleaseID        string   `json:"previous_release_id"`
	PreviousManifestHash     string   `json:"previous_manifest_hash"`
	PreviousImage            string   `json:"previous_image"`
	PreviousSourceSHA        string   `json:"previous_source_sha"`
	PreviousGeneration       int64    `json:"previous_generation"`
	AppliedSchemaVersion     int      `json:"applied_schema_version"`
	LastSuccessfulGeneration int64    `json:"last_successful_generation"`
	LastETag                 string   `json:"last_etag"`
	LastPolledReleaseID      string   `json:"last_polled_release_id"`
	FailedReleaseIDs         []string `json:"failed_release_ids"`
	ManualRequired           bool     `json:"manual_required"`
	ManualRequiredReason     string   `json:"manual_required_reason"`
	UpdatedAt                string   `json:"updated_at"`
}

// MCPRepoReadInput 是 repo.read 工具入参（服务端固定仓库与 base_sha）。
type MCPRepoReadInput struct {
	Paths         []string `json:"paths,omitempty"`
	WorkspaceDiff *string  `json:"workspace_diff,omitempty"`
}

// MCPSandboxBuildInput 是 sandbox.build 工具入参。
type MCPSandboxBuildInput struct {
	SnapshotID     string `json:"snapshot_id"`
	Preset         string `json:"preset"`
	IdempotencyKey string `json:"idempotency_key"`
}

// MCPProposalSubmitInput 是 proposal.submit 工具入参。
type MCPProposalSubmitInput struct {
	BaseSha         string `json:"base_sha"`
	ExpectedHeadSha string `json:"expected_head_sha"`
	Title           string `json:"title"`
	Body            string `json:"body"`
	UnifiedDiff     string `json:"unified_diff"`
}

// MCPCIReadInput 是 ci.read 工具入参；RunID 为空表示读取最新。
type MCPCIReadInput struct {
	RunID string `json:"run_id"`
}
