package httpapi

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Task 是业务对象的对外 JSON 契约。
// 双版本兼容约定（PR-CI N/N−1 测试的断言目标）：
//   - N 版本返回 priority；N−1 版本不含该键，契约测试做存在性自适应断言；
//   - 写入侧仅依靠列默认值实现向下兼容（expand-only 铁律，禁止删列回滚）。
type Task struct {
	ID        int64     `json:"id"`
	Title     string    `json:"title"`
	Done      bool      `json:"done"`
	Priority  int       `json:"priority"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// 业务校验边界常量。
const (
	titleMaxLen  = 200
	priorityMax  = 3
	limitDefault = 10
	limitMax     = 100
)

var errInvalid = errors.New("invalid request")

// —— Handlers ——

func (s *Server) handleCreateTask(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Title    *string `json:"title"`
		Priority *int    `json:"priority"`
	}
	if err := decodeStrict(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		return
	}
	title := ""
	if req.Title != nil {
		title = strings.TrimSpace(*req.Title)
	}
	if title == "" || len(title) > titleMaxLen {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_title", "detail": "title must be 1-200 chars"})
		return
	}
	priority := 0
	if req.Priority != nil {
		if *req.Priority < 0 || *req.Priority > priorityMax {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_priority", "detail": "priority must be 0-3"})
			return
		}
		priority = *req.Priority
	}
	task, err := s.store.CreateTask(r.Context(), title, priority)
	if err != nil {
		s.storeError(w, err, "create task")
		return
	}
	writeJSON(w, http.StatusCreated, task)
}

func (s *Server) handleListTasks(w http.ResponseWriter, r *http.Request) {
	limit := limitDefault
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > limitMax {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_limit", "detail": "limit must be 1-100"})
			return
		}
		limit = n
	}
	var priority *int
	if v := r.URL.Query().Get("priority"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > priorityMax {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_priority", "detail": "priority must be 0-3"})
			return
		}
		priority = &n
	}
	items, err := s.store.ListTasks(r.Context(), limit, priority)
	if err != nil {
		s.storeError(w, err, "list tasks")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "count": len(items), "limit": limit})
}

func (s *Server) handleGetTask(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	task, found, err := s.store.GetTask(r.Context(), id)
	if err != nil {
		s.storeError(w, err, "get task")
		return
	}
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
		return
	}
	writeJSON(w, http.StatusOK, task)
}

func (s *Server) handleUpdateTask(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	var req struct {
		Done     *bool `json:"done"`
		Priority *int  `json:"priority"`
	}
	if err := decodeStrict(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		return
	}
	if req.Priority != nil && (*req.Priority < 0 || *req.Priority > priorityMax) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_priority", "detail": "priority must be 0-3"})
		return
	}
	if req.Done == nil && req.Priority == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "empty_update", "detail": "at least one of done|priority required"})
		return
	}
	task, found, err := s.store.UpdateTask(r.Context(), id, req.Done, req.Priority)
	if err != nil {
		s.storeError(w, err, "update task")
		return
	}
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
		return
	}
	writeJSON(w, http.StatusOK, task)
}

func (s *Server) handleDeleteTask(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	found, err := s.store.DeleteTask(r.Context(), id)
	if err != nil {
		s.storeError(w, err, "delete task")
		return
	}
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// —— 帮助函数 ——

// storeError 统一把存储层错误映射为响应码；注入桩/真实库共用。
func (s *Server) storeError(w http.ResponseWriter, err error, op string) {
	if errors.Is(err, errInvalid) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		return
	}
	s.log.Error("store operation failed", "op", op, "error_text", errText(err))
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
}

func parseID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_id", "detail": "id must be a positive integer"})
		return 0, false
	}
	return id, true
}

// decodeStrict 严格 JSON 解码：拒绝未知字段、多值与畸形输入（请求体上限 1MB）。
func decodeStrict(w http.ResponseWriter, r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("expected single json object")
	}
	return nil
}

// newProbeID 生成 v4 形态的随机探针 ID（uuid 语义，仅供 smoke_probes 唯一键使用）。
func newProbeID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	s := hex.EncodeToString(b[:])
	return s[0:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:], nil
}
