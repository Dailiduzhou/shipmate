package statemachine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"time"
)

// Compose 环境变量键（模板 compose.slot.yaml / compose.migrate.yaml 占位符）。
const (
	EnvAppImage               = "APP_IMAGE"
	EnvConfigRevision         = "CONFIG_REVISION"
	EnvSlotPort               = "SLOT_PORT"
	EnvMigrationTargetVersion = "MIGRATION_TARGET_VERSION"
	EnvMigrationsSHA256       = "MIGRATIONS_SHA256"
	EnvReleaseID              = "RELEASE_ID"
	EnvConfigDir              = "CONFIG_DIR"  // 模板 config 挂载根目录（验收可重定向）
	EnvSecretsDir             = "SECRETS_DIR" // 模板 secrets 挂载根目录（验收可重定向）
	EnvDBNetwork              = "DB_NETWORK"  // 模板外部数据库网络名（验收可重定向）
)

// MigratorComposeProject 为一次性迁移容器的固定 compose 工程名。
const MigratorComposeProject = "student-app-migrate"

// Docker 抽象部署器对 docker/compose 的全部外部调用；
// 生产实现仅为 exec.CommandContext(ctx, bin, fixedArgs...)，严禁 shell 拼接。
type Docker interface {
	PullImage(ctx context.Context, imageRef string) error
	// PortProject 返回发布该端口的容器所属 compose project。
	PortProject(ctx context.Context, port int) (string, error)
	// ComposeUpSlot 以 --wait 拉起蓝绿槽位并等待容器 healthcheck 通过。
	ComposeUpSlot(ctx context.Context, templatePath string, project string, env map[string]string, waitTimeout time.Duration) error
	// ComposeDownSlot 拆除槽位。env 必须带上模板里 ${VAR:?} 的必填变量：
	// compose 在解析阶段就要求它们存在，缺一个整条 down 直接失败并留下残留容器。
	ComposeDownSlot(ctx context.Context, templatePath, project string, env map[string]string) error
	// ComposeRunMigrator 执行 `docker compose run --rm migrator`，
	// 返回容器进程退出码（0 幂等完成；41–44 见错误码字典）。
	ComposeRunMigrator(ctx context.Context, templatePath string, env map[string]string) (exitCode int, err error)
	// RemoveMigratorLeftovers 清理崩溃遗留的一次性 migrator 容器。
	RemoveMigratorLeftovers(ctx context.Context) error
	RemoveImage(ctx context.Context, imageRef string) error
}

// dockerCLI 为生产实现。
type dockerCLI struct {
	bin             string
	migratorProject string
	log             *slog.Logger
}

// NewDockerCLI 构造生产 Docker 调用器。
func NewDockerCLI(bin string, log *slog.Logger) Docker {
	if bin == "" {
		bin = "docker"
	}
	return &dockerCLI{bin: bin, migratorProject: MigratorComposeProject, log: log}
}

// NewDockerCLIWithPrefix 构造带自定义 compose 前缀的 Docker 调用器（验收隔离用）。
func NewDockerCLIWithPrefix(bin, composePrefix string, log *slog.Logger) Docker {
	if bin == "" {
		bin = "docker"
	}
	if composePrefix == "" {
		composePrefix = "student-app-"
	}
	return &dockerCLI{bin: bin, migratorProject: composePrefix + "migrate", log: log}
}

func (d *dockerCLI) run(ctx context.Context, env map[string]string, args ...string) (int, []byte, error) {
	var errBuf, outBuf bytes.Buffer
	cmd := exec.CommandContext(ctx, d.bin, args...)
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if len(env) > 0 {
		// 继承宿主环境（PATH 等），模板占位符环境变量后写覆盖同名项。
		cmd.Env = append(os.Environ(), envPairs(env)...)
	}
	err := cmd.Run()
	exit := 0
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		exit = exitErr.ExitCode()
		err = nil // 退出码由调用方裁断（迁移 41-44 契约）
	}
	if err != nil {
		return exit, errBuf.Bytes(), fmt.Errorf("%s %v: %w (%s)", d.bin, args, err, tailApprox(errBuf.Bytes(), 400))
	}
	if d.log != nil && errBuf.Len() > 0 {
		d.log.Debug("docker stderr", "cmd", fmt.Sprint(args), "stderr", tailApprox(errBuf.Bytes(), 400))
	}
	return exit, outBuf.Bytes(), nil
}

