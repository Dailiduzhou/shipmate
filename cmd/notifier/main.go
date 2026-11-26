package main

// main.go — notifier CLI 入口。
//
// 子命令：
//   serve          守护模式（Webhook 验签唤醒 + 控制面 API + 补投循环）
//   alert          一次性人类告警（deployer / 备份脚本 / 主机巡检直接调用）
//   probe          主机巡检（磁盘、Inode、TLS 证书临期）并派发告警
//   session        会话登记表管理子命令（register / advance / close / list）
//
// 退出码：
//   0  告警已送达或已落盘兜底（落盘将由守护循环补投）；会话操作成功
//   2  用法错误（flag 解析失败、未知子命令、非法 workflow-id）
//   3  载荷/schema 类非法：告警载荷（ERR_ALERT_SCHEMA / ERR_SCHEMA_STRICT）与会话
//      登记校验（unknown session / close 失败 / 登记字段非法）共用
//   4  配置非法或缺失（含控制面非回环绑定；Fail-Closed：不猜默认值继续跑）
//   5  落盘兜底亦失败（告警未被持久接受，调用方必须另行处置）

import (
	"context"
	"encoding/json"
	"flag"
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
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		usage(os.Stderr)
		return 2
	}
	log := newLogger(os.Stdout)
	// --config 可出现在任意位置；缺省从 $NOTIFIER_CONFIG 读取。
	configPath := os.Getenv("NOTIFIER_CONFIG")
	args, explicitCfg, err := extractFlag(args, "--config", "-config")
	if err != nil {
		fmt.Fprintf(os.Stderr, "notifier: %v\n", err)
		return 2
	}
	if explicitCfg != "" {
		configPath = explicitCfg
	}
	if len(args) == 0 {
		usage(os.Stderr)
		return 2
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "serve":
		return runServeCmd(configPath, log, rest)
	case "alert":
		return runAlertCmd(configPath, log, rest)
	case "drain-deployer":
		return runDrainDeployerCmd(configPath, log, rest)
	case "probe":
		return runProbeCmd(configPath, log, rest)
	case "session":
		return runSessionCmd(configPath, log, rest)
	case "help", "-h", "--help":
		usage(os.Stdout)
		return 0
	default:
		fmt.Fprintf(os.Stderr, "notifier: unknown subcommand %q\n", sub)
		usage(os.Stderr)
		return 2
	}
}

func usage(w io.Writer) {
	fmt.Fprint(w, `notifier — CI 事件唤醒器与旁路 AgentKit 独立人类告警器

Usage:
  notifier --config <path> serve
  notifier --config <path> alert --err-code CODE --summary TEXT [--severity SEV]
           --app-id ID --environment ENV [--release-id RID] [--flush-spool]
  notifier --config <path> drain-deployer --outbox FILE
  notifier --config <path> probe
  notifier --config <path> session register --session-id ID --repo-id N --pr-number N
           --head-sha SHA --workflow-id ID[,ID...] [--repo-full-name NAME]
  notifier --config <path> session advance --session-id ID --head-sha SHA
  notifier --config <path> session close --session-id ID
  notifier --config <path> session list

Severity: P0_CRITICAL | P1_HIGH | P2_WARN (缺省按 err_code 默认级别映射)
`)
}

func extractFlag(args []string, names ...string) (rest []string, value string, err error) {
	for i := 0; i < len(args); i++ {
		for _, n := range names {
			if args[i] == n {
				if i+1 >= len(args) {
					return nil, "", fmt.Errorf("%s requires a value", n)
				}
				return append(append([]string{}, args[:i]...), args[i+2:]...), args[i+1], nil
			}
			if strings.HasPrefix(args[i], n+"=") {
				v := strings.TrimPrefix(args[i], n+"=")
				return append(append([]string{}, args[:i]...), args[i+1:]...), v, nil
			}
		}
	}
	return args, "", nil
}

func newLogger(w io.Writer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
}

func signalContext(log *slog.Logger) (ctx context.Context, stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan os.Signal, 2)
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
	go func() {
		sig, ok := <-ch
		if ok {
			log.Info("signal received, shutting down", "signal", sig.String())
		}
		cancel()
	}()
	return ctx, func() {
		signal.Stop(ch)
		cancel()
	}
}

// mustLoadConfig 装载并做子命令级校验；失败统一退出码 4。
func mustLoadConfig(path string, mode func(*Config) error, log *slog.Logger) (*Config, int) {
	cfg, err := LoadConfig(path)
	if err != nil {
		log.Error("config load failed", "path", path, "error", err.Error())
		return nil, 4
	}
	if mode != nil {
		if err := mode(cfg); err != nil {
			log.Error("config validation failed", "error", err.Error())
			return nil, 4
		}
	}
	log.Debug("config loaded", "state_dir", cfg.StateDir)
	return cfg, 0
}

func runServeCmd(configPath string, log *slog.Logger, args []string) int {
	if len(args) != 0 {
		fmt.Fprintln(os.Stderr, "notifier serve: unexpected arguments")
		return 2
	}
	cfg, code := mustLoadConfig(configPath, (*Config).RequireServe, log)
	if cfg == nil {
		return code
	}
	ctx, stop := signalContext(log)
	defer stop()
	if err := RunServe(ctx, cfg, log); err != nil {
		log.Error("serve terminated", "error", err.Error())
		return 1
	}
	return 0
}

