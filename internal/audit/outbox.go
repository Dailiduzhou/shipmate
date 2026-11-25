package audit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"time"
)

// OutboxEntry 是持久 Outbox 的投递单元：外部只读日志端按 (seq, hash) 幂等去重，
// 重复投递不破坏外部链。
type OutboxEntry struct {
	Seq    uint64 `json:"seq"`
	Record Record `json:"record"`
}

func newOutboxEntry(rec Record) OutboxEntry {
	return OutboxEntry{Seq: rec.Seq, Record: rec}
}

func (e OutboxEntry) encode() ([]byte, error) {
	line, err := json.Marshal(e)
	if err != nil {
		return nil, err
	}
	return append(line, '\n'), nil
}

// Head 是随每批投递锚定的当前链头。
type Head struct {
	Seq  uint64 `json:"seq"`
	Hash string `json:"hash"`
}

// Sink 将一批已入链记录同步至外部只读日志端；Sync 必须幂等（同一 (seq, hash)
// 重复投递不产生副作用），失败时保留条目以便下轮重试。
type Sink interface {
	Sync(ctx context.Context, batch []OutboxEntry, head Head) error
}

// SinkFunc 适配函数签名至 Sink。
type SinkFunc func(ctx context.Context, batch []OutboxEntry, head Head) error

func (f SinkFunc) Sync(ctx context.Context, batch []OutboxEntry, head Head) error {
	return f(ctx, batch, head)
}

// httpEnvelope 是 HTTPSink 的请求体结构。
type httpEnvelope struct {
	Entries []OutboxEntry `json:"entries"`
	Head    Head          `json:"head"`
}

// HTTPSink 将 Outbox 批量 POST 至外部只读日志端（须按 (seq, hash) 幂等去重）。
type HTTPSink struct {
	endpoint string
	client   *http.Client
}

// NewHTTPSink 创建外部锚定客户端。端点来自受信配置；只使用验证证书的
// 标准 HTTPS 传输，不跟随重定向。可通过 client 配置 CA 或客户端证书。
func NewHTTPSink(endpoint string, client *http.Client) (*HTTPSink, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("audit: anchor endpoint must be an absolute HTTPS URL without credentials, query or fragment")
	}
	c := http.Client{Timeout: 10 * time.Second}
	if client != nil {
		c = *client
	}
	transport := c.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	t, ok := transport.(*http.Transport)
	if !ok || (t.TLSClientConfig != nil && t.TLSClientConfig.InsecureSkipVerify) || t.DialTLSContext != nil || t.DialTLS != nil {
		return nil, errors.New("audit: anchor transport must verify TLS certificates")
	}
	c.Transport = t.Clone()
	c.Jar = nil
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if c.Timeout <= 0 {
		c.Timeout = 10 * time.Second
	}
	return &HTTPSink{endpoint: u.String(), client: &c}, nil
}

func (s *HTTPSink) Sync(ctx context.Context, batch []OutboxEntry, head Head) error {
	body, err := json.Marshal(httpEnvelope{Entries: batch, Head: head})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("anchor endpoint returned HTTP %d", resp.StatusCode)
	}
	return nil
}

// StartSyncer 启动周期投递循环，直到 ctx 结束。
func (l *Ledger) StartSyncer(ctx context.Context) {
	interval := func() time.Duration {
		l.mu.Lock()
		defer l.mu.Unlock()
		return l.opts.SyncInterval
	}()
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				// 投递失败仅体现为 backlog 增长与 Flush 返回错误；由调用方定期锚定。
				_ = l.Flush(ctx)
			}
		}
	}()
}

// Flush 执行一轮投递：仅上浮已确认落链（seq <= headSeq）的条目，
// 防止链写失败产生的幻影条目到达外部日志。全部投递成功后原子压缩 Outbox 文件。
func (l *Ledger) Flush(ctx context.Context) error {
	l.flushMu.Lock()
	defer l.flushMu.Unlock()
	l.mu.Lock()
	if l.opts.Sink == nil {
		l.mu.Unlock()
		return nil
	}
	var deliverable []OutboxEntry
	for i := len(l.pending) - 1; i >= 0; i-- {
		if l.pending[i].Seq <= l.headSeq {
			deliverable = l.pending[:i+1]
			break
		}
	}
	if len(deliverable) == 0 {
		l.mu.Unlock()
		return nil
	}
	// 单批上限截断，避免单次请求过大。
	if l.opts.MaxBatch > 0 && len(deliverable) > l.opts.MaxBatch {
		deliverable = deliverable[:l.opts.MaxBatch]
	}
	head := Head{Seq: l.headSeq, Hash: l.headHash}
	batch := append([]OutboxEntry(nil), deliverable...)
	for i := range batch {
		batch[i].Record.Payload = maps.Clone(batch[i].Record.Payload)
	}
	l.mu.Unlock()

	if err := l.opts.Sink.Sync(ctx, batch, head); err != nil {
		return err
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	// 投递期间仅可能发生追加（前缀不变），移除已投递前缀即可。
	l.pending = append([]OutboxEntry(nil), l.pending[len(deliverable):]...)
	if err := l.persistOutboxLocked(); err != nil {
		l.poisoned = true
		return &UnavailableError{Op: "outbox_compact", Detail: err.Error()}
	}
	return nil
}

// persistOutboxLocked 将剩余未投递条目原子写回 Outbox 文件（调用方必须持有 l.mu）。
// rename 后旧句柄指向已被替换的 inode，必须重开以继续追加后续条目。
func (l *Ledger) persistOutboxLocked() error {
	if l.outbox == nil {
		return nil
	}
	var buf bytes.Buffer
	for _, e := range l.pending {
		line, err := e.encode()
		if err != nil {
			return err
		}
		buf.Write(line)
	}
	if err := atomicWriteFile(l.opts.OutboxPath, buf.Bytes(), 0o600); err != nil {
		return err
	}
	if err := l.outbox.Close(); err != nil {
		return err
	}
	store, err := openFileStore(l.opts.OutboxPath, 0o600)
	if err != nil {
		return err
	}
	l.outbox = store
	return nil
}

// compile-time: *HTTPSink 实现 Sink。
var _ Sink = (*HTTPSink)(nil)
