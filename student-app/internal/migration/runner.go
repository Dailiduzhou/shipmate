package migration

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// 退出码契约（与 student-app/AGENTS.md、implementation.md 错误码字典逐字对齐）。
const (
	ExitBundleMismatch = 41 // ERR_MIGRATION_BUNDLE_MISMATCH
	ExitLockBusy       = 42 // ERR_MIGRATION_LOCK_BUSY
	ExitDriftOrTamper  = 43 // ERR_MIGRATION_DRIFT_OR_TAMPER
	ExitSQLFailed      = 44 // ERR_MIGRATION_SQL_FAILED
	// 连接/会话失败不属于 41-44 语义域，使用独立退出码 2（ERR_MIGRATION_DB_UNAVAILABLE）。
	ExitDBUnavailable = 2

	// advisoryLockKey 是全库唯一的咨询锁键（Deployer 与迁移容器共用同一约定）。
	advisoryLockKey = 78291045
	// advisoryLockPoll 是 pg_try_advisory_lock 的轮询间隔（总上限固定 5s）。
	advisoryLockPoll = 400 * time.Millisecond
)

// Options 是 /app/app migrate 的全部入参（均必填）。
type Options struct {
	MigrationsDir      string
	TargetVersion      int64
	ExpectedTreeSHA256 string
	ReleaseID          string
	Connect            func(ctx context.Context) (*pgx.Conn, error)
	Log                *slog.Logger
}

// Run 执行完整迁移流水线；返回进程退出码。
// 流水线：树校验(41) → 连接+会话超时(2) → 咨询锁(42) → 历史核验(43) → 执行(44) → 零操作(0)。
func Run(ctx context.Context, opts Options) int {
	log := opts.Log

	// -- 步骤 1：树哈希校验（纯文件系统，不触及数据库） --
	files, err := LoadFiles(opts.MigrationsDir)
	if err != nil {
		log.Error("migration bundle mismatch", "err_code", "ERR_MIGRATION_BUNDLE_MISMATCH", "error_text", redactErr(err))
		fmt.Fprintf(os.Stderr, "ERR_MIGRATION_BUNDLE_MISMATCH: %v\n", redactErr(err))
		return ExitBundleMismatch
	}
	expected := strings.ToLower(strings.TrimSpace(opts.ExpectedTreeSHA256))
	tree := TreeSHA256(files)
	if !strings.EqualFold(expected, tree) {
		log.Error("migration bundle mismatch",
			"err_code", "ERR_MIGRATION_BUNDLE_MISMATCH", "expected", expected, "actual", tree)
		fmt.Fprintf(os.Stderr, "ERR_MIGRATION_BUNDLE_MISMATCH: expected tree %s but got %s\n", expected, tree)
		return ExitBundleMismatch
	}
	if len(files) > 0 && opts.TargetVersion > files[len(files)-1].Version {
		log.Error("migration target exceeds bundle contents",
			"err_code", "ERR_MIGRATION_BUNDLE_MISMATCH",
			"target_version", opts.TargetVersion, "bundle_max", files[len(files)-1].Version)
		fmt.Fprintf(os.Stderr, "ERR_MIGRATION_BUNDLE_MISMATCH: target %d > bundle max %d\n",
			opts.TargetVersion, files[len(files)-1].Version)
		return ExitBundleMismatch
	}

	// -- 步骤 2：连接 + 会话级硬超时 --
	if opts.Connect == nil {
		fmt.Fprintln(os.Stderr, "ERR_MIGRATION_DB_UNAVAILABLE: no connect function provided")
		return ExitDBUnavailable
	}
	conn, err := opts.Connect(ctx)
	if err != nil {
		log.Error("migrator db connect failed", "err_code", "ERR_MIGRATION_DB_UNAVAILABLE", "error_text", redactErr(err))
		fmt.Fprintf(os.Stderr, "ERR_MIGRATION_DB_UNAVAILABLE: %v\n", redactErr(err))
		return ExitDBUnavailable
	}
	defer conn.Close(context.Background()) //nolint:errcheck // 进程退出前尽力关闭

	sessSQL := "SET lock_timeout = '5s'; SET statement_timeout = '30s'; SET idle_in_transaction_session_timeout = '15s';"
	if _, err := conn.Exec(ctx, sessSQL); err != nil {
		log.Error("migrator session timeout setup failed",
			"err_code", "ERR_MIGRATION_DB_UNAVAILABLE", "error_text", redactErr(err))
		fmt.Fprintf(os.Stderr, "ERR_MIGRATION_DB_UNAVAILABLE: set session timeouts: %v\n", redactErr(err))
		return ExitDBUnavailable
	}

	// -- 步骤 3：咨询锁轮询（上限 5s） --
	if !acquireAdvisoryLock(ctx, conn) {
		log.Error("migration advisory lock busy",
			"err_code", "ERR_MIGRATION_LOCK_BUSY", "lock_key", advisoryLockKey)
		fmt.Fprintln(os.Stderr, "ERR_MIGRATION_LOCK_BUSY: pg_try_advisory_lock(78291045) not acquired within 5s")
		return ExitLockBusy
	}
	defer releaseAdvisoryLock(ctx, conn)

	// -- 步骤 4：历史核验（漂移 / 篡改 / 目标倒退 / 断号） --
	current, err := verifyHistory(ctx, conn, files, opts.TargetVersion)
	if err != nil {
		log.Error("migration drift or tamper detected",
			"err_code", "ERR_MIGRATION_DRIFT_OR_TAMPER", "error_text", redactErr(err))
		fmt.Fprintf(os.Stderr, "ERR_MIGRATION_DRIFT_OR_TAMPER: %v\n", redactErr(err))
		return ExitDriftOrTamper
	}
	log.Info("migration history verified", "current_version", current, "target_version", opts.TargetVersion)

	// -- 步骤 5：按序执行 (current, target]，每文件独立事务 --
	applied := 0
	for _, f := range files {
		if f.Version <= current || f.Version > opts.TargetVersion {
			continue
		}
		start := time.Now()
		if err := applyFile(ctx, conn, f, opts.ReleaseID); err != nil {
			log.Error("migration sql failed",
				"err_code", "ERR_MIGRATION_SQL_FAILED",
				"migration_name", f.NameWithoutExt(), "error_text", redactErr(err))
			fmt.Fprintf(os.Stderr, "ERR_MIGRATION_SQL_FAILED: %s: %v\n", f.Name, redactErr(err))
			return ExitSQLFailed
		}
		applied++
		log.Info("migration applied",
			"migration_name", f.NameWithoutExt(),
			"version", f.Version,
			"execution_ms", time.Since(start).Milliseconds(),
			"release_id", opts.ReleaseID)
	}
	if applied == 0 {
		log.Info("migration no-op",
			"current_version", current, "target_version", opts.TargetVersion,
			"release_id", opts.ReleaseID, "tree_sha256", tree)
	}
	return 0
}

