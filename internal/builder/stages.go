package builder

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/sandbox"
)

var namedImageRef = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

// buildStage 在 RootlessKit 的无网络命名空间中启动私有 BuildKit，
// 把 Docker exporter 的归档导入本机构建节点，不推送镜像。
func (e *Executor) buildStage(j *job) error {
	if err := e.predownloadStage(j); err != nil {
		return err
	}
	// 持久作业路径含完整摘要，不能用作 Linux 108 字节限制的 Unix socket 路径。
	runDir, err := os.MkdirTemp("/tmp", "shipmate-bk-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(runDir)
	j.setBuildRunDir(runDir)
	if err := e.persist(j); err != nil {
		return fmt.Errorf("record BuildKit runtime directory: %w", err)
	}
	sock := filepath.Join(runDir, "buildkit.sock")
	state := filepath.Join(j.dir, "buildkit-state")
	if err := os.MkdirAll(state, 0o700); err != nil {
		return err
	}
	// rootless buildkitd 依赖 XDG_RUNTIME_DIR 指向可写目录；经 /usr/bin/env
	// 注入到 RootlessKit 子进程，避免其落到 /run/user/<uid> 触发 permission denied。
	// OTEL trace socket 同样指向 runDir，避免 buildkitd 尝试写 /run/buildkit。
	daemonArgv := []string{"/usr/bin/env", "XDG_RUNTIME_DIR=" + runDir,
		"rootlesskit", "--net=none", "--port-driver=none", "--pidns", "--state-dir=" + filepath.Join(runDir, "rootlesskit"),
		e.cfg.BuildkitBinary, "--rootless", "--oci-worker-net=host", "--containerd-worker=false",
		"--otel-socket-path", filepath.Join(runDir, "otel-grpc.sock"),
		"--root", state, "--addr", "unix://" + sock}
	dctx, dcancel := context.WithCancel(j.ctx)
	daemonDone := make(chan struct{})
	defer func() {
		dcancel()
		select {
		case <-daemonDone:
		case <-time.After(5 * time.Second):
		}
	}()

	daemonErr := make(chan error, 1)
	go func() {
		defer close(daemonDone)
		res, err := e.runner.Run(dctx, daemonArgv, e.cfg.JobBudget)
		j.capture(res)
		if err != nil {
			daemonErr <- err
			return
		}
		if res.ExitCode != 0 {
			daemonErr <- fmt.Errorf("%w: exit %d", ErrDaemonExited, res.ExitCode)
			return
		}
		daemonErr <- nil
	}()

	if err := waitForSocket(j.ctx, sock, e.cfg.BuildkitReadyTimeout, daemonErr); err != nil {
		return err
	}

	contextDir := filepath.Join(j.dir, "context")
	archive := filepath.Join(j.dir, "candidate.tar")
	buildArgv := []string{e.cfg.BuildctlBinary, "--addr", "unix://" + sock, "build",
		"--frontend", "dockerfile.v0", "--opt", "platform=" + j.preset.Platform,
		"--local", "context=" + contextDir,
		"--local", "dockerfile=" + contextDir,
		"--output", "type=docker,name=" + j.image + ",dest=" + archive}
	for _, image := range e.cfg.OCIImages {
		ref := image.Reference
		if !namedImageRef.MatchString(ref) {
			continue
		}
		digest := image.Manifest.SHA256
		arg := strings.ToUpper(strings.ReplaceAll(ref, "-", "_")) + "_IMAGE"
		buildArgv = append(buildArgv,
			"--oci-layout", ref+"="+filepath.Join(j.dir, "oci-images", digest),
			"--opt", "context:"+ref+"=oci-layout:"+ref+"@sha256:"+digest,
			"--opt", "build-arg:"+arg+"="+ref)
	}
	if e.hasModuleProxy() {
		buildArgv = append(buildArgv, "--opt", "build-arg:GOPROXY_URL=file:///workspace/.shipmate-goproxy")
	}
	if e.hasPipWheelhouse() {
		buildArgv = append(buildArgv, "--opt", "build-arg:PIP_FIND_LINKS=/workspace/.shipmate-pip-wheels")
	}
	if e.hasNpmTarballs() {
		buildArgv = append(buildArgv, "--opt", "build-arg:NPM_TARBALL_DIR=/workspace/.shipmate-npm-tarballs")
	}
	res, err := e.runner.Run(j.ctx, buildArgv, e.cfg.JobBudget)
	j.capture(res)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("buildkit build failed: exit %d", res.ExitCode)
	}
	dcancel()
	select {
	case <-daemonDone:
	case <-time.After(5 * time.Second):
		return fmt.Errorf("buildkit daemon did not stop after export")
	}
	res, err = e.runner.Run(j.ctx, []string{e.cfg.DockerBinary, "load", "--input", archive}, e.cfg.JobBudget)
	j.capture(res)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("docker load failed: exit %d", res.ExitCode)
	}
	return nil
}

