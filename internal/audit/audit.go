// Package audit 实现 RFC 8785 (JCS) 规范化的哈希链审计账本：跨边界动作在执行
// 外部副作用前必须先完成 intent 记录写入并 fsync；链本地写入失败或持久 Outbox
// 未同步积压超过配置上限时返回 ERR_AUDIT_UNAVAILABLE，调用方必须立即拒绝
// 请求（HTTP 503 / 非零退出，Fail-Closed）。
//
// 字段结构与算法约定（对齐 internal/AGENTS.md）：
//   - 单条记录字段：seq(单调 uint64)、timestamp(RFC3339Nano UTC)、actor、
//     session_id、action、phase(intent|result|rejected)、payload、prev_hash、hash；
//   - hash = hex(sha256( ascii(prev_hash) + JCS(record 去除 hash 后的规范字节流) ))，
//     首条记录 prev_hash 固定为 64 个 '0'；
//   - 链文件每行即该记录的 JCS 规范化 JSON（Canonical JSONL），可直接离线复验；
//   - 外部只读日志端经持久 Outbox 批量投递，并随每批锚定当前链头 (seq, hash)。
package audit

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ErrCodeAuditUnavailable 是审计不可用（Fail-Closed）时对调用方暴露的唯一错误码。
const ErrCodeAuditUnavailable = "ERR_AUDIT_UNAVAILABLE"

// Phase 枚举：外部动作前后分别落盘 intent 与 result；策略拒绝落盘 rejected。
const (
	PhaseIntent   = "intent"
	PhaseResult   = "result"
	PhaseRejected = "rejected"
)

// ZeroHash 是链首记录的 prev_hash（64 位小写 '0'）。
const ZeroHash = "0000000000000000000000000000000000000000000000000000000000000000"

// maxSeqBound 限制 seq 不超过 IEEE-754 双精度整数精确域（I-JSON 交互安全），
// 哈希链在此界内序列化完全可重现。
const maxSeqBound = uint64(1) << 53

// Record 是哈希链单条记录；JSON 字段顺序无关（JCS 排序），存储行即规范形态。
type Record struct {
	Seq       uint64         `json:"seq"`
	Timestamp string         `json:"timestamp"`
	Actor     string         `json:"actor"`
	SessionID string         `json:"session_id"`
	Action    string         `json:"action"`
	Phase     string         `json:"phase"`
	Payload   map[string]any `json:"payload"`
	PrevHash  string         `json:"prev_hash"`
	Hash      string         `json:"hash"`
}

// UnavailableError 表示审计链当前不可用，调用方必须 Fail-Closed（拒绝外部副作用）。
type UnavailableError struct {
	Op     string
	Detail string
}

func (e *UnavailableError) Error() string {
	return ErrCodeAuditUnavailable + " (" + e.Op + "): " + e.Detail
}

// IsUnavailable 判定 err 是否为审计不可用错误。
func IsUnavailable(err error) bool {
	var ue *UnavailableError
	return errors.As(err, &ue)
}

// Options 配置账本打开行为。
type Options struct {
	// ChainPath 为链文件路径（Canonical JSONL，文件权限 0600）；必填。
	ChainPath string
	// OutboxPath 为持久 Outbox 路径；为零时取 ChainPath + ".outbox.jsonl"。
	OutboxPath string
	// PayloadSchema 为受信启动配置；Open 后不得修改。
	PayloadSchema PayloadSchema
	// BacklogLimit 为 Outbox 未投递条目上限，默认 512；超过即 Fail-Closed。
	BacklogLimit int
	// Sink 为外部只读日志端客户端；nil 时 Outbox 整体停用（仅本地哈希链）。
	// 生产 Broker 必须配置 Sink。
	Sink Sink
	// SyncInterval 为 StartSyncer 轮询间隔，默认 2s。
	SyncInterval time.Duration
	// Now 为时间源注入（测试用），默认 time.Now。
	Now func() time.Time
	// MaxBatch 为单批投递条数上限，默认 256。
	MaxBatch int
}

