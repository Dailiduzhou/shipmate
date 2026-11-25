package audit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestJCSKeyOrderAndFloatVectors(t *testing.T) {
	m := map[string]any{
		"alpha":  1,
		"Beta":   2,       // JCS 按 UTF-16 码单元排序：'B'(0x42) < 'a'(0x61)
		"pi":     math.Pi, // 3.141592653589793
		"tiny":   0.000001,
		"tiny2":  9.999999999999997e-07,
		"huge":   1e21,
		"neg0":   math.Copysign(0, -1),
		"esc":    "quote\" back\\slash\ttab一期😀",
		"nested": map[string]any{"z": nil, "a": []any{true, "x", 0.5}},
	}
	got, err := canonicalRecord(m)
	if err != nil {
		t.Fatalf("canonicalize: %v", err)
	}
	s := string(got)
	// RFC 8785：键按 UTF-16 排序、数字 ES6 语义、字符串最小转义、非 ASCII 输出字面。
	for _, want := range []string{
		`"Beta":2`,
		`"alpha":1`,
		`"esc":"quote\" back\\slash\ttab一期😀"`,
		`"huge":1e+21`,
		`"neg0":0`,
		`"pi":3.141592653589793`,
		`"tiny":0.000001`,
		`"tiny2":9.999999999999997e-7`,
		`"nested":{"a":[true,"x",0.5],"z":null}`,
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("canonical output missing %s\n GOT: %s", want, s)
		}
	}
	if i := strings.Index(s, `"Beta"`); i > strings.Index(s, `"neg0"`) || i < 0 {
		t.Fatalf("JCS keys not sorted: %s", s)
	}
	if !strings.HasPrefix(s, `{"Beta":`) {
		t.Fatalf("canonical key ordering wrong: %s", s)
	}
}

func TestJCSRejectsNonCanonicalizablePayload(t *testing.T) {
	m := map[string]any{"bad": math.NaN()}
	if _, err := canonicalRecord(m); err == nil {
		t.Fatalf("NaN payload must be rejected")
	}
}