// checksStage 在隔离内网按预设准备依赖，随后执行相同的候选容器契约检查。
func (e *Executor) checksStage(j *job) error {
	p := j.preset
	label := "shipmate.build=" + string(j.id)
	// 作业 ID 为 64 位十六进制，容器 DNS 标签含前后缀不得超过 63 字节。
	network := "shipmate-build-" + string(j.id[:32])

	docker := func(argv ...string) (sandbox.ExecResult, error) {
		res, err := e.runner.Run(j.ctx, append([]string{e.cfg.DockerBinary}, argv...), e.cfg.JobBudget)
		j.capture(res)
		return res, err
	}

	if res, err := docker("network", "create", "--internal", "--label", label, network); err != nil {
		return err
	} else if res.ExitCode != 0 {
		return fmt.Errorf("create contract network: exit %d", res.ExitCode)
	}
	j.setNetwork(network)

	appName := network + "-app"
	appArgv := []string{"run", "-d", "--pull=never", "--name", appName, "--network", network, "--label", label,
		"--user", "10001:10001", "--read-only", "--tmpfs", "/tmp:noexec,nosuid,nodev",
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--init",
		"--memory", "512m", "--memory-swap", "512m", "--cpus", "1.0", "--pids-limit", "128"}
	if !p.Stateless {
		cfgPath, err := e.preparePostgres(j, docker, network, label)
		if err != nil {
			return err
		}
		appArgv = append(appArgv,
			"--mount", "type=bind,src="+cfgPath+",dst=/run/config/app.yaml,ro",
			"--mount", "type=bind,src="+filepath.Join(j.dir, "db_app_password")+",dst=/run/secrets/db_app_password,ro",
			"--env", "APP_CONFIG_FILE=/run/config/app.yaml", "--env", "DB_PASSWORD_FILE=/run/secrets/db_app_password")
	}
	appArgv = append(appArgv, j.image)
	appArgv = append(appArgv, p.ServeArgs...)
	if res, err := docker(appArgv...); err != nil {
		return err
	} else if res.ExitCode != 0 {
		return fmt.Errorf("start candidate container: exit %d", res.ExitCode)
	}
	j.setApp(appName)

	hardeningStart := time.Now()
	if err := e.verifyHardening(j, docker, appName); err != nil {
		j.addCheck(CheckHardening, false,
			"user=10001:10001 readonly_rootfs init cap_drop=ALL no-new-privileges", err.Error(), hardeningStart)
		return err
	}
	j.addCheck(CheckHardening, true,
		"user=10001:10001 readonly_rootfs init cap_drop=ALL no-new-privileges", "ok", hardeningStart)

	ip, err := e.inspectIP(j, docker, appName)
	if err != nil {
		return err
	}
	base := "http://" + ip + ":" + strconv.Itoa(p.AppPort)

	started := time.Now()
	if err := e.probeUntil(j, "GET", base+"/livez", 200, p.ReadyTimeout); err != nil {
		j.addCheck(CheckLivez, false, "200", err.Error(), started)
		return fmt.Errorf("livez not ready: %w", err)
	}
	j.addCheck(CheckLivez, true, "200", "200", started)

	started = time.Now()
	if err := e.probeOnce(j, "GET", base+"/readyz", 200); err != nil {
		j.addCheck(CheckReadyz, false, "200", err.Error(), started)
		return fmt.Errorf("readyz failed: %w", err)
	}
	j.addCheck(CheckReadyz, true, "200", "200", started)

	started = time.Now()
	ver, err := e.probeBody(j, "GET", base+"/version")
	if err != nil {
		j.addCheck(CheckVersion, false, "200 JSON", err.Error(), started)
		return fmt.Errorf("version failed: %w", err)
	}
	if err := verifyVersionPayload(ver, p.VersionFields); err != nil {
		j.addCheck(CheckVersion, false, "required fields", err.Error(), started)
		return err
	}
	j.addCheck(CheckVersion, true, "required fields", "ok", started)

	smokePath := p.SmokePath
	if smokePath == "" && !p.Stateless {
		smokePath = "/internal/smoke"
	}
	if smokePath != "" {
		started = time.Now()
		if err := e.probeOnce(j, "POST", base+smokePath, 200); err != nil {
			j.addCheck(CheckSmoke, false, "200", err.Error(), started)
			return fmt.Errorf("smoke failed: %w", err)
		}
		j.addCheck(CheckSmoke, true, "200", "200", started)
	}

	started = time.Now()
	if res, err := docker("kill", "-s", "TERM", appName); err != nil {
		return err
	} else if res.ExitCode != 0 {
		return fmt.Errorf("send SIGTERM: exit %d", res.ExitCode)
	}
	if err := e.probeUntilStatus(j, "GET", base+"/readyz", 503, p.GracePeriod); err != nil {
		j.addCheck(CheckSigterm, false, "readyz 503 while draining", err.Error(), started)
		return fmt.Errorf("SIGTERM did not flip readyz to 503: %w", err)
	}
	if err := e.waitExitZero(j, docker, appName, p.GracePeriod); err != nil {
		j.addCheck(CheckSigterm, false, "container exit 0", err.Error(), started)
		return fmt.Errorf("graceful shutdown failed: %w", err)
	}
	j.addCheck(CheckSigterm, true, "container exit 0", "exit 0", started)
	return nil
}

