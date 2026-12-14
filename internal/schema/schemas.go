package schema

// embeddedSchemas 内嵌全量 JSON Schema（Draft 2020-12）。
// 所有顶层与嵌套对象均声明 additionalProperties:false；仅列出该契约实际允许的字段。
// Schema 与 PRD.md §8、implementation.md 错误码字典同步演进（零漂移要求）。
var embeddedSchemas = map[string]string{
	NameManifest:        schemaManifest,
	NameCandidate:       schemaCandidate,
	NameRequestsProd:    schemaRequestsProd,
	NameJournal:         schemaJournal,
	NameDeployerState:   schemaDeployerState,
	NameHostPolicy:      schemaHostPolicy,
	NameDeployEvent:     schemaDeployEvent,
	NameMCPRepoRead:     schemaMCPRepoRead,
	NameMCPSandboxBuild: schemaMCPSandboxBuild,
	NameMCPProposalSub:  schemaMCPProposalSubmit,
	NameMCPCIRead:       schemaMCPCIRead,
}

// 通用 $defs 片段。JSON Schema 允许 $defs 携带未引用条目，仅按需引用。
const defsCommon = `"$defs": {
    "schema_version": { "const": 1 },
    "app_id": { "type": "string", "pattern": "^[a-z][a-z0-9-]{0,62}$" },
    "environment": { "const": "production" },
    "release_id": { "type": "string", "pattern": "^[a-z0-9][a-z0-9._-]{0,127}$" },
    "config_revision": { "type": "string", "pattern": "^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$" },
    "uint_id": { "type": "string", "pattern": "^[0-9]{1,19}$" },
    "sha1_hex": { "type": "string", "pattern": "^[0-9a-f]{40}$" },
    "sha256_hex": { "type": "string", "pattern": "^[0-9a-f]{64}$" },
    "migration_mode": { "enum": ["none", "expand"] },
    "platform": { "type": "string", "pattern": "^linux/[a-z][a-z0-9]*$" },
    "image_digest_ref": {
      "type": "string",
      "pattern": "^[a-z0-9]+(?:\\.[a-z0-9]+(?:-[a-z0-9]+)*)*(?::[0-9]{1,5})?(?:/[a-z0-9]+(?:[._-][a-z0-9]+)*)*@sha256:[0-9a-f]{64}$"
    },
    "utc_timestamp": { "type": "string", "format": "date-time", "pattern": "Z$" },
    "rel_path": {
      "type": "string",
      "minLength": 1,
      "maxLength": 512,
      "allOf": [
        { "pattern": "^[A-Za-z0-9._-]+(?:/[A-Za-z0-9._-]+)*/?$" },
        { "not": { "pattern": "(^|/)(\\.\\.?)(/|$)" } }
      ]
    }
  },`

// expandMigrationThen 强制 expand 模式必须给出 ≥1 的目标迁移版本。
const expandMigrationThen = `,
  "if": {
    "properties": { "migration_mode": { "const": "expand" } },
    "required": ["migration_mode"]
  },
  "then": {
    "properties": { "migration_target_version": { "type": "integer", "minimum": 1 } },
    "required": ["migration_target_version"]
  }`