func newTestLedger(t *testing.T, sink Sink, backlog int) *Ledger {
	t.Helper()
	dir := t.TempDir()
	l, err := Open(Options{
		ChainPath:    filepath.Join(dir, "audit.jsonl"),
		BacklogLimit: backlog,
		Sink:         sink,
		PayloadSchema: PayloadSchema{
			"proposal.submit": {
				"action": {Kind: FieldEnum, Values: []string{"proposal"}},
				"files":  {Kind: FieldCount},
				"pr":     {Kind: FieldCount},
				"reason": {Kind: FieldEnum, Values: []string{"ERR_POLICY_PROTECTED_PATH"}},
			},
			"step": {"i": {Kind: FieldCount}},
			"act":  {"x": {Kind: FieldCount}},
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

func TestAppendHashChainAndVerify(t *testing.T) {
	l := newTestLedger(t, nil, 0)

	intent, err := l.AppendIntent("agent:sess-1", "sess-1", "proposal.submit", map[string]any{
		"action": "proposal", "files": 3,
	})
	if err != nil {
		t.Fatalf("AppendIntent: %v", err)
	}
	if intent.Seq != 1 || intent.PrevHash != ZeroHash || intent.Hash == "" {
		t.Fatalf("first record linkage wrong: %+v", intent)
	}
	// 外部副作用占位（真实调用方在 intent 落盘成功后才会执行）。
	result, err := l.AppendResult("agent:sess-1", "sess-1", "proposal.submit", map[string]any{"pr": 42})
	if err != nil {
		t.Fatalf("AppendResult: %v", err)
	}
	if result.PrevHash != intent.Hash || result.Seq != 2 {
		t.Fatalf("chain linkage broken: %+v after %+v", result, intent)
	}
	if _, err := l.AppendRejected("agent:sess-1", "sess-1", "proposal.submit", map[string]any{"reason": "ERR_POLICY_PROTECTED_PATH"}); err != nil {
		t.Fatalf("AppendRejected: %v", err)
	}
	if len(l.pending) != 0 {
		t.Fatalf("ledger without a sink retained %d outbox records", len(l.pending))
	}
	seq, hash := l.Head()
	if seq != 3 || hash == ZeroHash {
		t.Fatalf("head state wrong: %d %s", seq, hash)
	}

	report, err := l.VerifyChain()
	if err != nil || !report.OK {
		t.Fatalf("verify chain: report=%+v err=%v", report, err)
	}
	if report.Records != 3 || report.HeadSeq != 3 {
		t.Fatalf("report counts wrong: %+v", report)
	}

	// 链文件每行均为 JCS 规范形态（键升序）。
	data, _ := os.ReadFile(l.opts.ChainPath)
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("want 3 lines, got %d", len(lines))
	}
	for _, line := range lines {
		if !strings.HasPrefix(line, `{"action":`) {
			t.Fatalf("line not JCS-canonical order: %s", line)
		}
	}
	// 幂等复验：VerifyFile 与 Ledger 内部一致。
	if rep, err := VerifyFile(l.opts.ChainPath); err != nil || !rep.OK || rep.HeadHash != hash {
		t.Fatalf("VerifyFile mismatch: %+v %v", rep, err)
	}
}

func TestVerifyChainPinpointsTamperedSeq(t *testing.T) {
	l := newTestLedger(t, nil, 0)
	for i := 0; i < 4; i++ {
		if _, err := l.AppendResult("actor", "sess", "step", map[string]any{"i": i}); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
	data, _ := os.ReadFile(l.opts.ChainPath)
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")

	// 篡改第 2 条历史记录 payload。
	var probe map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &probe); err != nil {
		t.Fatal(err)
	}
	probe["payload"].(map[string]any)["i"] = 999
	mutated, _ := json.Marshal(probe)
	lines[1] = string(mutated)
	if err := os.WriteFile(l.opts.ChainPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	report, err := l.VerifyChain()
	if err != nil {
		t.Fatalf("verify unexpected io error: %v", err)
	}
	if report.OK || report.BrokenSeq != 2 {
		t.Fatalf("tamper must pinpoint seq 2, got %+v", report)
	}
	if !strings.Contains(report.Reason, "hash mismatch") {
		t.Fatalf("reason should be hash mismatch: %+v", report)
	}
	// 独立 VerifyFile 定位一致，供 evidence 包归档。
	rep2, err := VerifyFile(l.opts.ChainPath)
	if err != nil {
		t.Fatal(err)
	}
	if rep2.BrokenSeq != 2 {
		t.Fatalf("VerifyFile broken seq %d != 2", rep2.BrokenSeq)
	}

	// 篡改 prev_hash 链接：定位到第 3 条。
	lines = strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	var probe3 map[string]any
	json.Unmarshal([]byte(lines[2]), &probe3)
	probe3["prev_hash"] = ZeroHash
	mutated3, _ := json.Marshal(probe3)
	lines[2] = string(mutated3)
	os.WriteFile(l.opts.ChainPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
	report, _ = l.VerifyChain()
	if report.OK || report.BrokenSeq != 3 {
		t.Fatalf("prev_hash tamper must pinpoint seq 3, got %+v", report)
	}

	// 删除中间记录：序号断裂定位到被检查行的实际 seq。
	even := []string{lines[0], lines[2], lines[3]}
	os.WriteFile(l.opts.ChainPath, []byte(strings.Join(even, "\n")+"\n"), 0o600)
	report, _ = VerifyFile(l.opts.ChainPath)
	if report.OK || report.BrokenSeq != 3 {
		t.Fatalf("gap must pinpoint seq 3, got %+v", report)
	}
	if !strings.Contains(report.Reason, "out of order") && !strings.Contains(report.Reason, "seq") {
		t.Fatalf("gap reason wrong: %+v", report)
	}
}

func TestOpenRejectsTamperedExistingChain(t *testing.T) {
	dir := t.TempDir()
	chain := filepath.Join(dir, "audit.jsonl")
	l, err := Open(Options{ChainPath: chain})
	if err != nil {
		t.Fatal(err)
	}
	l.AppendResult("a", "s", "x", nil)
	l.AppendResult("a", "s", "y", nil)
	l.Close()

	data, _ := os.ReadFile(chain)
	line := strings.Split(strings.TrimRight(string(data), "\n"), "\n")[0]
	tampered := strings.Replace(line, `"action":"x"`, `"action":"evil"`, 1)
	os.WriteFile(chain, []byte(tampered+"\n"+strings.Split(strings.TrimRight(string(data), "\n"), "\n")[1]+"\n"), 0o600)

	_, err = Open(Options{ChainPath: chain})
	var ve *VerifyError
	if !errors.As(err, &ve) {
		t.Fatalf("Open must reject tampered chain, got %v", err)
	}
	if ve.Report.BrokenSeq != 1 || ve.Report.OK {
		t.Fatalf("verify error report wrong: %+v", ve.Report)
	}
}

func TestTornTailHealsOnOpen(t *testing.T) {
	dir := t.TempDir()
	chain := filepath.Join(dir, "audit.jsonl")
	l, err := Open(Options{ChainPath: chain})
	if err != nil {
		t.Fatal(err)
	}
	r1, _ := l.AppendResult("a", "s", "one", nil)
	l.Close()

	// 模拟崩溃残缺尾行（fsync 未完成的写入）。
	f, _ := os.OpenFile(chain, os.O_WRONLY|os.O_APPEND, 0o600)
	f.WriteString(`{"seq":2,"action":"torn`)
	f.Close()

	l2, err := Open(Options{ChainPath: chain})
	if err != nil {
		t.Fatalf("Open must heal torn tail: %v", err)
	}
	defer l2.Close()
	rep, _ := l2.VerifyChain()
	if !rep.OK || rep.HeadSeq != 1 {
		t.Fatalf("healed chain must verify to seq 1: %+v", rep)
	}
	// 自愈后原有序列继续追加，链保持连续。
	r2, err := l2.AppendResult("a", "s", "two", nil)
	if err != nil {
		t.Fatalf("append after heal: %v", err)
	}
	if r2.Seq != 2 || r2.PrevHash != r1.Hash {
		t.Fatalf("continuation broken: %+v", r2)
	}
	if rep2, _ := l2.VerifyChain(); !rep2.OK || rep2.HeadSeq != 2 {
		t.Fatalf("chain corrupt after continuation: %+v", rep2)
	}
}

// flakyStore 以可编程失败次数模拟磁盘 fsync 故障（白盒注入）。
type flakyStore struct {
	mu       sync.Mutex
	lines    [][]byte
	syncFail bool
	failNext int
}

func (s *flakyStore) AppendLine(line []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lines = append(s.lines, append([]byte(nil), line...))
	return nil
}

func (s *flakyStore) Sync() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failNext > 0 {
		s.failNext--
		return errors.New("fsync: simulated disk failure")
	}
	return nil
}

func (s *flakyStore) Close() error { return nil }

func TestAppendFailClosedOnSyncFailure(t *testing.T) {
	dir := t.TempDir()
	outbox := filepath.Join(dir, "audit.outbox.jsonl")
	delivered := 0
	sink := SinkFunc(func(ctx context.Context, batch []OutboxEntry, head Head) error {
		delivered += len(batch)
		return nil
	})
	l, err := Open(Options{
		ChainPath:  filepath.Join(dir, "audit.jsonl"),
		OutboxPath: outbox,
		Sink:       sink,
		PayloadSchema: PayloadSchema{
			"external_call": {"target": {Kind: FieldEnum, Values: []string{"github"}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	// 一条成功记录建立基线。
	if _, err := l.AppendResult("a", "s", "ok", nil); err != nil {
		t.Fatal(err)
	}
	// 注入链 fsync 故障：Append 必须 Fail-Closed 且账本进入毒化态。
	flaky := &flakyStore{failNext: 1}
	l.mu.Lock()
	saved := l.chain
	l.chain = flaky
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		l.chain = saved
		l.mu.Unlock()
	}()

	_, err = l.AppendIntent("a", "s", "external_call", map[string]any{"target": "github"})
	if !IsUnavailable(err) {
		t.Fatalf("fsync failure must surface ERR_AUDIT_UNAVAILABLE, got %v", err)
	}
	if !strings.Contains(err.Error(), ErrCodeAuditUnavailable) {
		t.Fatalf("error text must carry code: %v", err)
	}
	// 毒化后所有后续追加均拒绝（Fail-Closed 直到进程重启）。
	if _, err := l.AppendIntent("a", "s", "next", nil); !IsUnavailable(err) {
		t.Fatalf("poisoned ledger must keep failing closed, got %v", err)
	}
	// Hash 链头未被推进，Outbox 无幻影条目，Flush 不会外传。
	if seq, _ := l.Head(); seq != 1 {
		t.Fatalf("head must not advance past durable records, got %d", seq)
	}
	if err := l.Flush(context.Background()); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if delivered != 1 {
		t.Fatalf("only the durable record may be delivered, got %d", delivered)
	}
}

func TestOutboxBacklogFailClosedAndRecover(t *testing.T) {
	var sinkErr atomicErr
	var deliveredMu sync.Mutex
	var deliveredTotal int
	sink := SinkFunc(func(ctx context.Context, batch []OutboxEntry, head Head) error {
		if err := sinkErr.load(); err {
			return errors.New("remote log endpoint down")
		}
		deliveredMu.Lock()
		deliveredTotal += len(batch)
		deliveredMu.Unlock()
		return nil
	})
	l := newTestLedger(t, sink, 3)

	for i := 0; i < 3; i++ {
		if _, err := l.AppendResult("a", "s", fmt.Sprintf("r%d", i), nil); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
	if l.Backlog() != 3 {
		t.Fatalf("backlog want 3, got %d", l.Backlog())
	}
	// 外部端持续故障 → 积压到达上限 → Fail-Closed 拒绝新写请求。
	sinkErr.set(true)
	_, errs := l.AppendIntent("a", "s", "overflowed", nil)
	if errs == nil || !IsUnavailable(errs) {
		t.Fatalf("backlog overflow must fail closed, got %v", errs)
	}
	if !strings.Contains(errs.Error(), "backlog") {
		t.Fatalf("error should mention backlog: %v", errs)
	}
	if l.Backlog() < 3 {
		t.Fatalf("failed appends must not consume backlog slots: %d", l.Backlog())
	}
	// 外部端恢复 → 一次 Flush 清空积压 → 追加恢复可用。
	sinkErr.set(false)
	if err := l.Flush(context.Background()); err != nil {
		t.Fatalf("flush after recovery: %v", err)
	}
	if l.Backlog() != 0 {
		t.Fatalf("backlog must drain, got %d", l.Backlog())
	}
	if deliveredTotal != 3 {
		t.Fatalf("delivered total %d, want 3 (only durable r0..r2)", deliveredTotal)
	}
	if _, err := l.AppendIntent("a", "s", "recovered", nil); err != nil {
		t.Fatalf("append after drain: %v", err)
	}
}

type atomicErr struct {
	mu sync.Mutex
	v  bool
}

func (a *atomicErr) load() bool { a.mu.Lock(); defer a.mu.Unlock(); return a.v }
func (a *atomicErr) set(b bool) { a.mu.Lock(); a.v = b; a.mu.Unlock() }

func TestStartSyncerDrains(t *testing.T) {
	var mu sync.Mutex
	var seqs []uint64
	sink := SinkFunc(func(ctx context.Context, batch []OutboxEntry, head Head) error {
		mu.Lock()
		defer mu.Unlock()
		for _, e := range batch {
			seqs = append(seqs, e.Seq)
		}
		return nil
	})
	dir := t.TempDir()
	l, err := Open(Options{
		ChainPath:    filepath.Join(dir, "audit.jsonl"),
		Sink:         sink,
		SyncInterval: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l.StartSyncer(ctx)

	for i := 0; i < 5; i++ {
		if _, err := l.AppendResult("a", "s", fmt.Sprintf("s%d", i), nil); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(3 * time.Second)
	for l.Backlog() > 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if l.Backlog() != 0 || len(seqs) != 5 {
		t.Fatalf("syncer did not drain: backlog=%d seqs=%v", l.Backlog(), seqs)
	}
	for i, s := range seqs {
		if s != uint64(i+1) {
			t.Fatalf("delivery order broken: %v", seqs)
		}
	}
}

func TestOutboxBootReconcileDropsPhantom(t *testing.T) {
	dir := t.TempDir()
	chain := filepath.Join(dir, "audit.jsonl")
	outbox := chain + ".outbox.jsonl"
	noSinkDelivery := SinkFunc(func(ctx context.Context, batch []OutboxEntry, head Head) error { return nil })
	l, err := Open(Options{ChainPath: chain, OutboxPath: outbox, Sink: noSinkDelivery})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.AppendIntent("a", "s", "real", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := l.AppendIntent("a", "s", "real2", nil); err != nil {
		t.Fatal(err)
	}
	l.Close()

	// 人为注入链外幻影条目（seq=3 但链头为 2）——模拟“Outbox 写成功、链写失败”崩溃窗口。
	phantom := OutboxEntry{Seq: 3, Record: Record{Seq: 3, Action: "phantom", Hash: "deadbeef"}}
	encoded, _ := phantom.encode()
	f, _ := os.OpenFile(outbox, os.O_WRONLY|os.O_APPEND, 0o600)
	f.Write(encoded)
	f.Close()

	l2, err := Open(Options{ChainPath: chain, OutboxPath: outbox, Sink: noSinkDelivery})
	if err != nil {
		t.Fatal(err)
	}
	defer l2.Close()
	if l2.Backlog() != 2 {
		t.Fatalf("boot must drop phantom and load 2 pending, got %d", l2.Backlog())
	}
	// 幻影条目也必须被物理清除出 Outbox 文件。
	data, _ := os.ReadFile(outbox)
	if strings.Contains(string(data), "phantom") {
		t.Fatalf("phantom must be compacted out of outbox file:\n%s", data)
	}
}

func TestHTTPSinkDelivery(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	sink, err := NewHTTPSink(srv.URL, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	entry := OutboxEntry{Seq: 1, Record: Record{Seq: 1, Action: "x", Hash: "aa"}}
	if err := sink.Sync(context.Background(), []OutboxEntry{entry}, Head{Seq: 1, Hash: "aa"}); err != nil {
		t.Fatalf("sync: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 1 || !strings.Contains(bodies[0], `"head":{"seq":1,"hash":"aa"}`) {
		t.Fatalf("envelope wrong: %v", bodies)
	}
	if !strings.Contains(bodies[0], `"entries":[`) {
		t.Fatalf("entries missing: %v", bodies)
	}

	// HTTP 500 → Sync 必须返回错误。
	failing := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer failing.Close()
	bad, err := NewHTTPSink(failing.URL, failing.Client())
	if err != nil {
		t.Fatal(err)
	}
	if err := bad.Sync(context.Background(), []OutboxEntry{entry}, Head{}); err == nil {
		t.Fatalf("HTTP 500 must surface sync error")
	}
}

func TestHTTPSinkRejectsPlaintextAndRedirects(t *testing.T) {
	if _, err := NewHTTPSink("http://localhost", nil); err == nil {
		t.Fatal("plaintext endpoint must be rejected")
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/anchor" {
			http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
			return
		}
		t.Error("anchor client followed a redirect")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	sink, err := NewHTTPSink(srv.URL+"/anchor", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.Sync(context.Background(), nil, Head{}); err == nil {
		t.Fatal("redirect response must fail delivery")
	}
}

func TestOutboxRetainsOnlyApprovedMetadata(t *testing.T) {
	var delivered []OutboxEntry
	l := newTestLedger(t, SinkFunc(func(_ context.Context, batch []OutboxEntry, _ Head) error {
		delivered = batch
		return nil
	}), 0)
	for _, disallowed := range []map[string]any{
		{"request": "fixture"},
		{"reason": "fixture"},
		{"pr": map[string]any{"request": "fixture"}},
	} {
		if _, err := l.AppendResult("agent", "session", "proposal.submit", disallowed); !errors.Is(err, errPayloadPolicy) {
			t.Fatalf("unexpected payload result: %v", err)
		}
	}
	input := map[string]any{"pr": 42}
	rec, err := l.AppendResult("agent", "session", "proposal.submit", input)
	if err != nil {
		t.Fatal(err)
	}
	input["pr"] = 7
	rec.Payload["pr"] = 8
	if err := l.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(delivered) != 1 || delivered[0].Record.Payload["pr"] != 42 {
		t.Fatal("Outbox must deliver the original approved metadata")
	}
}

func TestOpenBlocksPendingPayloadOutsideCurrentPolicy(t *testing.T) {
	opts := Options{
		ChainPath: filepath.Join(t.TempDir(), "audit.jsonl"),
		Sink: SinkFunc(func(context.Context, []OutboxEntry, Head) error {
			t.Error("unapproved historical records must never reach the sink")
			return nil
		}),
		PayloadSchema: PayloadSchema{"action": {"count": {Kind: FieldCount}}},
	}
	ledger, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.AppendIntent("agent", "session", "action", map[string]any{"count": 1}); err != nil {
		t.Fatal(err)
	}
	if err := ledger.Close(); err != nil {
		t.Fatal(err)
	}
	opts.PayloadSchema = nil
	if reopened, err := Open(opts); err == nil {
		reopened.Close()
		t.Fatal("Open accepted a pending record outside the current policy")
	} else if !IsUnavailable(err) {
		t.Fatalf("Open returned %v, want audit unavailable", err)
	}
}

func TestAppendInputValidation(t *testing.T) {
	l := newTestLedger(t, nil, 0)
	if _, err := l.AppendIntent("a", "s", "", nil); err == nil || IsUnavailable(err) {
		t.Fatalf("empty action must be caller error, got %v", err)
	}
	if _, err := l.append("bogus", "a", "s", "act", nil); err == nil {
		t.Fatalf("invalid phase must be rejected")
	}
	if _, err := l.AppendIntent("a", "s", "act", map[string]any{"x": math.Inf(1)}); err == nil || IsUnavailable(err) {
		t.Fatalf("non I-JSON payload must be rejected as caller error, got %v", err)
	}
	// 校验失败不推进链、不毒化。
	if seq, _ := l.Head(); seq != 0 {
		t.Fatalf("validation failures must not advance head, got %d", seq)
	}
	if _, err := l.AppendIntent("a", "s", "act", nil); err != nil {
		t.Fatalf("ledger still usable: %v", err)
	}
}

func TestSequenceBoundFailClosed(t *testing.T) {
	l := newTestLedger(t, nil, 0)
	l.mu.Lock()
	l.headSeq = maxSeqBound
	l.mu.Unlock()
	_, err := l.AppendIntent("a", "s", "act", nil)
	if !IsUnavailable(err) {
		t.Fatalf("seq beyond I-JSON bound must fail closed, got %v", err)
	}
}