func (e *Executor) preparePostgres(j *job, docker func(...string) (sandbox.ExecResult, error), network, label string) (string, error) {
	p := j.preset
	pgName := network + "-pg"
	appPassword, migratePassword := ephemeralSecret(), ephemeralSecret()
	initPath := filepath.Join(j.dir, "roles.sql")
	if err := os.WriteFile(initPath, []byte(contractRolesSQL), 0o444); err != nil {
		return "", err
	}
	pgEnv := filepath.Join(j.dir, "pg.env")
	if err := os.WriteFile(pgEnv, []byte(strings.Join([]string{
		"POSTGRES_DB=shipmate_build",
		"POSTGRES_USER=postgres",
		"POSTGRES_PASSWORD=" + ephemeralSecret(),
		"APP_RW_PASSWORD=" + appPassword,
		"APP_MIGRATOR_PASSWORD=" + migratePassword,
	}, "\n")+"\n"), 0o600); err != nil {
		return "", err
	}
	if res, err := docker("run", "-d", "--name", pgName, "--network", network, "--pull=never", "--user", "postgres",
		"--label", label, "--cap-drop", "ALL", "--security-opt", "no-new-privileges",
		"--memory", "512m", "--memory-swap", "512m", "--cpus", "1.0", "--pids-limit", "128",
		"--mount", "type=bind,src="+initPath+",dst=/docker-entrypoint-initdb.d/10-roles.sql,ro",
		"--env-file", pgEnv, p.PostgresRef); err != nil {
		return "", err
	} else if res.ExitCode != 0 {
		return "", fmt.Errorf("start postgres: exit %d", res.ExitCode)
	}
	j.setPostgres(pgName)
	if err := e.execUntil(j, docker, pgName, []string{"pg_isready", "-h", "127.0.0.1", "-U", "postgres"}, p.ReadyTimeout); err != nil {
		return "", fmt.Errorf("postgres never became ready: %w", err)
	}

	cfgPath, err := writeAppFiles(j, p, pgName, appPassword, migratePassword)
	if err != nil {
		return "", err
	}

	// 一次性迁移（先于应用启动，与生产 expand 顺序一致）。
	migrateArgv := append([]string{"run", "--rm", "--pull=never", "--network", network, "--label", label,
		"--user", "10001:10001", "--read-only", "--tmpfs", "/tmp:noexec,nosuid,nodev",
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges",
		"--memory", "512m", "--memory-swap", "512m", "--cpus", "1.0", "--pids-limit", "128",
		"--mount", "type=bind,src=" + cfgPath + ",dst=/run/config/app.yaml,ro",
		"--mount", "type=bind,src=" + filepath.Join(j.dir, "db_migrator_password") + ",dst=/run/secrets/db_migrator_password,ro",
		"--env", "APP_CONFIG_FILE=/run/config/app.yaml", "--env", "DB_PASSWORD_FILE=/run/secrets/db_migrator_password", "--init", j.image}, renderArgs(p.MigrateArgs, j)...)
	started := time.Now()
	migrateRes, err := docker(migrateArgv...)
	if err != nil {
		return "", err
	}
	if migrateRes.ExitCode != 0 {
		j.addCheck(CheckMigrate, false, "exit 0", "exit "+strconv.Itoa(migrateRes.ExitCode), started)
		return "", fmt.Errorf("migrate exited %d", migrateRes.ExitCode)
	}
	j.addCheck(CheckMigrate, true, "exit 0", "exit 0", started)
	return cfgPath, nil
}