// runStrict 用于必须成功的调用（pull/compose up/down/rm）：非零退出码即失败。
// `docker pull` 拉不到镜像、`docker compose up --wait` 超时都必须冒泡为
// ERR_PREFLIGHT_FAILED / 事务失败；静默当成功会让部署拿着不存在的镜像推进。
func (d *dockerCLI) runStrict(ctx context.Context, env map[string]string, args ...string) ([]byte, error) {
	exit, out, err := d.run(ctx, env, args...)
	if err != nil {
		return out, err
	}
	if exit != 0 {
		return out, fmt.Errorf("%s %v: exit status %d", d.bin, args, exit)
	}
	return out, nil
}

// envPairs 将环境 map 展平为 KEY=VALUE 切片（继承宿主环境由调用方决定）。
func envPairs(env map[string]string) []string {
	pairs := make([]string, 0, len(env))
	for k, v := range env {
		pairs = append(pairs, k+"="+v)
	}
	return pairs
}

func tailApprox(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[len(b)-n:])
}

func (d *dockerCLI) PullImage(ctx context.Context, imageRef string) error {
	_, err := d.runStrict(ctx, nil, "pull", imageRef)
	return err
}

func (d *dockerCLI) PortProject(ctx context.Context, port int) (string, error) {
	out, err := d.runStrict(ctx, nil,
		"ps", "--filter", fmt.Sprintf("publish=%d", port),
		"--format", `{{.Label "com.docker.compose.project"}}`)
	if err != nil {
		return "", err
	}
	projects := splitLines(out)
	if len(projects) == 0 {
		return "", nil
	}
	for _, project := range projects[1:] {
		if project != projects[0] {
			return "", fmt.Errorf("port %d published by multiple compose projects", port)
		}
	}
	return projects[0], nil
}

func (d *dockerCLI) ComposeUpSlot(ctx context.Context, templatePath, project string, env map[string]string, waitTimeout time.Duration) error {
	_, err := d.runStrict(ctx, env,
		"compose", "-f", templatePath, "-p", project,
		"up", "-d", "--wait", "--wait-timeout", fmt.Sprintf("%d", int(waitTimeout.Seconds())),
	)
	return err
}

func (d *dockerCLI) ComposeDownSlot(ctx context.Context, templatePath, project string, env map[string]string) error {
	_, err := d.runStrict(ctx, env,
		"compose", "-f", templatePath, "-p", project, "down", "--timeout", "30",
	)
	return err
}

func (d *dockerCLI) ComposeRunMigrator(ctx context.Context, templatePath string, env map[string]string) (int, error) {
	// --rm 使一次性容器退出即销毁；退出码 41–44 即 student-app migrate 契约。
	exit, _, err := d.run(ctx, env,
		"compose", "-f", templatePath, "-p", d.migratorProject,
		"run", "--rm", "migrator",
	)
	if errors.Is(ctx.Err(), context.Canceled) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return exit, ctx.Err()
	}
	return exit, err
}

func (d *dockerCLI) RemoveMigratorLeftovers(ctx context.Context) error {
	out, err := d.runStrict(ctx, nil,
		"ps", "-aq", "--filter", "label=com.docker.compose.project="+d.migratorProject,
	)
	if err != nil {
		return err
	}
	ids := splitLines(out)
	if len(ids) == 0 {
		return nil
	}
	_, err = d.runStrict(ctx, nil, append([]string{"rm", "-f"}, ids...)...)
	return err
}

func (d *dockerCLI) RemoveImage(ctx context.Context, imageRef string) error {
	_, err := d.runStrict(ctx, nil, "image", "rm", imageRef)
	return err
}

func splitLines(b []byte) []string {
	var out []string
	start := 0
	for i, c := range b {
		if c == '\n' {
			if line := string(bytes.TrimSpace(b[start:i])); line != "" {
				out = append(out, line)
			}
			start = i + 1
		}
	}
	if line := string(bytes.TrimSpace(b[start:])); line != "" {
		out = append(out, line)
	}
	return out
}
