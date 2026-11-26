// Package events 提供 deploy-events.jsonl 与 timings.json 的结构化事件写入器，
// 以及全局标准错误码字典、严重级别与排障手册路径绑定。
//
// 事件行结构（与 internal/schema 的 deploy-event Schema 同一契约）：
//
//	{"timestamp","release_id","step","status","duration_ms","err_code","message"}
//
// success 事件 err_code 必为空、failure 事件 err_code 必非空；写入器在落盘前
// 强制该约束，避免调用方遗漏。timings.json 为事件流的聚合视图，每次 Emit 后
// 原子更新（AtomicWriteFile），供验收计时断言直读。
package events

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"
)

// Writer 持续追加事件行并维护 timings.json 聚合视图。
type Writer struct {
	mu          sync.Mutex
	path        string // deploy-events.jsonl
	timingsPath string // timings.json；可为空（禁用聚合）
	f           *os.File
	timings     TimingsDoc
	now         func() time.Time
}

// Event 是 deploy-events.jsonl 单行事件（字段顺序与 PRD §8.4 示例一致）。
type Event struct {
	Timestamp  string `json:"timestamp"`
	ReleaseID  string `json:"release_id"`
	Step       string `json:"step"`
	Status     string `json:"status"`
	DurationMS int64  `json:"duration_ms"`
	ErrCode    string `json:"err_code"`
	Message    string `json:"message"`
}

// StepTiming 是单步骤在 timings.json 中的聚合条目。
type StepTiming struct {
	Step       string `json:"step"`
	DurationMS int64  `json:"duration_ms"`
	Status     string `json:"status"`
	ErrCode    string `json:"err_code"`
	Count      int64  `json:"count"`
	LastAt     string `json:"last_at"`
}

// ReleaseTiming 是单次发布的计时聚合。
type ReleaseTiming struct {
	ReleaseID    string                 `json:"release_id"`
	Generation   int64                  `json:"generation,omitempty"`
	FirstEventAt string                 `json:"first_event_at"`
	LastEventAt  string                 `json:"last_event_at"`
	WallMS       int64                  `json:"wall_ms"`
	TotalStepMS  int64                  `json:"total_step_ms"`
	FailureCount int64                  `json:"failure_count"`
	Steps        map[string]*StepTiming `json:"steps"`
}

// TimingsDoc 是 timings.json 文件结构。
type TimingsDoc struct {
	SchemaVersion int                       `json:"schema_version"`
	UpdatedAt     string                    `json:"updated_at"`
	Releases      map[string]*ReleaseTiming `json:"releases"`
}

const maxMessageLen = 1024

var stepRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// releaseIDRe 与 internal/schema 的 $defs.release_id 模式一致。
var releaseIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}$`)

// Open 打开事件写入器：eventsPath 必填；timingsPath 为空时禁用聚合视图。
// 已存在的 timings.json 会被载入以继续累计；损坏则直接以错误拒绝（Fail-Closed）。
func Open(eventsPath, timingsPath string) (*Writer, error) {
	if eventsPath == "" {
		return nil, fmt.Errorf("events: Open: events path required")
	}
	if err := os.MkdirAll(filepath.Dir(eventsPath), 0o755); err != nil {
		return nil, fmt.Errorf("events: create events dir: %w", err)
	}
	f, err := os.OpenFile(eventsPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("events: open %s: %w", eventsPath, err)
	}
	w := &Writer{path: eventsPath, timingsPath: timingsPath, f: f, now: time.Now}
	w.timings = TimingsDoc{SchemaVersion: 1, Releases: map[string]*ReleaseTiming{}}
	if timingsPath != "" {
		if data, err := os.ReadFile(timingsPath); err == nil && len(data) > 0 {
			if err := json.Unmarshal(data, &w.timings); err != nil {
				f.Close()
				return nil, fmt.Errorf("events: timings %s corrupt: %w", timingsPath, err)
			}
			if w.timings.Releases == nil {
				w.timings.Releases = map[string]*ReleaseTiming{}
			}
			w.timings.SchemaVersion = 1
		} else if err != nil && !os.IsNotExist(err) {
			f.Close()
			return nil, fmt.Errorf("events: read timings: %w", err)
		}
	}
	return w, nil
}

// EmitStep 是 Emit 的便捷封装：自动生成 UTC 时间戳并校验约束。
func (w *Writer) EmitStep(releaseID, step, status string, duration time.Duration, errCode, message string) error {
	return w.Emit(Event{
		ReleaseID:  releaseID,
		Step:       step,
		Status:     status,
		DurationMS: duration.Milliseconds(),
		ErrCode:    errCode,
		Message:    message,
	})
}

// Emit 校验并追加事件行（写入后强制 fsync），随后原子更新 timings.json。
// 校验规则（与 deploy-event Schema 一致）：step 形如 ^[a-z][a-z0-9_]{0,63}$；
// status ∈ {success,failure}；success.err_code 必空、failure.err_code 必非空；
// message ≤ 1024 字节。
func (w *Writer) Emit(e Event) error {
	if e.Timestamp == "" {
		e.Timestamp = w.now().UTC().Format(time.RFC3339)
	} else if _, err := time.Parse(time.RFC3339, e.Timestamp); err != nil {
		if _, err2 := time.Parse(time.RFC3339Nano, e.Timestamp); err2 != nil {
			return fmt.Errorf("events: invalid timestamp %q: %w", e.Timestamp, err)
		}
	}
	if !stepRe.MatchString(e.Step) {
		return fmt.Errorf("events: invalid step %q", e.Step)
	}
	if !releaseIDRe.MatchString(e.ReleaseID) {
		return fmt.Errorf("events: invalid release_id %q", e.ReleaseID)
	}
	switch e.Status {
	case StatusSuccess:
		if e.ErrCode != "" {
			return fmt.Errorf("events: success event must carry empty err_code, got %q", e.ErrCode)
		}
	case StatusFailure:
		if e.ErrCode == "" {
			return fmt.Errorf("events: failure event must carry non-empty err_code")
		}
		if !validErrCode(e.ErrCode) {
			return fmt.Errorf("events: invalid err_code %q", e.ErrCode)
		}
	default:
		return fmt.Errorf("events: invalid status %q", e.Status)
	}
	if e.DurationMS < 0 {
		return fmt.Errorf("events: negative duration %d", e.DurationMS)
	}
	if len(e.Message) > maxMessageLen {
		e.Message = TrimToLimit(e.Message, maxMessageLen)
	}

	line, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("events: encode event: %w", err)
	}
	line = append(line, '\n')

	w.mu.Lock()
	defer w.mu.Unlock()
	if _, err := w.f.Write(line); err != nil {
		return fmt.Errorf("events: append %s: %w", w.path, err)
	}
	if err := w.f.Sync(); err != nil {
		return fmt.Errorf("events: fsync %s: %w", w.path, err)
	}
	if err := w.updateTimingsLocked(e); err != nil {
		return err
	}
	return nil
}

// updateTimingsLocked 更新聚合视图并原子落盘（timings 禁用时为纯内存操作）。
func (w *Writer) updateTimingsLocked(e Event) error {
	if w.timingsPath == "" {
		return nil
	}
	rel := w.timings.Releases[e.ReleaseID]
	if rel == nil {
		rel = &ReleaseTiming{ReleaseID: e.ReleaseID, Steps: map[string]*StepTiming{}}
		w.timings.Releases[e.ReleaseID] = rel
	}
	if rel.FirstEventAt == "" {
		rel.FirstEventAt = e.Timestamp
	}
	rel.LastEventAt = e.Timestamp
	rel.TotalStepMS += e.DurationMS
	if e.Status == StatusFailure {
		rel.FailureCount++
	}
	if first, err := time.Parse(time.RFC3339, rel.FirstEventAt); err == nil {
		if last, err2 := time.Parse(time.RFC3339, e.Timestamp); err2 == nil {
			rel.WallMS = last.Sub(first).Milliseconds()
		}
	}
	st := rel.Steps[e.Step]
	if st == nil {
		st = &StepTiming{Step: e.Step}
		rel.Steps[e.Step] = st
	}
	st.DurationMS = e.DurationMS
	st.Status = e.Status
	st.ErrCode = e.ErrCode
	st.Count++
	st.LastAt = e.Timestamp
	w.timings.UpdatedAt = w.now().UTC().Format(time.RFC3339)

	data, err := json.MarshalIndent(w.timings, "", "  ")
	if err != nil {
		return fmt.Errorf("events: encode timings: %w", err)
	}
	if err := AtomicWriteFile(w.timingsPath, data, 0o644); err != nil {
		return fmt.Errorf("events: update timings: %w", err)
	}
	return nil
}

// Timings 返回当前聚合视图快照（按 release_id 排序遍历稳定）。
func (w *Writer) Timings() map[string]*ReleaseTiming {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make(map[string]*ReleaseTiming, len(w.timings.Releases))
	for k, v := range w.timings.Releases {
		cp := *v
		cp.Steps = make(map[string]*StepTiming, len(v.Steps))
		for sk, sv := range v.Steps {
			st := *sv
			cp.Steps[sk] = &st
		}
		out[k] = &cp
	}
	return out
}

// Close 关闭事件文件句柄。
func (w *Writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.f.Close()
}