// schemaManifest 获批发布清单 manifest.json（PRD §8.1）：migration_mode 仅
// none|expand；镜像引用必须为精确 @sha256:64 位小写摘要；环境固定 production；
// 严禁携带 command、volumes、secret_path、sql_url 或内联 Compose 文本。
const schemaManifest = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "$id": "https://schemas.shipmate.dev/v1/manifest.json",
  "title": "Approved release manifest (manifest.json)",
  "type": "object",
   ` + defsCommon + `
  "additionalProperties": false,
  "required": [
    "schema_version", "app_id", "environment", "release_id", "generation",
    "source_repository_id", "source_sha", "build_run_id", "image", "platform",
    "config_revision", "migration_mode", "migration_target_version",
    "migrations_sha256", "ops_commit", "approval_run_id", "approval_run_attempt",
    "expires_at"
  ],
  "properties": {
    "schema_version": { "$ref": "#/$defs/schema_version" },
    "app_id": { "$ref": "#/$defs/app_id" },
    "environment": { "$ref": "#/$defs/environment" },
    "release_id": { "$ref": "#/$defs/release_id" },
    "generation": { "type": "integer", "minimum": 1 },
    "source_repository_id": { "$ref": "#/$defs/uint_id" },
    "source_sha": { "$ref": "#/$defs/sha1_hex" },
    "build_run_id": { "$ref": "#/$defs/uint_id" },
    "image": { "$ref": "#/$defs/image_digest_ref" },
    "platform": { "$ref": "#/$defs/platform" },
    "config_revision": { "$ref": "#/$defs/config_revision" },
    "migration_mode": { "$ref": "#/$defs/migration_mode" },
    "migration_target_version": { "type": "integer", "minimum": 0 },
    "migrations_sha256": { "$ref": "#/$defs/sha256_hex" },
    "ops_commit": { "$ref": "#/$defs/sha1_hex" },
    "approval_run_id": { "$ref": "#/$defs/uint_id" },
    "approval_run_attempt": { "type": "integer", "minimum": 1 },
    "expires_at": { "$ref": "#/$defs/utc_timestamp" }
  }` + expandMigrationThen + `
}`

// schemaCandidate 上游构建候选 candidate.json（PRD §8.2，image-publish Job 产出）。
const schemaCandidate = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "$id": "https://schemas.shipmate.dev/v1/candidate.json",
  "title": "Upstream build candidate (candidate.json)",
  "type": "object",
   ` + defsCommon + `
  "additionalProperties": false,
  "required": [
    "schema_version", "app_id", "source_repository_id", "source_sha",
    "build_run_id", "image", "platform", "migrations_sha256",
    "highest_migration_version"
  ],
  "properties": {
    "schema_version": { "$ref": "#/$defs/schema_version" },
    "app_id": { "$ref": "#/$defs/app_id" },
    "source_repository_id": { "$ref": "#/$defs/uint_id" },
    "source_sha": { "$ref": "#/$defs/sha1_hex" },
    "build_run_id": { "$ref": "#/$defs/uint_id" },
    "image": { "$ref": "#/$defs/image_digest_ref" },
    "platform": { "$ref": "#/$defs/platform" },
    "migrations_sha256": { "$ref": "#/$defs/sha256_hex" },
    "highest_migration_version": { "type": "integer", "minimum": 0 }
  }
}`

// schemaRequestsProd 发布请求 requests/prod.json（PRD §8.2，人类维护者提交）。
const schemaRequestsProd = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "$id": "https://schemas.shipmate.dev/v1/requests.prod.json",
  "title": "Production release request (requests/prod.json)",
  "type": "object",
   ` + defsCommon + `
  "additionalProperties": false,
  "required": [
    "schema_version", "app_id", "source_sha", "build_run_id", "image",
    "config_revision", "migration_mode", "migration_target_version",
    "migrations_sha256"
  ],
  "properties": {
    "schema_version": { "$ref": "#/$defs/schema_version" },
    "app_id": { "$ref": "#/$defs/app_id" },
    "source_sha": { "$ref": "#/$defs/sha1_hex" },
    "build_run_id": { "$ref": "#/$defs/uint_id" },
    "image": { "$ref": "#/$defs/image_digest_ref" },
    "config_revision": { "$ref": "#/$defs/config_revision" },
    "migration_mode": { "$ref": "#/$defs/migration_mode" },
    "migration_target_version": { "type": "integer", "minimum": 0 },
    "migrations_sha256": { "$ref": "#/$defs/sha256_hex" }
  }` + expandMigrationThen + `
}`

// schemaJournal Deployer 预写日志 journal.json（PRD §8.3 WAL 崩溃恢复契约）。
// phase 八阶段、双槽位枚举与切换互斥由 internal/statemachine 维护。
const schemaJournal = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "$id": "https://schemas.shipmate.dev/v1/journal.json",
  "title": "Deployer WAL journal (journal.json)",
  "type": "object",
   ` + defsCommon + `
  "additionalProperties": false,
  "required": [
    "schema_version", "in_progress", "release_id", "generation", "manifest_hash",
    "phase", "previous_slot", "target_slot", "target_image", "migration_mode",
    "migration_completed", "updated_at"
  ],
  "properties": {
    "schema_version": { "$ref": "#/$defs/schema_version" },
    "in_progress": { "type": "boolean" },
    "release_id": { "$ref": "#/$defs/release_id" },
    "generation": { "type": "integer", "minimum": 1 },
    "manifest_hash": { "$ref": "#/$defs/sha256_hex" },
    "phase": { "enum": [
      "Validated", "Prepared", "Migrating", "CandidateReady",
      "Switching", "Switched", "RollingBack", "Committed"
    ] },
    "previous_slot": { "enum": ["", "blue", "green"] },
    "target_slot": { "enum": ["blue", "green"] },
    "target_image": { "$ref": "#/$defs/image_digest_ref" },
    "target_source_sha": { "type": "string", "pattern": "^([0-9a-f]{40})?$" },
    "migration_mode": { "$ref": "#/$defs/migration_mode" },
    "migration_target_version": { "type": "integer", "minimum": 0 },
    "migration_completed": { "type": "boolean" },
    "migration_exit_code": { "enum": [0, 41, 42, 43, 44] },
    "updated_at": { "$ref": "#/$defs/utc_timestamp" }
  }
}`

