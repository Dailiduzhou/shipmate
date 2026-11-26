package audit

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/gowebpki/jcs"
)

// TestHashChainKnownAnswer 锚定哈希链公式本身：对一组固定字段值，
// 独立计算 JCS 规范化字节流与 sha256(prev_hash_ascii + canonical) 并与
// 写死的预期 hex 比对，防止 canonicalRecord / computeHash 实现漂移。
func TestHashChainKnownAnswer(t *testing.T) {
	// 固定 fixture（所有字段值在编译期确定）。
	zeroHash := ZeroHash
	rec := map[string]any{
		"seq":        uint64(1),
		"timestamp":  "2026-01-01T00:00:00Z",
		"actor":      "test-actor",
		"session_id": "sess-1",
		"action":     "test-action",
		"phase":      "result",
		"payload":    map[string]any{"count": 1},
		"prev_hash":  zeroHash,
	}

	// 独立 JCS 规范化（不复用 canonicalRecord，直接调用 jcs.Transform）。
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	canonical, err := jcs.Transform(raw)
	if err != nil {
		t.Fatalf("jcs transform: %v", err)
	}

	// 写死的预期规范化字节流。
	wantCanonical := `{"action":"test-action","actor":"test-actor","payload":{"count":1},"phase":"result","prev_hash":"0000000000000000000000000000000000000000000000000000000000000000","seq":1,"session_id":"sess-1","timestamp":"2026-01-01T00:00:00Z"}`
	if string(canonical) != wantCanonical {
		t.Fatalf("canonical bytes drifted:\nwant %s\ngot  %s", wantCanonical, canonical)
	}

	// 独立哈希计算：sha256(ascii(prev_hash) + canonical_bytes)。
	h := sha256.New()
	h.Write([]byte(zeroHash))
	h.Write(canonical)
	wantHash := "5835a4d2a3d24fe29f51ddfbcdd6c272e18575ef630eab5fa53e4d7625805cb6"
	gotHash := hex.EncodeToString(h.Sum(nil))
	if gotHash != wantHash {
		t.Fatalf("hash mismatch: want %s, got %s", wantHash, gotHash)
	}

	// 交叉验证：audit 包的 computeHash 与独立计算一致。
	if pkgHash := computeHash(zeroHash, canonical); pkgHash != wantHash {
		t.Fatalf("computeHash drifted: want %s, got %s", wantHash, pkgHash)
	}

	// 交叉验证：canonicalRecord 与独立 JCS 一致。
	pkgCanonical, err := canonicalRecord(rec)
	if err != nil {
		t.Fatalf("canonicalRecord: %v", err)
	}
	if string(pkgCanonical) != wantCanonical {
		t.Fatalf("canonicalRecord drifted: want %s, got %s", wantCanonical, pkgCanonical)
	}

	// 将该行写入链文件并复验：VerifyFile 必须接受且链头哈希一致。
	withHash := map[string]any{}
	for k, v := range rec {
		withHash[k] = v
	}
	withHash["hash"] = wantHash
	line, err := canonicalRecord(withHash)
	if err != nil {
		t.Fatalf("canonicalRecord with hash: %v", err)
	}
	chain := filepath.Join(t.TempDir(), "audit.jsonl")
	if err := os.WriteFile(chain, append(line, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	report, err := VerifyFile(chain)
	if err != nil {
		t.Fatalf("VerifyFile: %v", err)
	}
	if !report.OK || report.HeadSeq != 1 || report.HeadHash != wantHash {
		t.Fatalf("known-answer chain must verify: %+v", report)
	}
}
