package releaseauth

import (
	"os"
	"path/filepath"
	"strings"
)

// HostPolicy 为宿主固定发布策略（student-ops/policies/host-policy.json，
// 由基础设施管理员安装至 /etc/student-app/host-policy.json，只读）。
type HostPolicy struct {
	SchemaVersion         int      `json:"schema_version"`
	AppID                 string   `json:"app_id"`
	OpsRepoID             int64    `json:"ops_repo_id"`
	AppRepoID             int64    `json:"app_repo_id"`
	ReleaseWorkflowID     int64    `json:"release_workflow_id"`
	ApprovalJobName       string   `json:"approval_job_name"`
	ImageRegistryPrefixes []string `json:"image_registry_prefixes"`
	ConfigRevisions       []string `json:"config_revisions"`
	BackupScriptPath      string   `json:"backup_script_path"`
	BackupScriptSHA256    string   `json:"backup_script_sha256"`
}

// ApprovalJobNameFixed is the production approval job declared by student-ops.
const ApprovalJobNameFixed = "approve-production"

// CheckPolicyStatic 执行 §二.1/2 的本地静态核验（不触网）：
// app_id、镜像仓库前缀、config_revision 白名单及宿主配置文件在位。
// configDir 形如 /etc/student-app/config，要求存在 <configDir>/<revision>.yaml。
func (p *HostPolicy) CheckPolicyStatic(m *Manifest, configDir string) error {
	if m.AppID != p.AppID {
		return NewVerifyError("app_id " + m.AppID + " not allowed by host policy")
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
	if p.ApprovalJobName != ApprovalJobNameFixed {
		return NewVerifyError("host policy approval_job_name must be " + ApprovalJobNameFixed)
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
	for _, allowed := range p.ConfigRevisions {
		if rev == allowed {
			return true
		}
	}
	return false
}
