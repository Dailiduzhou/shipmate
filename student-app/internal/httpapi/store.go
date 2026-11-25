package httpapi

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Store 是业务存储契约：pgxStore 为生产实现，测试注入内联桩覆盖 HTTP 层逻辑。
type Store interface {
	// CreateTask 创建任务并返回完整对象（ID 由数据库生成）。
	CreateTask(ctx context.Context, title string, priority int) (Task, error)
	// ListTasks 按 ID 倒序列出；priority 为 nil 时不过滤。
	ListTasks(ctx context.Context, limit int, priority *int) ([]Task, error)
	// GetTask 按 ID 查找；found=false 表示不存在（非错误）。
	GetTask(ctx context.Context, id int64) (Task, bool, error)
	// UpdateTask 局部更新（COALESCE 语义）；found=false 表示不存在。
	UpdateTask(ctx context.Context, id int64, done *bool, priority *int) (Task, bool, error)
	// DeleteTask 删除；found=false 表示不存在。
	DeleteTask(ctx context.Context, id int64) (bool, error)
	// SmokeProbe 在单事务内完成 INSERT -> SELECT -> DELETE 唯一探针闭环。
	SmokeProbe(ctx context.Context, probeID string) error
}

// ErrStoreUnavailable 表示底层连接池不可用（供宿主/测试断言使用）。
var ErrStoreUnavailable = errors.New("store unavailable")

// pgxStore 是基于 *pgxpool.Pool 的生产实现。
type pgxStore struct {
	pool *pgxpool.Pool
}

// NewPGXStore 用 app_rw 连接池构造 Store。
func NewPGXStore(pool *pgxpool.Pool) Store { return &pgxStore{pool: pool} }

const taskColumns = "id, title, done, priority, created_at, updated_at"

func scanTask(row pgx.Row) (Task, error) {
	var t Task
	err := row.Scan(&t.ID, &t.Title, &t.Done, &t.Priority, &t.CreatedAt, &t.UpdatedAt)
	return t, err
}

func (s *pgxStore) CreateTask(ctx context.Context, title string, priority int) (Task, error) {
	row := s.pool.QueryRow(ctx,
		`INSERT INTO tasks (title, priority) VALUES ($1, $2) RETURNING `+taskColumns,
		title, priority)
	t, err := scanTask(row)
	if err != nil {
		return Task{}, fmt.Errorf("insert task: %w", err)
	}
	return t, nil
}

func (s *pgxStore) ListTasks(ctx context.Context, limit int, priority *int) ([]Task, error) {
	sql := `SELECT ` + taskColumns + ` FROM tasks`
	args := []any{}
	if priority != nil {
		args = append(args, *priority)
		sql += fmt.Sprintf(" WHERE priority = $%d", len(args))
	}
	args = append(args, limit)
	sql += fmt.Sprintf(" ORDER BY id DESC LIMIT $%d", len(args))
	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("list tasks: %w", err)
	}
	defer rows.Close()
	items := []Task{}
	for rows.Next() {
		var t Task
		if err := rows.Scan(&t.ID, &t.Title, &t.Done, &t.Priority, &t.CreatedAt, &t.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan task: %w", err)
		}
		items = append(items, t)
	}
	return items, rows.Err()
}

func (s *pgxStore) GetTask(ctx context.Context, id int64) (Task, bool, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+taskColumns+` FROM tasks WHERE id = $1`, id)
	t, err := scanTask(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Task{}, false, nil
	}
	if err != nil {
		return Task{}, false, fmt.Errorf("get task: %w", err)
	}
	return t, true, nil
}

func (s *pgxStore) UpdateTask(ctx context.Context, id int64, done *bool, priority *int) (Task, bool, error) {
	// COALESCE(null, 列) = 局部更新语义；指针 nil 序列化为 NULL。
	row := s.pool.QueryRow(ctx,
		`UPDATE tasks
		    SET done       = COALESCE($1, done),
		        priority    = COALESCE($2, priority),
		        updated_at  = NOW()
		  WHERE id = $3
		  RETURNING `+taskColumns,
		done, priority, id)
	t, err := scanTask(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Task{}, false, nil
	}
	if err != nil {
		return Task{}, false, fmt.Errorf("update task: %w", err)
	}
	return t, true, nil
}

func (s *pgxStore) DeleteTask(ctx context.Context, id int64) (bool, error) {
	ct, err := s.pool.Exec(ctx, `DELETE FROM tasks WHERE id = $1`, id)
	if err != nil {
		return false, fmt.Errorf("delete task: %w", err)
	}
	return ct.RowsAffected() == 1, nil
}

// SmokeProbe 单事务闭环：INSERT 探针 → 确认唯一行 → DELETE 清理 → 提交。
// 任一步失败整体回滚，确保 smoke_probes 不残留数据（宿主槽位探活可高频调用）。
func (s *pgxStore) SmokeProbe(ctx context.Context, probeID string) error {
	return s.pool.AcquireFunc(ctx, func(c *pgxpool.Conn) error {
		tx, err := c.Begin(ctx)
		if err != nil {
			return fmt.Errorf("smoke begin: %w", err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck // Commit 后为 no-op

		if _, err := tx.Exec(ctx,
			`INSERT INTO smoke_probes (probe_id) VALUES ($1)`, probeID); err != nil {
			return fmt.Errorf("smoke insert: %w", err)
		}
		var n int
		if err := tx.QueryRow(ctx,
			`SELECT count(*) FROM smoke_probes WHERE probe_id = $1`, probeID).Scan(&n); err != nil || n != 1 {
			return fmt.Errorf("smoke verify: probe not uniquely visible")
		}
		ct, err := tx.Exec(ctx, `DELETE FROM smoke_probes WHERE probe_id = $1`, probeID)
		if err != nil {
			return fmt.Errorf("smoke delete: %w", err)
		}
		if ct.RowsAffected() != 1 {
			return fmt.Errorf("smoke delete: expected 1 row affected")
		}
		return tx.Commit(ctx)
	})
}