// 由 PostgreSQL 16 初始化入口执行。临时口令从作业私有 env 文件读取。
const contractRolesSQL = `\getenv rw APP_RW_PASSWORD
\getenv migrator APP_MIGRATOR_PASSWORD
CREATE ROLE app_rw LOGIN PASSWORD :'rw';
CREATE ROLE app_migrator LOGIN PASSWORD :'migrator';
CREATE ROLE app_backup NOLOGIN;
GRANT USAGE, CREATE ON SCHEMA public TO app_migrator;
REVOKE CREATE ON SCHEMA public FROM PUBLIC, app_rw;
GRANT USAGE ON SCHEMA public TO app_rw, app_backup;
`

// 作业父目录 0700，仅将对应的只读单文件挂入各自容器。
func writeAppFiles(j *job, p Preset, pgHost, appPassword, migratePassword string) (string, error) {
	cfg := strings.NewReplacer("{{PG_HOST}}", pgHost, "{{DB_NAME}}", "shipmate_build").Replace(p.ConfigYAML)
	for name, value := range map[string]string{
		"app.yaml": cfg, "db_app_password": appPassword, "db_migrator_password": migratePassword,
	} {
		if err := os.WriteFile(filepath.Join(j.dir, name), []byte(value), 0o444); err != nil {
			return "", err
		}
	}
	return filepath.Join(j.dir, "app.yaml"), nil
}

// renderArgs 用受信值替换迁移参数占位符。
func renderArgs(args []string, j *job) []string {
	replacer := strings.NewReplacer(
		"{{TARGET_VERSION}}", strconv.Itoa(j.preset.MigrationsTargetVersion),
		"{{TREE_SHA256}}", j.preset.MigrationsSHA256,
		"{{RELEASE_ID}}", "build-"+string(j.id),
	)
	out := make([]string, 0, len(args))
	for _, arg := range args {
		out = append(out, replacer.Replace(arg))
	}
	return out
}

// verifyHardening 实测候选容器运行态：docker run 的加固 flag 若被运行时忽略，
// 仅检查 argv 会假绿，因此在探针前用 docker inspect 复核实际生效值。
func (e *Executor) verifyHardening(j *job, docker func(...string) (sandbox.ExecResult, error), name string) error {
	const format = "{{.Config.User}}|{{.HostConfig.ReadonlyRootfs}}|{{.HostConfig.Init}}|{{.HostConfig.CapDrop}}|{{.HostConfig.SecurityOpt}}"
	res, err := docker("inspect", "-f", format, name)
	if err != nil {
		return err
	}
	line := strings.TrimSpace(string(res.Stdout))
	if res.ExitCode != 0 || line == "" {
		return fmt.Errorf("inspect hardening: exit %d", res.ExitCode)
	}
	parts := strings.Split(line, "|")
	if len(parts) != 5 {
		return fmt.Errorf("inspect hardening: unexpected output shape")
	}
	user, readOnly, init, capDrop, securityOpt := parts[0], parts[1], parts[2], parts[3], parts[4]
	switch {
	case user != "10001:10001":
		return fmt.Errorf("hardening: container user is %q", user)
	case readOnly != "true":
		return fmt.Errorf("hardening: root filesystem is writable")
	case init != "true":
		return fmt.Errorf("hardening: --init not in effect")
	case !strings.Contains(capDrop, "ALL"):
		return fmt.Errorf("hardening: capabilities not dropped")
	case !strings.Contains(securityOpt, "no-new-privileges"):
		return fmt.Errorf("hardening: no-new-privileges not in effect")
	}
	return nil
}

