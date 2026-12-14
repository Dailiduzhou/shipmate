// Command deployer 为生产主机上的单向 Pull 部署器 CLI。
//
// 触发：systemd timer（30–60s，含退避抖动与 ETag 条件请求）或管理员手工执行。
// 子命令：apply（轮询并部署）、rollback（手工回退上一版本）、reconcile（WAL 收敛）、
// status（只读状态快照，JSON）。
//
// 退出码：0 成功/幂等/策略性跳过；1 内部错误；2 用法错误；3+ 见 internal/releaseauth.ExitCodeOf。
// apply/rollback/reconcile 共用主机排他锁 /var/lock/student-deployer.lock（并发
// 写命令以 ERR_HOST_LOCK_BUSY/13 快速失败），获锁后先执行 Reconcile() 收敛 WAL
// 再处理新事务；status 为只读快照、不持锁，用 journal_in_progress 暴露在途事务。
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/caddyctl"
	"github.com/Dailiduzhou/shipmate/internal/releaseauth"
	"github.com/Dailiduzhou/shipmate/internal/statemachine"
)

const usageText = `usage: deployer <command> [flags]

commands:
  apply       轮询最新获批 manifest 并执行蓝绿部署（幂等）
              --force    解除 ManualRequired 冻结后强制执行（人工处置完成后使用）
  rollback    手工将线上流量回退至 state 记录的 previous 版本并隔离当前 release
  reconcile   仅执行 journal 崩溃收敛（获锁后先读 WAL 再裁断）
  status      输出 state/journal/路由/探针只读快照（JSON）

environment overrides (生产默认路径见 --help / statemachine.DefaultPaths):
  STUDENT_DEPLOYER_STATE_DIR     状态目录（state/journal/events/timings/alerts）
  STUDENT_DEPLOYER_LOCK_FILE     排他锁文件
  STUDENT_DEPLOYER_HOST_POLICY   host-policy.json 路径
  STUDENT_DEPLOYER_PROFILE_CONF  profile.conf 路径
  STUDENT_DEPLOYER_CONFIG_DIR    /etc/student-app/config
  STUDENT_DEPLOYER_CADDYFILE     Caddyfile 路径（.prev/.next 同目录派生）
  STUDENT_DEPLOYER_TEMPLATE_DIR  宿主模板目录
  STUDENT_DEPLOYER_CADDY_BIN     caddy 二进制（默认 caddy）
  STUDENT_DEPLOYER_DOCKER_BIN    docker 二进制（默认 docker）
  STUDENT_DEPLOYER_GITHUB_TOKEN  GitHub 只读令牌（公共仓可省略）
  STUDENT_DEPLOYER_GITHUB_TOKEN_FILE  只读令牌文件绝对路径（与 TOKEN 互斥）
  STUDENT_DEPLOYER_GITHUB_API    GitHub API BaseURL（默认 https://api.github.com）
  STUDENT_DEPLOYER_OBSERVE_WINDOW_SECONDS  观察窗口覆盖（默认 90）
  STUDENT_DEPLOYER_LOG_LEVEL     日志级别 debug|info|warn|error（默认 info）
`

func main() {
	os.Exit(run(os.Args[1:]))
}

