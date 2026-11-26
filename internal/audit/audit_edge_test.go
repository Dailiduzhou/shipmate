package audit

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// 构造手工链文件并复验（模拟外部篡改的各种形态）。
func craftChain(t *testing.T, lines []Record) (string, []string) {
	t.Helper()
	dir := t.TempDir()
	chain := filepath.Join(dir, "audit.jsonl")
	prev := ZeroHash
	l, err := Open(Options{ChainPath: chain})
	if err != nil {
		t.Fatal(err)
	}
	for i := range lines {
		rec, err := l.AppendResult(lines[i].Actor, lines[i].SessionID, lines[i].Action, lines[i].Payload)
		if err != nil {
			t.Fatalf("craft append %d: %v", i, err)
		}
		_ = prev
		prev = rec.Hash
	}
	l.Close()
	data, _ := os.ReadFile(chain)
	return chain, strings.Split(strings.TrimRight(string(data), "\n"), "\n")
}

func TestVerifyRejectsMalformedAndInvalidPhase(t *testing.T) {
	chain, lines := craftChain(t, []Record{
		{Actor: "a", SessionID: "s", Action: "one"},
		{Actor: "a", SessionID: "s", Action: "two"},
	})
	save := func(ls []string) {
		os.WriteFile(chain, []byte(strings.Join(ls, "\n")+"\n"), 0o600)
	}

	// 非法 phase。
	bad := strings.Replace(lines[0], `"phase":"result"`, `"phase":"maybe"`, 1)
	save([]string{bad, lines[1]})
	rep, _ := VerifyFile(chain)
	if rep.OK || rep.BrokenSeq != 1 || !strings.Contains(rep.Reason, "phase") {
		t.Fatalf("invalid phase must break at seq 1: %+v", rep)
	}

	// 垃圾行。
	save([]string{"not json at all", lines[1]})
	rep, _ = VerifyFile(chain)
	if rep.OK || rep.BrokenSeq != 1 {
		t.Fatalf("garbage line must break at seq 1: %+v", rep)
	}

	// 空行。
	save([]string{"", lines[1]})
	rep, _ = VerifyFile(chain)
	if rep.OK || rep.BrokenSeq != 1 || !strings.Contains(rep.Reason, "empty line") {
		t.Fatalf("empty line must break at seq 1: %+v", rep)
	}

	// 时间戳非法但哈希自洽（直达 timestamp 校验分支）。
	var rec Record
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
		t.Fatal(err)
	}
	rec.Timestamp = "not-a-time"
	canon, err := canonicalRecord(recordMap(rec, false))
	if err != nil {
		t.Fatal(err)
	}
	rec.Hash = computeHash(rec.PrevHash, canon)
	badBytes, _ := json.Marshal(rec)
	save([]string{string(badBytes), lines[1]})
	rep, _ = VerifyFile(chain)
	if rep.OK || !strings.Contains(rep.Reason, "timestamp") {
		t.Fatalf("bad timestamp must be reported: %+v", rep)
	}

	// 时间戳带时区偏移（非 UTC Z）：哈希自洽但必须被拒。
	rec2 := Record{}
	json.Unmarshal([]byte(lines[0]), &rec2)
	rec2.Timestamp = "2026-11-25T10:15:27+08:00"
	canon2, _ := canonicalRecord(recordMap(rec2, false))
	rec2.Hash = computeHash(rec2.PrevHash, canon2)
	badBytes2, _ := json.Marshal(rec2)
	save([]string{string(badBytes2), lines[1]})
	rep, _ = VerifyFile(chain)
	if rep.OK || rep.BrokenSeq != 1 || !strings.Contains(rep.Reason, "UTC") {
		t.Fatalf("non-UTC offset timestamp must be rejected: %+v", rep)
	}

	// 记录携带未知字段（链行必须精确匹配记录契约）。
	extra := strings.Replace(lines[0], `{"action"`, `{"extra":1,"action"`, 1)
	save([]string{extra, lines[1]})
	rep, _ = VerifyFile(chain)
	if rep.OK {
		t.Fatalf("unknown fields in chain line must be rejected: %+v", rep)
	}

	// 尾部撕裂（未经 heal 的文件）：报告断链位置；lastLineSeq 应定位到尾行 seq。
	torn := append([]byte(strings.Join([]string{lines[0], lines[1]}, "\n")+"\n"), []byte(`{"seq":3,"action":"hal`)...)
	os.WriteFile(chain, torn, 0o600)
	rep, _ = VerifyFile(chain)
	if rep.OK {
		t.Fatalf("torn tail must not verify: %+v", rep)
	}
	if rep.Reason != "last line is not newline-terminated (torn write)" {
		t.Fatalf("torn tail reason: %+v", rep)
	}
	if rep.BrokenSeq != 3 {
		t.Fatalf("torn tail should locate seq 3: %+v", rep)
	}
}

