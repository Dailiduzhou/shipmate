package releaseauth

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Dailiduzhou/shipmate/internal/schema"
)

const (
	ApprovalModeTeam       = "team"
	ApprovalModeSolo       = "solo"
	AppProfilePostgres     = "postgres-app"
	AppProfileWebStateless = "web-stateless"
)

// HostPolicy 为宿主固定发布策略（student-ops/policies/host-policy.json，
// 由基础设施管理员安装至 /etc/student-app/host-policy.json，只读）。
// JSON 内所有数字 ID 以十进制字符串承载（对齐 internal/schema 的 uint_id 契约）。
type HostPolicy struct {
	SchemaVersion          int               `json:"schema_version"`
	AppID                  string            `json:"app_id"`
	Environment            string            `json:"environment"`
	ApprovalMode           string            `json:"approval_mode,omitempty"`
	AppProfile             string            `json:"app_profile,omitempty"`
	OpsRepoID              int64             `json:"-"`
	AppRepoID              int64             `json:"-"`
	ReleaseWorkflowID      int64             `json:"-"`
	ImageRegistryPrefixes  []string          `json:"image_registry_prefixes"`
	AllowedConfigRevisions []string          `json:"allowed_config_revisions"`
	OpsScriptsSHA256       map[string]string `json:"ops_scripts_sha256"`
}

// hostPolicyJSON 是 host-policy.json 的线格式（ID 为十进制字符串）。
type hostPolicyJSON struct {
	SchemaVersion          int               `json:"schema_version"`
	AppID                  string            `json:"app_id"`
	Environment            string            `json:"environment"`
	ApprovalMode           string            `json:"approval_mode,omitempty"`
	AppProfile             string            `json:"app_profile,omitempty"`
	AppRepoID              string            `json:"app_repo_id"`
	OpsRepoID              string            `json:"ops_repo_id"`
	ReleaseWorkflowID      string            `json:"release_workflow_id"`
	ImageRegistryPrefixes  []string          `json:"image_registry_prefixes"`
	AllowedConfigRevisions []string          `json:"allowed_config_revisions"`
	OpsScriptsSHA256       map[string]string `json:"ops_scripts_sha256"`
}

// HostPolicyMaxBytes 限制 host-policy.json 体积（宿主只读小文件）。
const HostPolicyMaxBytes int64 = 64 * 1024

// ApprovalJobNameFixed is the production approval job declared by student-ops.
const ApprovalJobNameFixed = "approve-production"

// LoadHostPolicy 严格解码宿主策略文件（重复键/未知字段/体积上限均拒绝）。
// 结构合法但语义为 bootstrap 零值脚手架时返回错误：未固化策略一律 Fail-Closed。
func LoadHostPolicy(path string) (*HostPolicy, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, NewVerifyError("host policy unreadable: " + err.Error())
	}
	wire, err := schema.DecodeStrict[hostPolicyJSON](bytes.NewReader(raw), HostPolicyMaxBytes, schema.NameHostPolicy)
	if err != nil {
		return nil, NewVerifyError("host policy rejected: " + err.Error())
	}
	p := &HostPolicy{
		SchemaVersion:          wire.SchemaVersion,
		AppID:                  wire.AppID,
		Environment:            wire.Environment,
		ApprovalMode:           wire.ApprovalMode,
		AppProfile:             wire.AppProfile,
		ImageRegistryPrefixes:  wire.ImageRegistryPrefixes,
		AllowedConfigRevisions: wire.AllowedConfigRevisions,
		OpsScriptsSHA256:       wire.OpsScriptsSHA256,
	}
	p.ApprovalMode = p.EffectiveApprovalMode()
	p.AppProfile = p.EffectiveAppProfile()
	for _, f := range []struct {
		name string
		src  string
		dst  *int64
	}{
		{"app_repo_id", wire.AppRepoID, &p.AppRepoID},
		{"ops_repo_id", wire.OpsRepoID, &p.OpsRepoID},
		{"release_workflow_id", wire.ReleaseWorkflowID, &p.ReleaseWorkflowID},
	} {
		v, err := strconv.ParseInt(f.src, 10, 64)
		if err != nil || v <= 0 {
			return nil, NewVerifyError("host policy " + f.name + " must be a positive decimal id, got " + strconv.Quote(f.src))
		}
		*f.dst = v
	}
	if len(p.ImageRegistryPrefixes) == 0 {
		return nil, NewVerifyError("host policy image_registry_prefixes must not be empty")
	}
	if len(p.AllowedConfigRevisions) == 0 {
		return nil, NewVerifyError("host policy allowed_config_revisions must not be empty")
	}
	if p.Environment != "production" {
		return nil, NewVerifyError("host policy environment must be production")
	}
	return p, nil
}

func (p *HostPolicy) EffectiveApprovalMode() string {
	if p.ApprovalMode == "" {
		return ApprovalModeTeam
	}
	return p.ApprovalMode
}

func (p *HostPolicy) EffectiveAppProfile() string {
	if p.AppProfile == "" {
		return AppProfilePostgres
	}
	return p.AppProfile
}

func (p *HostPolicy) IsSolo() bool      { return p.EffectiveApprovalMode() == ApprovalModeSolo }
func (p *HostPolicy) IsStateless() bool { return p.EffectiveAppProfile() == AppProfileWebStateless }

// ScriptSHA 返回 host-policy 固化的运维脚本 SHA256（按仓库相对路径查表）。
func (p *HostPolicy) ScriptSHA(name string) (string, bool) {
	sum, ok := p.OpsScriptsSHA256[name]
	return sum, ok && sum != ""
}

// CheckPolicyStatic 执行 §二.1/2 的本地静态核验（不触网）：
// app_id、镜像仓库前缀、config_revision 白名单及宿主配置文件在位。
// configDir 形如 /etc/student-app/config，要求存在 <configDir>/<revision>.yaml。
func (p *HostPolicy) CheckPolicyStatic(m *Manifest, configDir string) error {
	if m.AppID != p.AppID {
		return NewVerifyError("app_id " + m.AppID + " not allowed by host policy")
	}
	if p.IsStateless() && (m.IsExpand() || m.MigrationTargetVersion != 0) {
		return NewVerifyError("web-stateless requires migration_mode=none and migration_target_version=0")
	}
	if !p.imageAllowed(m.Image) {
		return NewVerifyError("image registry prefix of " + m.Image + " not in host policy allowlist")
	}
	if !p.configRevisionAllowed(m.ConfigRevision) {
		return NewVerifyError("config_revision " + m.ConfigRevision + " not in host policy allowlist")
	}
	if _, err := os.Stat(filepath.Join(configDir, m.ConfigRevision+".yaml")); err != nil {
		return NewVerifyError("host config file for revision " + m.ConfigRevision + " missing: " + err.Error())
	}
	return nil
}

func (p *HostPolicy) imageAllowed(image string) bool {
	for _, prefix := range p.ImageRegistryPrefixes {
		if strings.HasSuffix(prefix, "/") && strings.HasPrefix(image, prefix) {
			return true
		}
	}
	return false
}

func (p *HostPolicy) configRevisionAllowed(rev string) bool {
	for _, allowed := range p.AllowedConfigRevisions {
		if rev == allowed {
			return true
		}
	}
	return false
}
