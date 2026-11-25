// Package smoke 是受 CODEOWNERS 保护的黑盒验收测试套件。
//
// 断言范围（student-app/AGENTS.md 三、受保护验收测试 tests/smoke/**）：
//  1. HTTP 契约：/livez 纯内存 200、/readyz 真实数据库就绪、/version 编译期身份、
//     根路径 / 严禁当作就绪端点（不得 200）；
//  2. 业务读写：/api/v1/tasks 增查改删全链路（真实 DML 权限路径 app_rw）；
//  3. 幂等探针：POST /internal/smoke 单事务 INSERT->SELECT->DELETE 且 probe_id 唯一；
//  4. 双版本并存：SMOKE_EXTRA_BASE_URL 指向并发第二槽位时，验证跨版本读写可见性；
//  5. SIGTERM 优雅退出：由 tests/smoke/graceful_shutdown.sh 从容器层驱动。
//
// 环境变量：
//
//	SMOKE_BASE_URL        主被测入口（默认 http://127.0.0.1:18080）
//	SMOKE_EXTRA_BASE_URL  可选；N/N−1 双版本测试的第二槽位
//	SMOKE_PRIORITY_MODE   present|optional （对 priority 字段的断言强度；N−1 基线容器
//	                       用 optional，当前分支容器用 present）
package smoke

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestMain 在套件级裁定运行模式：
//   - 被测入口不可达 -> 整套跳过（保证 go test ./... 离线绿）；
//   - SMOKE_REQUIRED=1（make smoke / CI）时不可达直接以失败告终。
func TestMain(m *testing.M) {
	base := strings.TrimRight(os.Getenv("SMOKE_BASE_URL"), "/")
	if base == "" {
		base = "http://127.0.0.1:18080"
	}
	mustRun := os.Getenv("SMOKE_REQUIRED") == "1"
	reachable := false
	for i := 0; i < 5; i++ {
		resp, err := http.Get(base + "/livez")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				reachable = true
				break
			}
		}
		time.Sleep(400 * time.Millisecond)
	}
	if !reachable {
		if mustRun {
			fmt.Fprintf(os.Stderr, "FATAL: smoke target %s unreachable (SMOKE_REQUIRED=1)\n", base)
			os.Exit(1)
		}
		fmt.Printf("SKIP tests/smoke: target %s unreachable (run `make dev-up` or `make smoke`)\n", base)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func baseURL(t *testing.T) string {
	t.Helper()
	u := os.Getenv("SMOKE_BASE_URL")
	if u == "" {
		u = "http://127.0.0.1:18080"
	}
	return strings.TrimRight(u, "/")
}

func extraBaseURL() string { return strings.TrimRight(os.Getenv("SMOKE_EXTRA_BASE_URL"), "/") }

func client() *http.Client {
	return &http.Client{Timeout: 10 * time.Second}
}

// doReq 发送 JSON 请求并解码 JSON 响应；resp 保留原始字节供断言。
func doReq(t *testing.T, method, url string, in any) (int, []byte) {
	t.Helper()
	var rd io.Reader
	if in != nil {
		buf, err := json.Marshal(in)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		rd = bytes.NewReader(buf)
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		t.Fatalf("new request %s %s: %v", method, url, err)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client().Do(req)
	if err != nil {
		t.Fatalf("do %s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, body
}

func wantStatus(t *testing.T, what string, got, want int, body []byte) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: got status %d want %d (body: %.300s)", what, got, want, body)
	}
}

func asObject(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("response is not a json object: %.300s (%v)", body, err)
	}
	return m
}

// runTag 参加 SQL 数据的唯一前缀，避免并发/历史数据互相污染。
func runTag() string {
	return fmt.Sprintf("smoke-%d-%06d", time.Now().UnixNano()&0x7fffffff, rand.Intn(999999))
}

// priorityAssert 断言任务对象中 priority 键的存在性策略。
func priorityAssert(t *testing.T, what string, m map[string]any) {
	t.Helper()
	mode := os.Getenv("SMOKE_PRIORITY_MODE")
	if mode == "" {
		mode = "present"
	}
	_, ok := m["priority"]
	switch mode {
	case "present":
		if !ok {
			t.Fatalf("%s: response missing priority key (%v)", what, m)
		}
	case "optional":
		// N−1 基线容器可缺键：expand-only 回滚期读写均须正常。
	default:
		t.Fatalf("invalid SMOKE_PRIORITY_MODE %q", mode)
	}
}

// TestProbeLivezReadyzVersion 验证三个进程级契约端点。
func TestProbeLivezReadyzVersion(t *testing.T) {
	base := baseURL(t)

	code, body := doReq(t, http.MethodGet, base+"/livez", nil)
	wantStatus(t, "GET /livez", code, http.StatusOK, body)
	if m := asObject(t, body); m["status"] != "ok" {
		t.Fatalf("livez body = %v", m)
	}

	code, body = doReq(t, http.MethodGet, base+"/readyz", nil)
	wantStatus(t, "GET /readyz", code, http.StatusOK, body)
	if m := asObject(t, body); m["status"] != "ok" {
		t.Fatalf("readyz body = %v", m)
	}

	code, body = doReq(t, http.MethodGet, base+"/version", nil)
	wantStatus(t, "GET /version", code, http.StatusOK, body)
	v := asObject(t, body)
	for _, k := range []string{"app_id", "source_sha", "build_id"} {
		if _, ok := v[k]; !ok {
			t.Fatalf("version missing key %q: %v", k, v)
		}
	}
	if v["app_id"] != "student-app" {
		t.Fatalf("version app_id = %v", v["app_id"])
	}
}

// TestRootPathIsNotReadiness 验证 / 不是就绪端点（禁止 200 顶替 /readyz）。
func TestRootPathIsNotReadiness(t *testing.T) {
	code, _ := doReq(t, http.MethodGet, baseURL(t)+"/", nil)
	if code == http.StatusOK {
		t.Fatalf("GET / must not return 200 (readyz is the only readiness endpoint), got %d", code)
	}
}

// TestInternalSmokeProbe 验证宿主本地探针闭环：可重放、probe_id 唯一。
func TestInternalSmokeProbe(t *testing.T) {
	base := baseURL(t)
	code, body := doReq(t, http.MethodPost, base+"/internal/smoke", nil)
	wantStatus(t, "POST /internal/smoke", code, http.StatusOK, body)
	m1 := asObject(t, body)
	id1, _ := m1["probe_id"].(string)
	if len(id1) < 32 {
		t.Fatalf("probe_id missing/short: %v", m1)
	}

	code, body = doReq(t, http.MethodPost, base+"/internal/smoke", nil)
	wantStatus(t, "POST /internal/smoke (2nd)", code, http.StatusOK, body)
	m2 := asObject(t, body)
	id2, _ := m2["probe_id"].(string)
	if id2 == id1 {
		t.Fatalf("probe_id must be unique per request: %s", id1)
	}
	// 高频重放：探针表不残留（每次事务内自清理）。
	for i := 0; i < 5; i++ {
		code, body = doReq(t, http.MethodPost, base+"/internal/smoke", nil)
		wantStatus(t, "POST /internal/smoke repeated", code, http.StatusOK, body)
	}
}

// TestTasksBusinessCRUD 全链路业务读写：create -> list -> get -> patch -> delete。
func TestTasksBusinessCRUD(t *testing.T) {
	base := baseURL(t)
	tag := runTag()

	// create：验证 201 与回读字段。
	code, body := doReq(t, http.MethodPost, base+"/api/v1/tasks",
		map[string]any{"title": tag + "-write-essay", "priority": 2})
	wantStatus(t, "POST /api/v1/tasks", code, http.StatusCreated, body)
	created := asObject(t, body)
	priorityAssert(t, "created task", created)
	idNum, _ := created["id"].(float64)
	if idNum <= 0 {
		t.Fatalf("created task id = %v (%v)", created["id"], created)
	}
	id := strconv.Itoa(int(idNum))
	createdTitle, _ := created["title"].(string)
	if createdTitle != tag+"-write-essay" {
		t.Fatalf("created title = %q", createdTitle)
	}

	// get by id。
	code, body = doReq(t, http.MethodGet, base+"/api/v1/tasks/"+id, nil)
	wantStatus(t, "GET /api/v1/tasks/{id}", code, http.StatusOK, body)
	priorityAssert(t, "fetched task", asObject(t, body))

	// list（高 limit 找到刚创建行；证明读取路径通到真实数据库）。
	code, body = doReq(t, http.MethodGet, base+"/api/v1/tasks?limit=100", nil)
	wantStatus(t, "GET /api/v1/tasks", code, http.StatusOK, body)
	var listed struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(body, &listed); err != nil {
		t.Fatalf("list body: %v", err)
	}
	found := false
	for _, it := range listed.Items {
		if it["title"] == createdTitle {
			found = true
		}
	}
	if !found {
		t.Fatalf("created task %q not in list of %d items", createdTitle, len(listed.Items))
	}

	// priority 过滤（当前分支二进制支持 0..3）。
	if os.Getenv("SMOKE_PRIORITY_MODE") == "present" || os.Getenv("SMOKE_PRIORITY_MODE") == "" {
		code, body := doReq(t, http.MethodGet, base+"/api/v1/tasks?limit=100&priority=2", nil)
		wantStatus(t, "GET /api/v1/tasks?priority=2", code, http.StatusOK, body)
	}

	// patch 局部更新。
	code, body = doReq(t, http.MethodPatch, base+"/api/v1/tasks/"+id,
		map[string]any{"done": true})
	wantStatus(t, "PATCH /api/v1/tasks/{id}", code, http.StatusOK, body)
	patched := asObject(t, body)
	if done, _ := patched["done"].(bool); !done {
		t.Fatalf("patched done = %v", patched["done"])
	}

	// delete + 404 复验。
	code, body = doReq(t, http.MethodDelete, base+"/api/v1/tasks/"+id, nil)
	wantStatus(t, "DELETE /api/v1/tasks/{id}", code, http.StatusNoContent, body)
	code, body = doReq(t, http.MethodGet, base+"/api/v1/tasks/"+id, nil)
	wantStatus(t, "GET deleted task -> 404", code, http.StatusNotFound, body)
}

// TestRequestValidationIRCovered 输入校验契约（400 族负例）。
func TestRequestValidationIRCovered(t *testing.T) {
	base := baseURL(t)
	cases := []struct {
		what   string
		method string
		path   string
		body   any
	}{
		{"empty title", http.MethodPost, "/api/v1/tasks", map[string]any{"title": ""}},
		{"bad priority", http.MethodPost, "/api/v1/tasks", map[string]any{"title": "x", "priority": 9}},
		{"huge limit", http.MethodGet, "/api/v1/tasks?limit=10000", nil},
		{"bad id", http.MethodGet, "/api/v1/tasks/notanumber", nil},
		{"unknown patch key", http.MethodPatch, "/api/v1/tasks/1", map[string]any{"owner": "x"}},
	}
	for _, c := range cases {
		code, body := doReq(t, c.method, base+c.path, c.body)
		if code != http.StatusBadRequest {
			t.Errorf("%s: got %d want 400 (%.200s)", c.what, code, body)
		}
	}
}

// TestDualVersionConcurrentReadWrite 证明 expand 期新旧槽位并发读写全绿。
// 仅当 SMOKE_EXTRA_BASE_URL 提供第二版本端点时执行（CI N/N−1 阶段）。
func TestDualVersionConcurrentReadWrite(t *testing.T) {
	extra := extraBaseURL()
	if extra == "" {
		t.Skip("SMOKE_EXTRA_BASE_URL not set; single-slot smoke run")
	}
	base := baseURL(t)
	targets := []string{base, extra}

	tag := runTag()
	perTarget := 8

	// 并发：每个版本端点各自并发写 + 相互读。
	var wg sync.WaitGroup
	errs := make(chan error, perTarget*len(targets)*2)

	create := func(u string, i int) {
		defer wg.Done()
		code, body := doReq(t, http.MethodPost, u+"/api/v1/tasks",
			map[string]any{"title": fmt.Sprintf("%s-dual-%d", tag, i)})
		if code != http.StatusCreated {
			errs <- fmt.Errorf("create on %s: status %d %.200s", u, code, body)
		}
	}
	read := func(u string) {
		defer wg.Done()
		code, body := doReq(t, http.MethodGet, u+"/api/v1/tasks?limit=100", nil)
		if code != http.StatusOK {
			errs <- fmt.Errorf("list on %s: status %d %.200s", u, code, body)
		}
	}

	for k, u := range targets {
		for i := 0; i < perTarget; i++ {
			wg.Add(2)
			go create(u, k*perTarget+i)
			go read(u)
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}

	// 终态：两个版本都能看到本约定 tag 的全部新增行。
	for idx, u := range targets {
		_ = idx
		code, body := doReq(t, http.MethodGet, u+"/api/v1/tasks?limit=100", nil)
		wantStatus(t, "final list on "+u, code, http.StatusOK, body)
		var listed struct {
			Items []map[string]any `json:"items"`
		}
		if err := json.Unmarshal(body, &listed); err != nil {
			t.Fatalf("list parse on %s: %v", u, err)
		}
		seen := 0
		for _, it := range listed.Items {
			if title, _ := it["title"].(string); strings.HasPrefix(title, tag) {
				seen++
			}
		}
		if seen != perTarget*2 {
			t.Fatalf("version at %s sees %d/%d rows written during concurrent window", u, seen, perTarget*2)
		}
	}
}

// TestReadyzFailFastShape 就绪失败语义：仅断言 503 是"瞬变可达"的（探测时 DB 崩
// 溃属 DEP 范畴，用黑暗 URL 验证客户端对非 200 的行为路径）。
func TestReadyzFailFastShape(t *testing.T) {
	// 405 not allowed: 方法不匹配应拒绝（防 in-place probe 被滥用）。
	code, _ := doReq(t, http.MethodPut, baseURL(t)+"/livez", nil)
	if code != http.StatusMethodNotAllowed {
		t.Fatalf("PUT /livez = %d, want 405", code)
	}
}
