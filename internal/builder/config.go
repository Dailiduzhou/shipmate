package builder

import (
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/sandbox"
)

// 构建期失败分类（写入 BuildResult.ErrCode，对齐 implementation.md §2.1）。
const (
	// ErrCodeBuildFailed：buildkitd/buildctl 失败、超时或超出执行预算。
	ErrCodeBuildFailed = "ERR_BUILD_FAILED"
	// ErrCodeContractFailed：候选镜像的契约黑盒验证（启动/探针/迁移/smoke/SIGTERM）失败。
	ErrCodeContractFailed = "ERR_BUILD_CONTRACT_FAILED"
	// ErrCodeBuildCanceled：作业被 Cancel 取消。
	ErrCodeBuildCanceled = "ERR_BUILD_CANCELED"
)

// Preset 是受信配置给出的固定构建预设：模型与请求体都无法覆盖其中任何字段。
// 模板占位符在作业内由受信值替换（见 renderPreset）。
type Preset struct {
	Name                    string
	Platform                string   // 例如 linux/amd64
	Stateless               bool     // 无数据库、配置文件或迁移
	SmokePath               string   // 空值在 PostgreSQL 模式使用 /internal/smoke，无状态模式跳过
	PostgresRef             string   // PostgreSQL 模式必须含 @sha256: 摘要
	AppPort                 int      // 应用容器监听端口
	ServeArgs               []string // 例如 ["/app/app","serve"]
	MigrateArgs             []string // 支持 {{TARGET_VERSION}}/{{TREE_SHA256}}/{{RELEASE_ID}}
	ConfigYAML              string   // 宿主配置模板，支持 {{PG_HOST}}/{{DB_NAME}}
	MigrationsTargetVersion int
	MigrationsSHA256        string // 64 位小写 hex（镜像内迁移树哈希）
	VersionFields           []string
	ReadyTimeout            time.Duration
	GracePeriod             time.Duration
}

var (
	sha256Re    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	sessionIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	digestRefRe = regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)
)

// Config 是 Executor 的完整依赖装配（零默认猜测：缺项即构造失败）。
type Config struct {
	RootDir string
	// SnapshotStore 是守护面与执行面共享的不可变快照库；为空时在 RootDir 下创建。
	SnapshotStore        *sandbox.SnapshotStore
	Presets              map[string]Preset
	JobBudget            sandbox.ExecBudget
	JobDeadline          time.Duration
	SnapshotLimits       sandbox.ArchiveLimits
	BuildkitBinary       string
	BuildctlBinary       string
	DockerBinary         string
	BuildkitReadyTimeout time.Duration
	// CandidateImage 返回本地产物引用（不推送任何生产仓库）。
	CandidateImage func(snapshotID, jobID string) string
	// Prober 对候选容器内部端点执行黑盒探测。
	Prober Prober
	// Predownloads 是构建前写入作业私有 content store 的受信对象。
	Predownloads    []PreloadArtifact
	PreloadCacheDir string // 空值禁用跨作业缓存
	OCIImages       []OCIImageSpec
	EgressProxy     *EgressProxy
}

// DefaultConfig 只填工程常量；Presets 与 Prober 必须由调用方显式提供。
func DefaultConfig(rootDir string) Config {
	return Config{
		RootDir:              rootDir,
		PreloadCacheDir:      filepath.Join(rootDir, "preload-cache"),
		JobBudget:            sandbox.DefaultExecBudget(),
		JobDeadline:          30 * time.Minute,
		SnapshotLimits:       sandbox.DefaultArchiveLimits(),
		BuildkitBinary:       "buildkitd",
		BuildctlBinary:       "buildctl",
		DockerBinary:         "docker",
		BuildkitReadyTimeout: 30 * time.Second,
	}
}

func (c Config) validate() error {
	switch {
	case c.RootDir == "":
		return fmt.Errorf("%w: RootDir is required", ErrInvalidSpec)
	case len(c.Presets) == 0:
		return fmt.Errorf("%w: at least one build preset is required", ErrInvalidSpec)
	case c.Prober == nil:
		return fmt.Errorf("%w: Prober is required", ErrInvalidSpec)
	case c.DockerBinary == "" || c.BuildkitBinary == "" || c.BuildctlBinary == "":
		return fmt.Errorf("%w: container/buildkit binaries are required", ErrInvalidSpec)
	case c.CandidateImage == nil:
		return fmt.Errorf("%w: CandidateImage is required", ErrInvalidSpec)
	case c.JobDeadline <= 0:
		return fmt.Errorf("%w: JobDeadline must be positive", ErrInvalidSpec)
	case c.JobBudget.WallClock <= 0:
		return fmt.Errorf("%w: JobBudget.WallClock must be positive", ErrInvalidSpec)
	}
	for name, p := range c.Presets {
		if err := p.validate(); err != nil {
			return fmt.Errorf("preset %q: %w", name, err)
		}
	}
	if (len(c.Predownloads) > 0 || len(c.OCIImages) > 0) && c.EgressProxy == nil {
		return fmt.Errorf("%w: EgressProxy is required with Predownloads or OCIImages", ErrInvalidSpec)
	}
	for _, artifact := range c.Predownloads {
		if err := validatePreloadArtifact(artifact); err != nil {
			return err
		}
	}
	for _, image := range c.OCIImages {
		artifacts := []PreloadArtifact{image.Manifest, image.Config}
		artifacts = append(artifacts, image.Layers...)
		for _, artifact := range artifacts {
			if err := validatePreloadArtifact(artifact); err != nil {
				return err
			}
		}
	}
	return nil
}

func validatePreloadArtifact(artifact PreloadArtifact) error {
	u, err := url.Parse(artifact.URL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return fmt.Errorf("%w: predownload URL must be HTTPS without userinfo", ErrInvalidSpec)
	}
	if !sha256Re.MatchString(artifact.SHA256) {
		return fmt.Errorf("%w: predownload SHA256 must be 64 lowercase hex", ErrInvalidSpec)
	}
	return nil
}

func (p Preset) validate() error {
	switch {
	case p.Platform == "":
		return errors.New("Platform is required")
	case p.AppPort <= 0 || p.AppPort > 65535:
		return errors.New("AppPort must be 1..65535")
	case len(p.VersionFields) == 0:
		return errors.New("VersionFields is required")
	case p.ReadyTimeout <= 0:
		return errors.New("ReadyTimeout must be positive")
	case p.GracePeriod <= 0:
		return errors.New("GracePeriod must be positive")
	case p.SmokePath != "" && !strings.HasPrefix(p.SmokePath, "/"):
		return errors.New("SmokePath must start with /")
	}
	if p.Stateless {
		if p.PostgresRef != "" || len(p.MigrateArgs) > 0 {
			return errors.New("stateless preset forbids PostgresRef and MigrateArgs")
		}
		return nil
	}
	switch {
	case !digestRefRe.MatchString(p.PostgresRef):
		return errors.New("PostgresRef must be digest-pinned (@sha256:...)")
	case len(p.ServeArgs) == 0:
		return errors.New("ServeArgs is required")
	case p.ConfigYAML == "":
		return errors.New("ConfigYAML is required")
	case !sha256Re.MatchString(p.MigrationsSHA256):
		return errors.New("MigrationsSHA256 must be 64 lowercase hex")
	case p.MigrationsTargetVersion < 0:
		return errors.New("MigrationsTargetVersion must be >= 0")
	}
	return nil
}
