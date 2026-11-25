// Package dbpool 构建 pgx 连接对象。
// 关键纪律：密码只从 config.ReadPasswordFile 注入内存，绝不进入任何 DSN 字符串、
// 日志、错误文本或缓存键——解析阶段使用无密码 DSN，解析成功后再覆写 Password 字段。
package dbpool

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shipmate-demo/student-app/internal/config"
)

// noPasswordDSN 构造不含任何秘密的 DSN（仅用于 ParseConfig）。
func noPasswordDSN(cfg *config.Config, user, extra string) string {
	dsn := fmt.Sprintf("host=%s port=%d dbname=%s user=%s sslmode=%s application_name=student-app",
		cfg.DB.Host, cfg.DB.Port, cfg.DB.Name, user, cfg.DB.SSLMode)
	if extra != "" {
		dsn += " " + extra
	}
	return dsn
}

// NewServePool 为 serve 构建 app_rw 连接池，并完成首次连通性验证。
func NewServePool(ctx context.Context, cfg *config.Config, password string) (*pgxpool.Pool, error) {
	// connect_timeout=5s 保证就绪探活与启动失败快速反馈。
	pc, err := pgxpool.ParseConfig(noPasswordDSN(cfg, cfg.DB.ServeUser, "connect_timeout=5"))
	if err != nil {
		return nil, fmt.Errorf("parse pool config: %w", err)
	}
	pc.ConnConfig.Password = password
	pc.MinConns = 1
	pc.MaxConns = 4
	pc.MaxConnLifetime = 30 * time.Minute
	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

// DialMigrator 为 migrate 构建 app_migrator 专用连接。
// 使用 simple protocol：单文件多语句 .up.sql 无需拆分即可整体执行。
func DialMigrator(ctx context.Context, cfg *config.Config, password string) (*pgx.Conn, error) {
	cc, err := pgx.ParseConfig(noPasswordDSN(cfg, cfg.DB.MigrateUser, "connect_timeout=10"))
	if err != nil {
		return nil, fmt.Errorf("parse migrator config: %w", err)
	}
	cc.Password = password
	cc.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	conn, err := pgx.ConnectConfig(ctx, cc)
	if err != nil {
		return nil, err
	}
	return conn, nil
}