func acquireAdvisoryLock(ctx context.Context, conn *pgx.Conn) bool {
	deadline := time.Now().Add(5 * time.Second)
	for {
		var ok bool
		if err := conn.QueryRow(ctx,
			fmt.Sprintf("SELECT pg_try_advisory_lock(%d)", advisoryLockKey)).Scan(&ok); err == nil && ok {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(advisoryLockPoll):
		}
	}
}

func releaseAdvisoryLock(ctx context.Context, conn *pgx.Conn) {
	if _, err := conn.Exec(ctx, fmt.Sprintf("SELECT pg_advisory_unlock(%d)", advisoryLockKey)); err != nil {
		// 释放失败仅留痕：进程退出断开会话，PostgreSQL 自动回收该会话级咨询锁。
		fmt.Fprintf(os.Stderr, "WARN: pg_advisory_unlock: %v\n", err)
	}
}

// verifyHistory 建立/核验 schema_migrations 并返回 current version。
// 拒绝：bundle 缺失已记录版本、checksum 漂移、断号前缀、历史超出目标版本。
func verifyHistory(ctx context.Context, conn *pgx.Conn, files []File, target int64) (int64, error) {
	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version       BIGINT PRIMARY KEY,
		name          TEXT NOT NULL,
		checksum      CHAR(64) NOT NULL,
		release_id    TEXT NOT NULL,
		execution_ms  INTEGER NOT NULL,
		applied_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`); err != nil {
		return 0, fmt.Errorf("ensure schema_migrations: %w", err)
	}

	rows, err := conn.Query(ctx, `SELECT version, checksum FROM schema_migrations ORDER BY version`)
	if err != nil {
		return 0, fmt.Errorf("read schema_migrations: %w", err)
	}
	defer rows.Close()

	applied := make(map[int64]bool)
	byVersion := make(map[int64]File, len(files))
	for _, f := range files {
		byVersion[f.Version] = f
	}

	var current int64
	for rows.Next() {
		var version int64
		var checksum string
		if err := rows.Scan(&version, &checksum); err != nil {
			return 0, fmt.Errorf("scan schema_migrations: %w", err)
		}
		f, ok := byVersion[version]
		if !ok {
			return 0, fmt.Errorf("recorded version %d is missing from image bundle", version)
		}
		if strings.TrimSpace(checksum) != f.Checksum {
			return 0, fmt.Errorf("checksum drift at version %d (%s)", version, f.NameWithoutExt())
		}
		applied[version] = true
		current = version
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("iterate schema_migrations: %w", err)
	}

	// 已应用集合必须恰为 bundle 中 <= current 的严格前缀（无洞）。
	for _, f := range files {
		if f.Version > current {
			break
		}
		if !applied[f.Version] {
			return 0, fmt.Errorf("history gap: version %d (%s) recorded as applied but missing", f.Version, f.NameWithoutExt())
		}
	}
	if current > target {
		return 0, fmt.Errorf("current version %d exceeds target version %d", current, target)
	}
	return current, nil
}

// applyFile 在单文件独立事务内执行迁移并登记 schema_migrations，失败自动回滚当前文件。
func applyFile(ctx context.Context, conn *pgx.Conn, f File, releaseID string) error {
	start := time.Now()
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // Commit 后为显式 no-op

	if _, err := tx.Exec(ctx, string(f.Content)); err != nil {
		return fmt.Errorf("apply %s: %w", f.NameWithoutExt(), err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO schema_migrations (version, name, checksum, release_id, execution_ms)
		 VALUES ($1, $2, $3, $4, $5)`,
		f.Version, f.NameWithoutExt(), f.Checksum, releaseID,
		int(time.Since(start).Milliseconds()),
	); err != nil {
		return fmt.Errorf("record %s into schema_migrations: %w", f.NameWithoutExt(), err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit %s: %w", f.NameWithoutExt(), err)
	}
	return nil
}

// redactErr 清洗错误文本中的密码形态并截断超长输出（严禁秘密原文进入日志）。
func redactErr(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if i := strings.Index(msg, "password="); i >= 0 {
		msg = msg[:i] + "password=[REDACTED]"
	}
	if len(msg) > 400 {
		msg = msg[:400] + "...(truncated)"
	}
	return msg
}

// ParseTargetVersion 解析 --target-version（必须为非负十进制整数）。
func ParseTargetVersion(s string) (int64, error) {
	v, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("invalid --target-version %q", s)
	}
	return v, nil
}
