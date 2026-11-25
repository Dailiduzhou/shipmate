// Command app 是标杆业务应用的同舟（Shipmate）运行时：
//
//	/app/app serve       业务 HTTP 服务（0.0.0.0:8080，严禁启动期 DDL）
//	/app/app healthcheck 容器自检（1.5s 超时探测本地 /readyz，免 curl/wget）
//	/app/app migrate     一次性受控迁移（expand-only，退出码 41/42/43/44/0）
//
// 三个子命令共用同一编译期身份注入（-ldflags -X 见 internal/version）。
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shipmate-demo/student-app/internal/config"
	"github.com/shipmate-demo/student-app/internal/dbpool"
	"github.com/shipmate-demo/student-app/internal/httpapi"
	"github.com/shipmate-demo/student-app/internal/migration"
	"github.com/shipmate-demo/student-app/internal/version"
)

// 与宿主模板（compose.slot.yaml / compose.migrate.yaml）约定的默认秘密路径。
const defaultPasswordFile = "/run/secrets/db_app_password"

func main() {
	if len(os.Args) < 2 {
		usage(os.Args[0])
		os.Exit(2)
	}
	var code int
	switch os.Args[1] {
	case "serve":
		code = runServe(os.Args[2:])
	case "healthcheck":
		code = runHealthcheck()
	case "migrate":
		code = runMigrate(os.Args[2:])
	case "-h", "--help", "help":
		usage(os.Args[0])
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand %q\n\n", os.Args[1])
		usage(os.Args[0])
		code = 2
	}
	os.Exit(code)
}

func usage(bin string) {
	fmt.Fprintf(os.Stderr, `usage:
  %s serve
  %s healthcheck
  %s migrate --migrations-dir DIR --target-version N --expected-tree-sha256 HEX --release-id ID
`, bin, bin, bin)
}

func newLogger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
}

// loadConfig 加载服务配置；任何缺失/非法都被视为硬失败。
func loadConfig() (*config.Config, string, error) {
	cfgPath, err := config.EnvConfigFile()
	if err != nil {
		return nil, "", err
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return nil, cfgPath, err
	}
	return cfg, cfgPath, nil
}

// readDBPassword 读取 DB_PASSWORD_FILE（缺省回退 /run/secrets/db_app_password；
// 迁移容器由模板显式注入 /run/secrets/db_migrator_password）。
func readDBPassword() (string, error) {
	p := os.Getenv("DB_PASSWORD_FILE")
	if p == "" {
		p = defaultPasswordFile
	}
	return config.ReadPasswordFile(p)
}

// runServe 启动业务服务并阻塞至优雅退出；返回进程退出码。
// 关键时序：draining(readyz 503) → 3s 摘流窗口 → Shutdown(22s) 排空在途 → pool.Close()。
func runServe(args []string) int {
	log := newLogger()
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprintln(os.Stderr, "usage: app serve (no flags)") }
	if err := fs.Parse(args); err != nil {
		return 2
	}

	cfg, cfgPath, err := loadConfig()
	if err != nil {
		log.Error("config error", "event", "config_error", "error_text", err.Error())
		return 1
	}
	password, err := readDBPassword()
	if err != nil {
		log.Error("config error", "event", "secret_error", "error_text", err.Error())
		return 1
	}

	// 启动连通性验证限时 10s，缺失配置/秘密/数据库都快速非零退出。
	bootCtx, cancelBoot := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelBoot()
	pool, err := dbpool.NewServePool(bootCtx, cfg, password)
	if err != nil {
		log.Error("database connect failed", "event", "db_connect_error",
			"host", cfg.DB.Host, "port", cfg.DB.Port, "dbname", cfg.DB.Name,
			"user", cfg.DB.ServeUser, "error_text", sanitize(err))
		return 1
	}
	defer pool.Close()

	api := httpapi.New(pool, httpapi.NewPGXStore(pool), log)
	srv := &http.Server{
		Addr:              "0.0.0.0:8080",
		Handler:           api.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ln, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		log.Error("listen failed", "event", "listen_error", "addr", srv.Addr, "error_text", err.Error())
		return 1
	}

	log.Info("serve started", "event", "serve_start",
		"app_id", version.Current().AppID,
		"addr", srv.Addr,
		"config_file", cfgPath,
		"db_host", cfg.DB.Host, "db_port", cfg.DB.Port, "db_name", cfg.DB.Name, "db_user", cfg.DB.ServeUser)

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)

	select {
	case err := <-serveErr:
		// 非信号导致的监听失败（端口被占/监听器异常）。
		log.Error("http serve error", "event", "serve_error", "error_text", err.Error())
		return 1
	case <-sigCh:
		// GracefulShutdown 阻塞至在途请求排空完成后才返回，随后的 pool.Close 不会击穿在途请求。
		if err := api.GracefulShutdown(context.Background(), srv, 3*time.Second); err != nil {
			log.Error("graceful shutdown error", "event", "shutdown_error", "error_text", err.Error())
			return 1
		}
	}
	log.Info("serve stopped cleanly", "event", "shutdown_complete")
	return 0
}