func TestVerifyErrorCarriesPosition(t *testing.T) {
	e := &VerifyError{Report: VerifyReport{OK: false, BrokenSeq: 7, Reason: "hash mismatch: record content was tampered"}}
	msg := e.Error()
	if !strings.Contains(msg, "7") || !strings.Contains(msg, "tampered") {
		t.Fatalf("VerifyError message lacks position: %s", msg)
	}
}

func TestOpenChainPathRequiredAndDirFailures(t *testing.T) {
	if _, err := Open(Options{}); err == nil || !strings.Contains(err.Error(), "ChainPath") {
		t.Fatalf("empty chain path must error: %v", err)
	}
	// 目录不可创建（父路径是文件）。
	f := filepath.Join(t.TempDir(), "plainfile")
	os.WriteFile(f, []byte("x"), 0o644)
	if _, err := Open(Options{ChainPath: filepath.Join(f, "sub", "audit.jsonl")}); err == nil {
		t.Fatalf("uncreatable dir must error")
	}
}

func TestFlushEdgeCases(t *testing.T) {
	dir := t.TempDir()
	chain := filepath.Join(dir, "audit.jsonl")

	// Sink 关闭时 Flush 为 no-op。
	l, err := Open(Options{ChainPath: chain})
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Flush(nil); err != nil {
		t.Fatalf("flush without sink: %v", err)
	}
	if l.Backlog() != 0 {
		t.Fatalf("no sink means no backlog")
	}
	l.Close()

	// MaxBatch 分批：两轮 Flush 全部投递。
	var mu sync.Mutex
	var got []uint64
	sink := SinkFunc(func(ctx context.Context, batch []OutboxEntry, head Head) error {
		mu.Lock()
		defer mu.Unlock()
		for _, e := range batch {
			got = append(got, e.Seq)
		}
		return nil
	})
	l2, err := Open(Options{ChainPath: chain, Sink: sink, MaxBatch: 3, BacklogLimit: 100})
	if err != nil {
		t.Fatal(err)
	}
	defer l2.Close()
	for i := 0; i < 5; i++ {
		if _, err := l2.AppendResult("a", "s", "batched", nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := l2.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if l2.Backlog() != 2 {
		t.Fatalf("partial batch flush left %d, want 2", l2.Backlog())
	}
	if err := l2.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if l2.Backlog() != 0 || len(got) != 5 {
		t.Fatalf("batches not drained: backlog=%d got=%v", l2.Backlog(), got)
	}

	// Outbox 文件随投递逐轮压缩至空。
	data, _ := os.ReadFile(l2.opts.OutboxPath)
	if len(data) != 0 {
		t.Fatalf("outbox must compact to empty: %q", data)
	}
}

// 测试辅助别名（避免在测试文件中重复导入）。
func TestCloseIsIdempotentSafe(t *testing.T) {
	dir := t.TempDir()
	l, err := Open(Options{ChainPath: filepath.Join(dir, "audit.jsonl")})
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

func TestHeadAccessorOnFreshLedger(t *testing.T) {
	dir := t.TempDir()
	l, _ := Open(Options{ChainPath: filepath.Join(dir, "audit.jsonl")})
	defer l.Close()
	seq, hash := l.Head()
	if seq != 0 || hash != ZeroHash {
		t.Fatalf("fresh head wrong: %d %s", seq, hash)
	}
	rep, err := VerifyFile(filepath.Join(dir, "audit.jsonl"))
	if err != nil || !rep.OK {
		t.Fatalf("empty chain must verify: %+v %v", rep, err)
	}
}

func TestIsUnavailableWrapping(t *testing.T) {
	wrapped := errors.Join(errors.New("outer"), &UnavailableError{Op: "x", Detail: "y"})
	if !IsUnavailable(wrapped) {
		t.Fatalf("join-wrapped unavailable must be detected")
	}
	if IsUnavailable(errors.New("plain")) {
		t.Fatalf("plain error must not be unavailable")
	}
}