// schemaDeployerState Deployer 状态 state.json：active/previous 双版本记账、
// 单调 generation、失败隔离列表与人工冻结标志。首版部署无 previous 槽位，
// 因此 active_slot/previous_slot 允许空串。
const schemaDeployerState = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "$id": "https://schemas.shipmate.dev/v1/deployer-state.json",
  "title": "Deployer state (state.json)",
  "type": "object",
   ` + defsCommon + `
  "additionalProperties": false,
  "required": [
    "schema_version", "last_successful_generation", "failed_release_ids",
    "manual_required", "updated_at"
  ],
  "properties": {
    "schema_version": { "$ref": "#/$defs/schema_version" },
    "active_slot": { "enum": ["", "blue", "green"] },
    "active_release_id": {
      "anyOf": [
        { "$ref": "#/$defs/release_id" },
        { "const": "" }
      ]
    },
    "active_manifest_hash": {
      "anyOf": [
        { "$ref": "#/$defs/sha256_hex" },
        { "const": "" }
      ]
    },
    "active_image": {
      "anyOf": [
        { "$ref": "#/$defs/image_digest_ref" },
        { "const": "" }
      ]
    },
    "active_source_sha": { "type": "string", "pattern": "^([0-9a-f]{40})?$" },
    "active_generation": { "type": "integer", "minimum": 0 },
    "previous_slot": { "enum": ["", "blue", "green"] },
    "previous_release_id": {
      "anyOf": [
        { "$ref": "#/$defs/release_id" },
        { "const": "" }
      ]
    },
    "previous_manifest_hash": {
      "anyOf": [
        { "$ref": "#/$defs/sha256_hex" },
        { "const": "" }
      ]
    },
    "previous_image": {
      "anyOf": [
        { "$ref": "#/$defs/image_digest_ref" },
        { "const": "" }
      ]
    },
    "previous_source_sha": { "type": "string", "pattern": "^([0-9a-f]{40})?$" },
    "previous_generation": { "type": "integer", "minimum": 0 },
    "applied_schema_version": { "type": "integer", "minimum": 0 },
    "last_successful_generation": { "type": "integer", "minimum": 0 },
    "last_etag": { "type": "string" },
    "last_polled_release_id": { "type": "string" },
    "failed_release_ids": {
      "type": "array",
      "maxItems": 256,
      "items": { "$ref": "#/$defs/release_id" }
    },
    "manual_required": { "type": "boolean" },
    "manual_required_reason": { "type": "string" },
    "updated_at": { "$ref": "#/$defs/utc_timestamp" }
  }
}`

// schemaHostPolicy 宿主固定发布策略 host-policy.json（student-ops/policies/host-policy.json，
// 安装至 /etc/student-app/host-policy.json 只读）。bootstrap.sh 写入的零值脚手架
// 能通过结构校验但会被 releaseauth 的语义检查（repo_id > 0、前缀/修订清单非空）拒绝。
const schemaHostPolicy = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "$id": "https://schemas.shipmate.dev/v1/host-policy.json",
  "title": "Host release policy (host-policy.json)",
  "type": "object",
   ` + defsCommon + `
  "additionalProperties": false,
  "required": [
    "schema_version", "app_id", "environment", "app_repo_id", "ops_repo_id",
    "release_workflow_id", "image_registry_prefixes", "allowed_config_revisions",
    "ops_scripts_sha256"
  ],
  "properties": {
    "schema_version": { "$ref": "#/$defs/schema_version" },
    "app_id": { "$ref": "#/$defs/app_id" },
    "environment": { "$ref": "#/$defs/environment" },
    "app_repo_id": { "$ref": "#/$defs/uint_id" },
    "ops_repo_id": { "$ref": "#/$defs/uint_id" },
    "release_workflow_id": { "$ref": "#/$defs/uint_id" },
    "approval_mode": { "enum": ["team", "solo"] },
    "app_profile": { "enum": ["postgres-app", "web-stateless"] },
    "image_registry_prefixes": {
      "type": "array",
      "items": { "type": "string", "minLength": 4 }
    },
    "allowed_config_revisions": {
      "type": "array",
      "items": { "$ref": "#/$defs/config_revision" }
    },
    "ops_scripts_sha256": {
      "type": "object",
      "maxProperties": 32,
      "propertyNames": { "$ref": "#/$defs/rel_path" },
      "additionalProperties": { "$ref": "#/$defs/sha256_hex" }
    }
  }
}`