func (e *Executor) inspectIP(j *job, docker func(...string) (sandbox.ExecResult, error), name string) (string, error) {
	res, err := docker("inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", name)
	if err != nil {
		return "", err
	}
	ip := strings.TrimSpace(string(res.Stdout))
	if res.ExitCode != 0 || ip == "" {
		return "", fmt.Errorf("inspect container ip: exit %d", res.ExitCode)
	}
	return ip, nil
}

func (e *Executor) execUntil(j *job, docker func(...string) (sandbox.ExecResult, error), container string, argv []string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		res, err := docker(append([]string{"exec", container}, argv...)...)
		if err == nil && res.ExitCode == 0 {
			return nil
		}
		if err := sleepOrDone(j.ctx, deadline); err != nil {
			return err
		}
	}
}

func (e *Executor) probeOnce(j *job, method, url string, want int) error {
	resp, err := e.cfg.Prober.Do(j.ctx, method, url, 5*time.Second)
	if err != nil {
		return err
	}
	if resp.Status != want {
		return fmt.Errorf("%s %s = %d, want %d", method, url, resp.Status, want)
	}
	return nil
}

func (e *Executor) probeBody(j *job, method, url string) ([]byte, error) {
	resp, err := e.cfg.Prober.Do(j.ctx, method, url, 5*time.Second)
	if err != nil {
		return nil, err
	}
	if resp.Status != 200 {
		return nil, fmt.Errorf("%s %s = %d, want 200", method, url, resp.Status)
	}
	return resp.Body, nil
}

func (e *Executor) probeUntil(j *job, method, url string, want int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if resp, err := e.cfg.Prober.Do(j.ctx, method, url, 2*time.Second); err == nil && resp.Status == want {
			return nil
		}
		if err := sleepOrDone(j.ctx, deadline); err != nil {
			return err
		}
	}
}

func (e *Executor) probeUntilStatus(j *job, method, url string, want int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if resp, err := e.cfg.Prober.Do(j.ctx, method, url, 2*time.Second); err == nil && resp.Status == want {
			return nil
		}
		if err := sleepOrDone(j.ctx, deadline); err != nil {
			return err
		}
	}
}

func (e *Executor) waitExitZero(j *job, docker func(...string) (sandbox.ExecResult, error), name string, timeout time.Duration) error {
	format := "{{.State.ExitCode}}"
	if j.preset.Stateless {
		// Docker 运行中的容器也可报告 ExitCode=0，须等镜像默认进程真正退出。
		format = `{{if eq .State.Status "exited"}}{{.State.ExitCode}}{{end}}`
	}
	deadline := time.Now().Add(timeout)
	for {
		res, err := docker("inspect", "-f", format, name)
		if err == nil && res.ExitCode == 0 && strings.TrimSpace(string(res.Stdout)) == "0" {
			return nil
		}
		if err := sleepOrDone(j.ctx, deadline); err != nil {
			return err
		}
	}
}

// waitForSocket 等待 buildkitd 的 unix socket 出现；守护端提前退出或超时即失败。
func waitForSocket(ctx context.Context, path string, timeout time.Duration, daemonErr <-chan error) error {
	deadline := time.Now().Add(timeout)
	for {
		if _, err := os.Stat(path); err == nil {
			return nil
		}
		select {
		case err := <-daemonErr:
			if err != nil {
				return err
			}
			return ErrDaemonExited
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
		if time.Now().After(deadline) {
			return ErrDaemonNotReady
		}
	}
}

func sleepOrDone(ctx context.Context, deadline time.Time) error {
	if time.Now().After(deadline) {
		return errors.New("timeout")
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(pollInterval):
	}
	return nil
}

func ephemeralSecret() string {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		panic("builder: crypto/rand unavailable: " + err.Error())
	}
	return hex.EncodeToString(buf)
}