// run 解析命令行、装配依赖并执行；返回进程退出码。
func run(args []string) int {
	flags := map[string]bool{}
	var cmd string
	for _, a := range args {
		switch {
		case a == "-h" || a == "--help" || a == "help":
			fmt.Fprint(os.Stdout, usageText)
			return 0
		case strings.HasPrefix(a, "--"):
			if a != "--force" {
				fmt.Fprintf(os.Stderr, "unknown flag %q\n%s", a, usageText)
				return 2
			}
			flags["--force"] = true
		case cmd == "":
			cmd = a
		default:
			fmt.Fprintf(os.Stderr, "unexpected argument %q\n%s", a, usageText)
			return 2
		}
	}
	var command statemachine.Command
	switch cmd {
	case "apply":
		command = statemachine.CmdApply
	case "rollback":
		command = statemachine.CmdRollback
	case "reconcile":
		command = statemachine.CmdReconcile
	case "status":
		command = statemachine.CmdStatus
	default:
		fmt.Fprintf(os.Stderr, "missing or unknown command %q\n%s", cmd, usageText)
		return 2
	}
	if flags["--force"] && command != statemachine.CmdApply {
		fmt.Fprintln(os.Stderr, "--force is only valid with apply")
		return 2
	}

	level := slog.LevelInfo
	switch strings.ToLower(os.Getenv("STUDENT_DEPLOYER_LOG_LEVEL")) {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	machine, err := wire(log)
	if err != nil {
		fmt.Fprintf(os.Stderr, "deployer: wiring failed: %v\n", err)
		return 1
	}
	machine.AllowManualOverride = flags["--force"]

	ctx, stop := signal.NotifyContext(context.Background(), os.Signal(syscall.SIGINT), os.Signal(syscall.SIGTERM))
	defer stop()
	res, err := machine.Execute(ctx, command)
	if err != nil {
		log.Error("execute failed", "command", string(command), "err", err)
		return 1
	}
	if res == nil {
		return 0
	}
	fmt.Fprintln(os.Stdout, res.Message)
	if res.Code != "" {
		log.Error("command finished with error code", "command", string(command), "err_code", res.Code, "exit", res.ExitCode())
	}
	return res.ExitCode()
}

// 文件方式只把路径传给子进程，令牌内容仅交给 GitHub 客户端。
func githubToken() (string, error) {
	token := os.Getenv("STUDENT_DEPLOYER_GITHUB_TOKEN")
	path, configured := os.LookupEnv("STUDENT_DEPLOYER_GITHUB_TOKEN_FILE")
	if !configured {
		return token, nil
	}
	if token != "" {
		return "", errors.New("set only one of STUDENT_DEPLOYER_GITHUB_TOKEN and STUDENT_DEPLOYER_GITHUB_TOKEN_FILE")
	}
	if !filepath.IsAbs(path) {
		return "", errors.New("STUDENT_DEPLOYER_GITHUB_TOKEN_FILE requires an absolute path")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open GitHub token file: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return "", errors.New("GitHub token file must be a private regular file")
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return "", fmt.Errorf("read GitHub token file: %w", err)
	}
	token = strings.TrimSpace(string(data))
	if token == "" || strings.ContainsAny(token, " \r\n\t") {
		return "", errors.New("GitHub token file must contain one non-empty token")
	}
	return token, nil
}

// wire 装配生产依赖：host-policy、GitHub 客户端、清单源、核验器、
// Caddy 管理器、探针、备份门禁、告警外发队列与事件日志。
func wire(log *slog.Logger) (*statemachine.Machine, error) {
	paths := statemachine.DefaultPaths()
	if v := os.Getenv("STUDENT_DEPLOYER_STATE_DIR"); v != "" {
		paths.StateDir = v
		paths.StateFile = v + "/state.json"
		paths.JournalFile = v + "/journal.json"
		paths.EventsFile = v + "/deploy-events.jsonl"
		paths.TimingsFile = v + "/timings.json"
		paths.AlertsFile = v + "/alerts.jsonl"
		paths.LastBackupFile = v + "/last-backup.json"
		paths.DiskCheckRoot = v
	}
	if v := os.Getenv("STUDENT_DEPLOYER_LOCK_FILE"); v != "" {
		paths.LockFile = v
	}
	if v := os.Getenv("STUDENT_DEPLOYER_HOST_POLICY"); v != "" {
		paths.HostPolicyFile = v
	}
	if v := os.Getenv("STUDENT_DEPLOYER_PROFILE_CONF"); v != "" {
		paths.ProfileConfFile = v
	}
	if v := os.Getenv("STUDENT_DEPLOYER_CONFIG_DIR"); v != "" {
		paths.ConfigDir = v
	}
	if v := os.Getenv("STUDENT_DEPLOYER_SECRETS_DIR"); v != "" {
		paths.SecretsDir = v
	}
	if v := os.Getenv("STUDENT_DEPLOYER_DB_NETWORK"); v != "" {
		paths.DBNetwork = v
	}
	if v := os.Getenv("STUDENT_DEPLOYER_CADDYFILE"); v != "" {
		paths.Caddyfile = v
		paths.CaddyfilePrev = v + ".prev"
		paths.CaddyfileNext = v + ".next"
	}
	if v := os.Getenv("STUDENT_DEPLOYER_TEMPLATE_DIR"); v != "" {
		paths.TemplateDir = v
		paths.SlotTemplate = v + "/compose.slot.yaml"
		paths.StatelessSlotTemplate = v + "/compose.stateless.yaml"
		paths.MigrateTemplate = v + "/compose.migrate.yaml"
		paths.CaddyTemplate = v + "/Caddyfile.tmpl"
	}
	if v := os.Getenv("STUDENT_DEPLOYER_COMPOSE_PREFIX"); v != "" {
		paths.ComposePrefix = v
	}
	if v := os.Getenv("STUDENT_DEPLOYER_SLOT_PORT_BLUE"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1024 || n > 65535 {
			return nil, fmt.Errorf("STUDENT_DEPLOYER_SLOT_PORT_BLUE invalid: %q", v)
		}
		paths.SlotPortBlue = n
	}
	if v := os.Getenv("STUDENT_DEPLOYER_SLOT_PORT_GREEN"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1024 || n > 65535 {
			return nil, fmt.Errorf("STUDENT_DEPLOYER_SLOT_PORT_GREEN invalid: %q", v)
		}
		paths.SlotPortGreen = n
	}
	if paths.SlotPortBlue == paths.SlotPortGreen {
		return nil, fmt.Errorf("STUDENT_DEPLOYER_SLOT_PORT_BLUE 与 _GREEN 不能相同（%d）", paths.SlotPortBlue)
	}

	policy, err := releaseauth.LoadHostPolicy(paths.HostPolicyFile)
	if err != nil {
		return nil, fmt.Errorf("load host policy %s: %w", paths.HostPolicyFile, err)
	}
	profile, err := caddyctl.LoadProfile(paths.ProfileConfFile)
	if err != nil {
		return nil, fmt.Errorf("load profile %s: %w", paths.ProfileConfFile, err)
	}

	token, err := githubToken()
	if err != nil {
		return nil, err
	}
	gh := releaseauth.NewGHClientWithBaseURL(token, os.Getenv("STUDENT_DEPLOYER_GITHUB_API"))
	source := releaseauth.NewGitHubAssetSource(gh, policy.OpsRepoID)
	verifier := releaseauth.NewVerifier(policy, gh, paths.ConfigDir, nil)

	if err := os.MkdirAll(paths.StateDir, 0o755); err != nil {
		return nil, fmt.Errorf("mkdir state dir: %w", err)
	}
	events, err := statemachine.NewEventLog(paths.EventsFile, paths.TimingsFile)
	if err != nil {
		return nil, fmt.Errorf("open event log: %w", err)
	}

	caddyBin := os.Getenv("STUDENT_DEPLOYER_CADDY_BIN")
	if caddyBin == "" {
		caddyBin = "caddy"
	}
	dockerBin := os.Getenv("STUDENT_DEPLOYER_DOCKER_BIN")
	if dockerBin == "" {
		dockerBin = "docker"
	}
	manager := caddyctl.NewManager(paths.CaddyTemplate, paths.Caddyfile, paths.CaddyfilePrev,
		paths.CaddyfileNext, &caddyctl.CaddyCLI{Bin: caddyBin, Address: profile.AdminAddr}, profile)
	manager.AllowedPorts = []int{paths.SlotPortBlue, paths.SlotPortGreen}

	backupScript := os.Getenv("STUDENT_DEPLOYER_BACKUP_SCRIPT")
	if backupScript == "" {
		backupScript = paths.BackupScript
	}
	var backupGate statemachine.BackupGate
	if backupSHA, pinned := policy.ScriptSHA("scripts/backup-db.sh"); pinned {
		backupGate = statemachine.NewScriptBackupGate(backupScript, backupSHA)
	} else if !policy.IsStateless() {
		return nil, errors.New("host-policy.ops_scripts_sha256 must pin scripts/backup-db.sh before any release")
	}

	prober := statemachine.NewHTTPProber(func() (string, error) {
		if profile.ExternalURL == "" {
			return "", errors.New("external_url missing in profile.conf")
		}
		return profile.ExternalURL, nil
	}, 5*time.Second)

	machine := &statemachine.Machine{
		Paths:      paths,
		Policy:     policy,
		Authorizer: verifier,
		Source:     source,
		Docker:     statemachine.NewDockerCLIWithPrefix(dockerBin, paths.ComposePrefixOr(), log),
		Caddy:      statemachine.ManagerAdapter{M: manager},
		Prober:     prober,
		Backup:     backupGate,
		Alerter:    statemachine.NewOutboxAlerter(paths.AlertsFile),
		Events:     events,
		Log:        log,
	}
	prober.SlotPort = func(s statemachine.Slot) int { return paths.SlotPort(s) }
	if v := os.Getenv("STUDENT_DEPLOYER_OBSERVE_WINDOW_SECONDS"); v != "" {
		secs, err := strconv.Atoi(v)
		if err != nil || secs < 0 {
			return nil, fmt.Errorf("STUDENT_DEPLOYER_OBSERVE_WINDOW_SECONDS invalid: %q", v)
		}
		machine.ObservedWindow = time.Duration(secs) * time.Second
	}
	return machine, nil
}