// runHealthcheck 以 1.5s 超时探测本地 /readyz；2xx 退出 0，否则退出 1。
func runHealthcheck() int {
	client := &http.Client{Timeout: 1500 * time.Millisecond}
	resp, err := client.Get("http://127.0.0.1:8080/readyz")
	if err != nil {
		fmt.Fprintf(os.Stderr, "healthcheck error: %v\n", err)
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		fmt.Fprintf(os.Stderr, "healthcheck not ready: status %d\n", resp.StatusCode)
		return 1
	}
	fmt.Println(`{"check":"readyz","status":"ok"}`)
	return 0
}

// runMigrate 解析参数并驱动迁移流水线，返回契约退出码（41/42/43/44/0/2）。
func runMigrate(args []string) int {
	fs := flag.NewFlagSet("migrate", flag.ExitOnError)
	migrationsDir := fs.String("migrations-dir", "", "migration directory (default /app/migrations)")
	targetVersion := fs.String("target-version", "", "target schema version")
	expectedTree := fs.String("expected-tree-sha256", "", "expected sha256 of the migration bundle tree")
	releaseID := fs.String("release-id", "", "release id recorded into schema_migrations")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	log := newLogger()

	switch {
	case *targetVersion == "":
		fmt.Fprintln(os.Stderr, "--target-version is required")
		return 2
	case *releaseID == "":
		fmt.Fprintln(os.Stderr, "--release-id is required")
		return 2
	case *migrationsDir == "":
		fmt.Fprintln(os.Stderr, "--migrations-dir is required")
		return 2
	}
	target, err := migration.ParseTargetVersion(*targetVersion)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 2
	}
	if len(*expectedTree) != 64 {
		fmt.Fprintln(os.Stderr, "--expected-tree-sha256 must be a 64-hex sha256")
		return 2
	}

	cfg, _, err := loadConfig()
	if err != nil {
		log.Error("config error", "event", "config_error", "error_text", err.Error())
		fmt.Fprintf(os.Stderr, "ERR_MIGRATION_DB_UNAVAILABLE: %v\n", err)
		return migration.ExitDBUnavailable
	}
	password, err := readDBPassword()
	if err != nil {
		log.Error("config error", "event", "secret_error", "error_text", err.Error())
		fmt.Fprintf(os.Stderr, "ERR_MIGRATION_DB_UNAVAILABLE: %v\n", err)
		return migration.ExitDBUnavailable
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	return migration.Run(ctx, migration.Options{
		MigrationsDir:      *migrationsDir,
		TargetVersion:      target,
		ExpectedTreeSHA256: *expectedTree,
		ReleaseID:          *releaseID,
		Connect: func(ctx context.Context) (*pgx.Conn, error) {
			return dbpool.DialMigrator(ctx, cfg, password)
		},
		Log: log,
	})
}

// sanitize 清洗错误文本中的秘密形态（密码绝不经日志边界外泄）。
// pgx 在构建配置阶段不接触密码（见 internal/dbpool 无密码 DSN 策略），此处为纵深红线。
func sanitize(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if i := strings.Index(msg, "password="); i >= 0 {
		msg = msg[:i] + "password=[REDACTED]"
	}
	if len(msg) > 300 {
		msg = msg[:300] + "...(truncated)"
	}
	return msg
}
