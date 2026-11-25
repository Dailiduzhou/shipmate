package main

// spool.go — 告警落盘兜底与唤醒重试队列：全部文件操作均原子写/原子重写。

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// AlertSpool 落盘告警目录（每告警一个 JSON 文件，创建即确定名，天然免锁竞争）。
type AlertSpool struct {
	dir     string
	deadDir string
}

type SpoolItem struct {
	Name  string `json:"name"`
	Alert *Alert `json:"alert"`
}

// Put 落盘一条告警（原子写，幂等覆盖不重名文件）。
func (s *AlertSpool) Put(a *Alert) error {
	name := fmt.Sprintf("alert-%d-%d.json", time.Now().UnixNano(), os.Getpid())
	data, err := json.Marshal(a)
	if err != nil {
		return err
	}
	return AtomicWriteFile(filepath.Join(s.dir, name), data, 0o600)
}

// List 列出全部落盘告警（按文件名升序 = 创建时间序）。
func (s *AlertSpool) List() ([]SpoolItem, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	var items []SpoolItem
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), "alert-") || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(s.dir, e.Name()))
		if err != nil {
			continue
		}
		var a Alert
		if err := json.Unmarshal(raw, &a); err != nil {
			// 单条损坏不阻断整体补投（其余告警仍必达）。
			continue
		}
		items = append(items, SpoolItem{Name: e.Name(), Alert: &a})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	return items, nil
}

func (s *AlertSpool) Remove(item SpoolItem) error {
	return os.Remove(filepath.Join(s.dir, item.Name))
}

// MoveDead 超龄转 dead-letter 目录（仍保留原文供人工补发）。
func (s *AlertSpool) MoveDead(item SpoolItem) error {
	raw, err := os.ReadFile(filepath.Join(s.dir, item.Name))
	if err != nil {
		return err
	}
	if err := AtomicWriteFile(filepath.Join(s.deadDir, item.Name), raw, 0o600); err != nil {
		return err
	}
	return os.Remove(filepath.Join(s.dir, item.Name))
}

// WakeTask 待补投的 CI 失败唤醒任务。
type WakeTask struct {
	CreatedUnix   int64       `json:"created_unix"`
	NextRetryUnix int64       `json:"next_retry_unix"`
	Attempts      int         `json:"attempts"`
	LastError     string      `json:"last_error,omitempty"`
	Request       WakeRequest `json:"request"`
}

// WakeQueue 唤醒重试队列（单文件全量重写，serve 守护独占写入；崩溃后从文件恢复）。
type WakeQueue struct {
	path     string
	deadPath string
	mu       sync.Mutex
	tasks    []WakeTask
}

func NewWakeQueue(stateDir string) (*WakeQueue, error) {
	q := &WakeQueue{path: filepath.Join(stateDir, "wake-queue.json"), deadPath: filepath.Join(stateDir, "wake-dead.jsonl")}
	raw, err := os.ReadFile(q.path)
	if err != nil {
		if os.IsNotExist(err) {
			return q, nil
		}
		return nil, err
	}
	_ = json.Unmarshal(raw, &q.tasks) // 损坏文件视为空队列并会在下次重写收敛
	return q, nil
}

func (q *WakeQueue) Push(t WakeTask) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.tasks = append(q.tasks, t)
	return q.persistLocked()
}

func (q *WakeQueue) Snapshot() []WakeTask {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]WakeTask, len(q.tasks))
	copy(out, q.tasks)
	return out
}

func (q *WakeQueue) Set(tasks []WakeTask) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.tasks = tasks
	return q.persistLocked()
}

func (q *WakeQueue) persistLocked() error {
	raw, err := json.Marshal(q.tasks)
	if err != nil {
		return err
	}
	return AtomicWriteFile(q.path, raw, 0o600)
}

// AppendDead 追加唤醒预算耗尽流水（deak-letter 审计线索）。
func (q *WakeQueue) AppendDead(t WakeTask, reason string) error {
	raw, err := json.Marshal(map[string]any{"task": t, "reason": reason, "ts": NowRFC3339()})
	if err != nil {
		return err
	}
	return AppendFileSync(q.deadPath, append(raw, '\n'), 0o600)
}