func runAlertCmd(configPath string, log *slog.Logger, args []string) int {
	fs := flag.NewFlagSet("alert", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var (
		errCode    = fs.String("err-code", "", "error code (required, maps to runbooks/<code>.md)")
		summary    = fs.String("summary", "", "human summary (required, redacted before send)")
		severity   = fs.String("severity", "", "P0_CRITICAL|P1_HIGH|P2_WARN (default: by err_code)")
		appID      = fs.String("app-id", "", "application id (required)")
		env        = fs.String("environment", "", "environment (required)")
		releaseID  = fs.String("release-id", "", "release id if applicable")
		ts         = fs.String("timestamp", "", "RFC3339 timestamp (default: now, UTC)")
		flushSpool = fs.Bool("flush-spool", false, "also drain spooled alerts after sending this one")
	)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, code := mustLoadConfig(configPath, (*Config).RequireChannels, log)
	if cfg == nil {
		return code
	}
	alert, err := NewAlert(AlertIntake{
		ErrCode:     *errCode,
		Summary:     *summary,
		Severity:    *severity,
		AppID:       *appID,
		Environment: *env,
		ReleaseID:   *releaseID,
		Timestamp:   *ts,
	})
	if err != nil {
		log.Error("invalid alert payload", "error", RedactText(err.Error()))
		return 3
	}
	alerter, err := NewAlerter(cfg, log)
	if err != nil {
		log.Error("alerter init failed", "error", err.Error())
		return 4
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	status, err := alerter.Dispatch(ctx, alert)
	if err != nil {
		log.Error("alert not durably accepted", "alert_id", alert.ID(), "status", status, "error", err.Error())
		return 5
	}
	if *flushSpool {
		sent, remaining, dead := alerter.DrainSpool(ctx)
		log.Info("spool drained", "sent", sent, "remaining", remaining, "dead", dead)
	}
	emitJSON(os.Stdout, map[string]string{"status": status, "alert_id": alert.ID(), "err_code": alert.ErrCode, "runbook_path": alert.RunbookPath})
	return 0
}

func runDrainDeployerCmd(configPath string, log *slog.Logger, args []string) int {
	fs := flag.NewFlagSet("drain-deployer", flag.ContinueOnError)
	path := fs.String("outbox", "", "absolute deployer alerts.jsonl path")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || !filepath.IsAbs(*path) {
		fmt.Fprintln(os.Stderr, "usage: notifier --config PATH drain-deployer --outbox ABSOLUTE_FILE")
		return 2
	}
	cfg, code := mustLoadConfig(configPath, (*Config).RequireChannels, log)
	if cfg == nil {
		return code
	}
	alerter, err := NewAlerter(cfg, log)
	if err != nil {
		log.Error("alerter init failed", "error", err.Error())
		return 4
	}
	ctx, stop := signalContext(log)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	// Retry existing entries first; a newly spooled line is retried on the next tick.
	sent, remaining, dead := alerter.DrainSpool(ctx)
	count, err := drainDeployerOutbox(ctx, *path, alerter.Dispatch)
	if err != nil {
		log.Error("deployer outbox drain failed", "error", RedactText(err.Error()))
		return 5
	}
	emitJSON(os.Stdout, map[string]int{"accepted": count, "resent": sent, "remaining": remaining, "dead": dead})
	return 0
}

func runProbeCmd(configPath string, log *slog.Logger, args []string) int {
	fs := flag.NewFlagSet("probe", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Bool("json", false, "output results as json (always json actually; kept for compatibility)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, code := mustLoadConfig(configPath, (*Config).RequireChannels, log)
	if cfg == nil {
		return code
	}
	alerter, err := NewAlerter(cfg, log)
	if err != nil {
		log.Error("alerter init failed", "error", err.Error())
		return 4
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	results, err := ProbeOnce(ctx, cfg, alerter, Statfs)
	if err != nil {
		log.Error("probe dispatch error", "error", RedactText(err.Error()))
		return 5
	}
	unhealthy := 0
	for _, r := range results {
		if !r.Healthy {
			unhealthy++
		}
	}
	emitJSON(os.Stdout, map[string]any{"results": results, "unhealthy": unhealthy})
	return 0
}

func runSessionCmd(configPath string, log *slog.Logger, args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "notifier session: missing action (register|advance|close|list)")
		return 2
	}
	action := args[0]
	switch action {
	case "list":
		cfg, code := mustLoadConfig(configPath, nil, log)
		if cfg == nil {
			return code
		}
		store, err := NewSessionStore(cfg.StateDir)
		if err != nil {
			log.Error("session store init failed", "error", err.Error())
			return 4
		}
		sessions, err := store.Snapshot()
		if err != nil {
			log.Error("session snapshot failed", "error", err.Error())
			return 5
		}
		for id, s := range sessions {
			s.HeadHistory = nil
			sessions[id] = s
		}
		emitJSON(os.Stdout, sessions)
		return 0
	case "register", "advance", "close":
	default:
		fmt.Fprintf(os.Stderr, "notifier session: unknown action %q\n", action)
		return 2
	}
	cfg, code := mustLoadConfig(configPath, nil, log)
	if cfg == nil {
		return code
	}
	store, err := NewSessionStore(cfg.StateDir)
	if err != nil {
		log.Error("session store init failed", "error", err.Error())
		return 4
	}
	switch action {
	case "register":
		fs := flag.NewFlagSet("session register", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		var (
			sessionID = fs.String("session-id", "", "agent session id")
			repoID    = fs.Int64("repo-id", 0, "github repository id")
			prNumber  = fs.Int("pr-number", 0, "managed pull request number")
			headSHA   = fs.String("head-sha", "", "latest commit head sha (40 hex)")
			workflow  = fs.String("workflow-id", "", "comma-separated managed CI workflow ids")
			repoName  = fs.String("repo-full-name", "", "owner/name for display")
		)
		if err := fs.Parse(args[1:]); err != nil {
			return 2
		}
		ids, err := parseWorkflowIDs(*workflow)
		if err != nil {
			fmt.Fprintf(os.Stderr, "notifier: %v\n", err)
			return 2
		}
		_, status, err := store.Upsert(SessionRegUpsert{
			SessionID:     *sessionID,
			RepoID:        *repoID,
			RepoFullName:  *repoName,
			PRNumber:      *prNumber,
			HeadSHA:       *headSHA,
			CIWorkflowIDs: ids,
		})
		if err != nil {
			log.Error("session register failed", "error", RedactText(err.Error()))
			fmt.Fprintf(os.Stderr, "notifier: %v\n", err)
			return 3
		}
		emitJSON(os.Stdout, map[string]string{"status": status, "session_id": *sessionID})
		return 0
	case "advance":
		fs := flag.NewFlagSet("session advance", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		var (
			sessionID = fs.String("session-id", "", "agent session id")
			headSHA   = fs.String("head-sha", "", "new head sha (40 hex)")
			workflow  = fs.String("workflow-id", "", "comma-separated managed CI workflow ids (optional refresh)")
			repoID    = fs.Int64("repo-id", 0, "github repository id (0 keeps current)")
			prNumber  = fs.Int("pr-number", 0, "managed pr number (0 keeps current)")
		)
		if err := fs.Parse(args[1:]); err != nil {
			return 2
		}
		snapshot, err := store.Snapshot()
		if err != nil {
			log.Error("session snapshot failed", "error", err.Error())
			return 5
		}
		cur, ok := snapshot[*sessionID]
		if !ok {
			fmt.Fprintf(os.Stderr, "notifier: unknown session %q\n", *sessionID)
			return 3
		}
		up := SessionRegUpsert{
			SessionID:     *sessionID,
			RepoID:        cur.RepoID,
			RepoFullName:  cur.RepoFullName,
			PRNumber:      cur.PRNumber,
			HeadSHA:       *headSHA,
			CIWorkflowIDs: cur.CIWorkflowIDs,
		}
		if *repoID != 0 {
			up.RepoID = *repoID
		}
		if *prNumber != 0 {
			up.PRNumber = *prNumber
		}
		if *workflow != "" {
			ids, err := parseWorkflowIDs(*workflow)
			if err != nil {
				fmt.Fprintf(os.Stderr, "notifier: %v\n", err)
				return 2
			}
			up.CIWorkflowIDs = ids
		}
		_, status, err := store.Upsert(up)
		if err != nil {
			log.Error("session advance failed", "error", RedactText(err.Error()))
			fmt.Fprintf(os.Stderr, "notifier: %v\n", err)
			return 3
		}
		emitJSON(os.Stdout, map[string]string{"status": status, "session_id": *sessionID, "head_sha": *headSHA})
		return 0
	case "close":
		fs := flag.NewFlagSet("session close", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		var sessionID = fs.String("session-id", "", "agent session id")
		if err := fs.Parse(args[1:]); err != nil {
			return 2
		}
		if err := store.Close(*sessionID); err != nil {
			log.Error("session close failed", "error", err.Error())
			fmt.Fprintf(os.Stderr, "notifier: %v\n", err)
			return 3
		}
		emitJSON(os.Stdout, map[string]string{"status": "closed", "session_id": *sessionID})
		return 0
	}
	return 2
}

func parseWorkflowIDs(s string) ([]int64, error) {
	if strings.TrimSpace(s) == "" {
		return nil, fmt.Errorf("workflow-id is required (comma-separated numeric ids)")
	}
	parts := strings.Split(s, ",")
	out := make([]int64, 0, len(parts))
	for _, p := range parts {
		v, err := strconv.ParseInt(strings.TrimSpace(p), 10, 64)
		if err != nil || v <= 0 {
			return nil, fmt.Errorf("invalid workflow id %q", strings.TrimSpace(p))
		}
		out = append(out, v)
	}
	return out, nil
}

func emitJSON(w io.Writer, v any) {
	enc := json.NewEncoder(w)
	_ = enc.Encode(v)
}