func (o *Options) fill() {
	if o.BacklogLimit <= 0 {
		o.BacklogLimit = 512
	}
	if o.OutboxPath == "" && o.ChainPath != "" {
		o.OutboxPath = o.ChainPath + ".outbox.jsonl"
	}
	if o.SyncInterval <= 0 {
		o.SyncInterval = 2 * time.Second
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.MaxBatch <= 0 {
		o.MaxBatch = 256
	}
}

// Ledger 是进程内哈希链账本：串行化追加、链头缓存、Outbox 投递与崩溃自愈。
type Ledger struct {
	flushMu sync.Mutex
	mu      sync.Mutex
	opts    Options
	chain   recordStore
	outbox  recordStore // Sink == nil 时为 nil
	pending []OutboxEntry

	headSeq  uint64
	headHash string

	// poisoned 在任一持久化步骤失败后置位：本进程内后续追加一律
	// Fail-Closed，恢复路径为进程重启（Open 时全链校验 + Outbox 收敛）。
	poisoned bool
}

// recordStore 抽象链/Outboxes 的追加与落盘原语，测试可注入失败存储。
type recordStore interface {
	AppendLine(line []byte) error
	Sync() error
	Close() error
}

// Open 打开或创建审计账本：
//  1. 修复崩溃遗留的残缺尾行（无 '\n' 结尾的行视为未完成的写入，直接截断，
//     其对应的外部副作用因 Fail-Closed 从未发生）；
//  2. 对既有链做全量哈希链校验，任何篡改立即以 *VerifyError 拒绝服务；
//  3. 载入持久 Outbox 未投递条目并剔除“链外幻影”（seq > 链头）条目。
func Open(opts Options) (*Ledger, error) {
	opts.fill()
	if opts.ChainPath == "" {
		return nil, errors.New("audit: Options.ChainPath is required")
	}
	if err := os.MkdirAll(filepath.Dir(opts.ChainPath), 0o700); err != nil {
		return nil, fmt.Errorf("audit: create ledger dir: %w", err)
	}
	if _, err := healTornTail(opts.ChainPath, 0o600); err != nil {
		return nil, err
	}

	data, err := os.ReadFile(opts.ChainPath)
	if err != nil {
		return nil, fmt.Errorf("audit: read chain: %w", err)
	}
	report, verifyErr := verifyData(data)
	if verifyErr != nil {
		return nil, verifyErr
	}
	if !report.OK {
		return nil, &VerifyError{Report: report}
	}

	l := &Ledger{opts: opts, headSeq: report.HeadSeq, headHash: report.HeadHash}
	if l.headHash == "" {
		l.headHash = ZeroHash
	}
	chain, err := openFileStore(opts.ChainPath, 0o600)
	if err != nil {
		return nil, err
	}
	l.chain = chain

	if opts.Sink != nil {
		pending, err := loadPendingAfterBoot(opts.OutboxPath, report.HeadSeq)
		if err != nil {
			chain.Close()
			return nil, err
		}
		if err := validatePending(pending, data, opts.PayloadSchema); err != nil {
			chain.Close()
			return nil, err
		}
		l.pending = pending
		outboxStore, err := openFileStore(opts.OutboxPath, 0o600)
		if err != nil {
			chain.Close()
			return nil, err
		}
		l.outbox = outboxStore
		if err := l.persistOutboxLocked(); err != nil {
			chain.Close()
			outboxStore.Close()
			return nil, err
		}
	}
	return l, nil
}

// AppendIntent 在调用任何外部副作用前落盘 intent 记录；返回落盘后的记录
// 或 ERR_AUDIT_UNAVAILABLE（调用方必须立即拒绝执行外部动作）。
func (l *Ledger) AppendIntent(actor, sessionID, action string, payload map[string]any) (Record, error) {
	return l.append(PhaseIntent, actor, sessionID, action, payload)
}

// AppendResult 在外部副作用完成后落盘 result 记录。
func (l *Ledger) AppendResult(actor, sessionID, action string, payload map[string]any) (Record, error) {
	return l.append(PhaseResult, actor, sessionID, action, payload)
}

// AppendRejected 在策略层拒绝请求时落盘 rejected 记录（如 SEC03/SEC08 拒绝证据）。
func (l *Ledger) AppendRejected(actor, sessionID, action string, payload map[string]any) (Record, error) {
	return l.append(PhaseRejected, actor, sessionID, action, payload)
}

func (l *Ledger) append(phase, actor, sessionID, action string, payload map[string]any) (Record, error) {
	switch phase {
	case PhaseIntent, PhaseResult, PhaseRejected:
	default:
		return Record{}, fmt.Errorf("audit: invalid phase %q", phase)
	}
	if action == "" {
		return Record{}, errors.New("audit: action must not be empty")
	}
	payload, err := l.opts.PayloadSchema.project(action, payload)
	if err != nil {
		return Record{}, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.poisoned {
		return Record{}, &UnavailableError{Op: "append", Detail: "ledger poisoned by previous fsync failure; reopen required"}
	}
	if l.opts.Sink != nil && len(l.pending) >= l.opts.BacklogLimit {
		return Record{}, &UnavailableError{
			Op:     "append",
			Detail: "outbox backlog " + strconv.Itoa(len(l.pending)) + " >= limit " + strconv.Itoa(l.opts.BacklogLimit),
		}
	}

	rec := Record{
		Seq:       l.headSeq + 1,
		Timestamp: l.opts.Now().UTC().Format(time.RFC3339Nano),
		Actor:     actor,
		SessionID: sessionID,
		Action:    action,
		Phase:     phase,
		Payload:   payload,
		PrevHash:  l.headHash,
	}
	if rec.Seq >= maxSeqBound {
		return Record{}, &UnavailableError{Op: "append", Detail: "sequence counter beyond I-JSON interop bound"}
	}
	canonicalNoHash, err := canonicalRecord(recordMap(rec, false))
	if err != nil {
		return Record{}, fmt.Errorf("audit: invalid payload: %w", err)
	}
	rec.Hash = computeHash(rec.PrevHash, canonicalNoHash)

	// 先写意图（Outbox → 链，均强制 fsync），任一步失败即 Fail-Closed：
	// 投递器仅上浮已入链的 seq，链外条目不会被外部日志看到，重启时被剔除。
	if l.outbox != nil {
		entry := newOutboxEntry(rec)
		if err := writeOutboxLine(l.outbox, entry); err != nil {
			l.poisoned = true
			return Record{}, &UnavailableError{Op: "outbox_write", Detail: err.Error()}
		}
	}
	line, err := canonicalRecord(recordMap(rec, true))
	if err != nil {
		return Record{}, &UnavailableError{Op: "chain_encode", Detail: err.Error()}
	}
	// 链写入并强制 fsync：本步成功前调用方不得执行任何外部副作用。
	if err := l.chain.AppendLine(append(line, '\n')); err != nil {
		l.poisoned = true
		return Record{}, &UnavailableError{Op: "chain_write", Detail: err.Error()}
	}
	if err := l.chain.Sync(); err != nil {
		l.poisoned = true
		return Record{}, &UnavailableError{Op: "chain_sync", Detail: err.Error()}
	}
	l.headSeq = rec.Seq
	l.headHash = rec.Hash
	if l.outbox != nil {
		l.pending = append(l.pending, newOutboxEntry(rec))
		rec.Payload = maps.Clone(rec.Payload)
	}
	return rec, nil
}

// Never externalize a legacy payload or an Outbox record that differs from the
// already-verified chain. The on-disk chain itself is not rewritten.
func validatePending(entries []OutboxEntry, chain []byte, allowed PayloadSchema) error {
	if len(entries) == 0 {
		return nil
	}
	lines := bytes.Split(chain, []byte{'\n'})
	for _, entry := range entries {
		rec := entry.Record
		if _, err := allowed.project(rec.Action, rec.Payload); err != nil {
			return &UnavailableError{Op: "outbox_verify", Detail: "pending record violates metadata policy"}
		}
		committed, _ := parseRecord(lines[entry.Seq-1])
		canonical, err := canonicalRecord(recordMap(rec, false))
		if err != nil || rec.Seq != entry.Seq || rec.Hash != committed.Hash || computeHash(rec.PrevHash, canonical) != committed.Hash {
			return &UnavailableError{Op: "outbox_verify", Detail: "pending record differs from verified chain"}
		}
	}
	return nil
}

// Head 返回当前链头。
func (l *Ledger) Head() (seq uint64, hash string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.headSeq, l.headHash
}

// Backlog 返回 Outbox 中未投递条目数（Sink 停用时为 0）。
func (l *Ledger) Backlog() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.opts.Sink == nil {
		return 0
	}
	return len(l.pending)
}

// Close 关闭链与 Outbox 文件句柄；投递器生命周期由调用方 ctx 控制。
func (l *Ledger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	var firstErr error
	if err := l.chain.Close(); err != nil {
		firstErr = err
	}
	if l.outbox != nil {
		if err := l.outbox.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// ---------------------------------------------------------------------------
// 哈希链校验
// ---------------------------------------------------------------------------

// VerifyReport 是链校验结果；BrokenSeq 精确定位第一条断链记录的序号（0 表示完好）。
type VerifyReport struct {
	OK        bool
	Records   uint64
	HeadSeq   uint64
	HeadHash  string
	BrokenSeq uint64
	Reason    string
}

// VerifyError 在 Open 发现既有链被篡改/损坏时返回。
type VerifyError struct {
	Report VerifyReport
}

func (e *VerifyError) Error() string {
	return "ERR_AUDIT_CHAIN_TAMPERED: seq " + strconv.FormatUint(e.Report.BrokenSeq, 10) + ": " + e.Report.Reason
}

// VerifyChain 对当前链文件做全量复验。
func (l *Ledger) VerifyChain() (VerifyReport, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	data, err := os.ReadFile(l.opts.ChainPath)
	if err != nil {
		return VerifyReport{}, err
	}
	report, verr := verifyData(data)
	if verr != nil {
		return report, verr
	}
	return report, nil
}

// VerifyFile 复验指定链文件（供证据包 audit-chain-verify.json 与离线审计使用）。
func VerifyFile(path string) (VerifyReport, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return VerifyReport{}, err
	}
	report, verr := verifyData(data)
	if verr != nil {
		return report, verr
	}
	return report, nil
}

func verifyData(data []byte) (VerifyReport, error) {
	report := VerifyReport{OK: true, HeadHash: ZeroHash}
	if len(data) == 0 {
		// 空链文件是合法初始状态。
		report.HeadHash = ZeroHash
		return report, nil
	}
	if data[len(data)-1] != '\n' {
		// 调用方应先 healTornTail；此处防御性报告损坏位置。
		report.OK = false
		report.Reason = "last line is not newline-terminated (torn write)"
		// 尽力定位断链序号为尾行序号。
		if seq, ok := lastLineSeq(data); ok {
			report.BrokenSeq = seq
		}
		return report, nil
	}
	var prevHash = ZeroHash
	var expected uint64 = 1
	rest := data
	for len(rest) > 0 {
		nl := indexByte(rest, '\n')
		if nl < 0 {
			report.OK = false
			report.BrokenSeq = expected
			report.Reason = "torn line"
			return report, nil
		}
		line := rest[:nl]
		rest = rest[nl+1:]
		rec, reason := parseRecord(line)
		if reason != "" {
			if report.OK {
				report.OK = false
				report.BrokenSeq = expected
				report.Reason = reason
			}
			// 首错即为断链点，返回。
			return report, nil
		}
		if rec.Seq != expected {
			report.OK = false
			report.BrokenSeq = rec.Seq
			report.Reason = fmt.Sprintf("seq %d out of order, expected %d", rec.Seq, expected)
			return report, nil
		}
		if rec.PrevHash != prevHash {
			report.OK = false
			report.BrokenSeq = rec.Seq
			report.Reason = "prev_hash does not match previous record hash"
			return report, nil
		}
		canonicalNoHash, err := canonicalRecord(recordMap(rec, false))
		if err != nil {
			report.OK = false
			report.BrokenSeq = rec.Seq
			report.Reason = "payload re-canonicalization failed: " + err.Error()
			return report, nil
		}
		if want := computeHash(rec.PrevHash, canonicalNoHash); want != rec.Hash {
			report.OK = false
			report.BrokenSeq = rec.Seq
			report.Reason = "hash mismatch: record content was tampered"
			return report, nil
		}
		if _, err := time.Parse(time.RFC3339Nano, rec.Timestamp); err != nil {
			report.OK = false
			report.BrokenSeq = rec.Seq
			report.Reason = "timestamp not RFC3339Nano UTC"
			return report, nil
		}
		if !strings.HasSuffix(rec.Timestamp, "Z") {
			report.OK = false
			report.BrokenSeq = rec.Seq
			report.Reason = "timestamp not UTC (must end with Z)"
			return report, nil
		}
		prevHash = rec.Hash
		report.Records = rec.Seq
		report.HeadSeq = rec.Seq
		report.HeadHash = rec.Hash
		expected++
	}
	return report, nil
}

// parseRecord 校验行结构；返回解析记录与不可继续的理由（空串即合法）。
func parseRecord(line []byte) (Record, string) {
	if len(line) == 0 {
		return Record{}, "empty line"
	}
	var rec Record
	dec := json.NewDecoder(newByteReader(line))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rec); err != nil {
		return Record{}, "line is not a canonical audit record: " + err.Error()
	}
	if rec.Phase != PhaseIntent && rec.Phase != PhaseResult && rec.Phase != PhaseRejected {
		return rec, "invalid phase " + strconv.Quote(rec.Phase)
	}
	return rec, ""
}

// recordMap 生成记录的可序列化映射；includeHash 控制是否携带 hash 字段
// （哈希计算域必须排除 hash 本身）。
func recordMap(rec Record, includeHash bool) map[string]any {
	m := map[string]any{
		"seq":        rec.Seq,
		"timestamp":  rec.Timestamp,
		"actor":      rec.Actor,
		"session_id": rec.SessionID,
		"action":     rec.Action,
		"phase":      rec.Phase,
		"payload":    rec.Payload,
		"prev_hash":  rec.PrevHash,
	}
	if includeHash {
		m["hash"] = rec.Hash
	}
	return m
}

// computeHash 计算 hash = hex(sha256( ascii(prev_hash) + canonical_bytes ))。
func computeHash(prevHash string, canonicalBytes []byte) string {
	h := sha256.New()
	h.Write([]byte(prevHash))
	h.Write(canonicalBytes)
	return hex.EncodeToString(h.Sum(nil))
}

func indexByte(b []byte, c byte) int {
	for i := range b {
		if b[i] == c {
			return i
		}
	}
	return -1
}