// schemaDeployEvent deploy-events.jsonl 单行事件（PRD §8.4）。
// success 事件 err_code 必为空；failure 事件 err_code 必非空。
const schemaDeployEvent = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "$id": "https://schemas.shipmate.dev/v1/deploy-event.json",
  "title": "Deploy event line (deploy-events.jsonl)",
  "type": "object",
   ` + defsCommon + `
  "additionalProperties": false,
  "required": [
    "timestamp", "release_id", "step", "status", "duration_ms", "err_code", "message"
  ],
  "properties": {
    "timestamp": { "$ref": "#/$defs/utc_timestamp" },
    "release_id": { "$ref": "#/$defs/release_id" },
    "step": { "type": "string", "pattern": "^[a-z][a-z0-9_]{0,63}$" },
    "status": { "enum": ["success", "failure"] },
    "duration_ms": { "type": "integer", "minimum": 0 },
    "err_code": { "type": "string", "pattern": "^[A-Za-z0-9_]{0,64}$" },
    "message": { "type": "string", "maxLength": 1024 }
  },
  "if": {
    "properties": { "status": { "const": "success" } },
    "required": ["status"]
  },
  "then": {
    "properties": { "err_code": { "const": "" } },
    "required": ["err_code"]
  },
  "else": {
    "properties": { "err_code": { "pattern": "^[A-Za-z0-9_]{1,64}$" } },
    "required": ["err_code"]
  }
}`

// schemaMCPRepoRead 只读指定路径或预演受管工作区，禁止同时传入两种参数。
const schemaMCPRepoRead = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "$id": "https://schemas.shipmate.dev/v1/mcp.repo.read.json",
  "title": "MCP action repo.read input",
  "type": "object",
   ` + defsCommon + `
  "additionalProperties": false,
  "oneOf": [{"required":["paths"]},{"required":["workspace_diff"]}],
  "properties": {
    "workspace_diff": {"type":"string","maxLength":1048576},
    "paths": {
      "type": "array",
      "minItems": 1,
      "maxItems": 128,
      "items": { "$ref": "#/$defs/rel_path" }
    }
  }
}`

// schemaMCPSandboxBuild MCP 动作 sandbox.build 入参：
// snapshot_id 必须为当前会话已冻结登记（归属校验在 Broker 服务端完成）。
const schemaMCPSandboxBuild = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "$id": "https://schemas.shipmate.dev/v1/mcp.sandbox.build.json",
  "title": "MCP action sandbox.build input",
  "type": "object",
   ` + defsCommon + `
  "additionalProperties": false,
  "required": ["snapshot_id", "preset", "idempotency_key"],
  "properties": {
    "snapshot_id": { "$ref": "#/$defs/sha256_hex" },
    "preset": { "type": "string", "pattern": "^[a-z0-9][a-z0-9._-]{0,63}$" },
    "idempotency_key": { "type": "string", "pattern": "^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$" }
  }
}`

// schemaMCPProposalSubmit MCP 动作 proposal.submit 入参：纯文本 Unified Diff；
// 受保护路径、迁移追加性与 mode 位硬约束由 internal/policy + internal/gitops
// 在写任一远端 Git 对象前全量拦截。
const schemaMCPProposalSubmit = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "$id": "https://schemas.shipmate.dev/v1/mcp.proposal.submit.json",
  "title": "MCP action proposal.submit input",
  "type": "object",
   ` + defsCommon + `
  "additionalProperties": false,
  "required": ["base_sha", "expected_head_sha", "title", "body", "unified_diff"],
  "properties": {
    "base_sha": { "$ref": "#/$defs/sha1_hex" },
    "expected_head_sha": { "$ref": "#/$defs/sha1_hex" },
    "title": { "type": "string", "minLength": 1, "maxLength": 255 },
    "body": { "type": "string", "maxLength": 65536 },
    "unified_diff": { "type": "string", "maxLength": 1048576 }
  }
}`

// schemaMCPCIRead MCP 动作 ci.read 入参：run_id 缺省读取当前受管 PR 最新流水线。
const schemaMCPCIRead = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "$id": "https://schemas.shipmate.dev/v1/mcp.ci.read.json",
  "title": "MCP action ci.read input",
  "type": "object",
   ` + defsCommon + `
  "additionalProperties": false,
  "properties": {
    "run_id": { "$ref": "#/$defs/uint_id" }
  }
}`
