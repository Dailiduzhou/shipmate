package main

// dedup.go — X-GitHub-Delivery UUID 持久化去重表：追加写 + fsync 原子落盘，
// 重启加载，超龄（7 天）启动时裁剪重写。重复投递幂等返回 200 OK 不重复入队。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const dedupMaxAgeDays = 7

type dedupEntry struct {
	ID    string `json:"id"`
	Event string `json:"event,omitempty"`
	Unix  int64  `json:"unix"`
}

type DedupStore struct {
	mu      sync.Mutex
	path    string
	seen    map[string]dedupEntry
	maxAge  int64
	nowFunc func() time.Time
}

func NewDedupStore(stateDir string) (*DedupStore, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}
	d := &DedupStore{
		path:    filepath.Join(stateDir, "deliveries.jsonl"),
		seen:    map[string]dedupEntry{},
		maxAge:  dedupMaxAgeDays * 86400,
		nowFunc: time.Now,
	}
	if err := d.load(); err != nil {
		return nil, err
	}
	return d, nil
}

func (d *DedupStore) load() error {
	raw, err := os.ReadFile(d.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	now := d.nowFunc().Unix()
	keep := make([]dedupEntry, 0, len(d.seen))
	for _, line := range splitLines(raw) {
		var e dedupEntry
		if json.Unmarshal(line, &e) != nil || e.ID == "" {
			continue // 损坏行跳过（半行由追加失败造成）
		}
		if now-e.Unix > d.maxAge {
			continue
		}
		d.seen[e.ID] = e
		keep = append(keep, e)
	}
	if len(keep) != countLines(raw) {
		// 启动裁剪重写（原子替换）。
		var data []byte
		for _, e := range keep {
			data = append(data, mustJSONLine(e)...)
		}
		if len(data) > 0 {
			return AtomicWriteFile(d.path, data, 0o600)
		}
		return os.Remove(d.path) // 全部超龄
	}
	return nil
}

// Record 登记投递：已存在返回 dup=true；新投递原子落盘（append + fsync）。
func (d *DedupStore) Record(id, eventType string) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.seen[id]; ok {
		return true, nil
	}
	e := dedupEntry{ID: id, Event: eventType, Unix: d.nowFunc().Unix()}
	if err := AppendFileSync(d.path, mustJSONLine(e), 0o600); err != nil {
		return false, err
	}
	d.seen[id] = e
	return false, nil
}

func mustJSONLine(v any) []byte {
	raw, _ := json.Marshal(v)
	return append(raw, '\n')
}

func splitLines(raw []byte) [][]byte {
	var out [][]byte
	start := 0
	for i := 0; i < len(raw); i++ {
		if raw[i] == '\n' {
			if i > start {
				out = append(out, raw[start:i])
			}
			start = i + 1
		}
	}
	if start < len(raw) {
		out = append(out, raw[start:])
	}
	return out
}

func countLines(raw []byte) int {
	n := 0
	for _, l := range splitLines(raw) {
		_ = l
		n++
	}
	return n
}
