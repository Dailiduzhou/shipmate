package sandbox

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// SnapshotStore 是不可变快照的内容寻址库（跨信任面唯一“冻结登记”入口）：
//   - Mint() 在一次流式写入中完成 哈希计算 → 临时文件 → fsync → 原子改名；
//   - 归档文件名即内容 SHA256（snapshot_id），meta 副档记录全部铸造会话（归属账本）；
//   - Open() 强制校验会话归属与归档字节哈希，任何不符直接 Fail-Closed；
//   - Reconcile() 清理临时残留与无 meta 的孤儿归档；ReapOlderThan 执行保留期回收。
type SnapshotStore struct {
	root   string
	limits ArchiveLimits

	mu    sync.RWMutex
	index map[string]*snapshotMeta
}

type minterEvent struct {
	SessionID string    `json:"session_id"`
	MintedAt  time.Time `json:"minted_at"`
}

type snapshotMeta struct {
	ID         string           `json:"id"`
	SizeBytes  int64            `json:"size_bytes"`
	FileCount  int64            `json:"file_count"`
	DirCount   int64            `json:"dir_count"`
	Skipped    []SkipRecord     `json:"skipped"`
	SkippedAgg map[string]int64 `json:"skipped_agg"`
	TruncSk    bool             `json:"skipped_truncated"`
	Minters    []minterEvent    `json:"minters"`
}

// NewSnapshotStore 打开（必要时创建）快照库并从 meta 副档装载既有索引。
func NewSnapshotStore(root string, limits ArchiveLimits) (*SnapshotStore, error) {
	if root == "" {
		return nil, fmt.Errorf("%w: snapshot store root empty", ErrInvalidSpec)
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	if limits.MaxTotalBytes <= 0 {
		limits = DefaultArchiveLimits()
	}
	s := &SnapshotStore{root: root, limits: limits, index: map[string]*snapshotMeta{}}
	if err := s.loadIndex(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *SnapshotStore) archivePath(id string) string { return filepath.Join(s.root, id+".tar") }
func (s *SnapshotStore) metaPath(id string) string    { return filepath.Join(s.root, id+".meta.json") }

// Paths 返回快照库根目录（ReapReport 汇总用）。
func (s *SnapshotStore) Paths() string { return s.root }

func validSnapshotID(id string) bool {
	if len(id) != 64 {
		return false
	}
	for _, c := range id {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// loadIndex 从磁盘 meta 副档重建索引（守护进程重启后历史快照依旧可用）。
func (s *SnapshotStore) loadIndex() error {
	entries, err := os.ReadDir(s.root)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".meta.json") {
			continue
		}
		f, err := os.Open(filepath.Join(s.root, e.Name()))
		if err != nil {
			continue
		}
		meta, derr := DecodeStrict[snapshotMeta](f, 4<<20, e.Name())
		f.Close()
		if derr != nil {
			continue // 解码失败的副档由 Reconcile 依据孤儿规则清理
		}
		if _, serr := os.Stat(s.archivePath(meta.ID)); serr != nil {
			continue
		}
		s.index[meta.ID] = &meta
	}
	return nil
}

// shaWriter 流式累计字节量并计算 SHA256（哈希覆盖写入的全部归档字节）。
type shaWriter struct {
	h    hash.Hash
	size int64
	w    io.Writer
}

func newSHAWriter(w io.Writer) *shaWriter {
	return &shaWriter{h: sha256.New(), w: w}
}

func (s *shaWriter) Write(p []byte) (int, error) {
	if _, err := s.h.Write(p); err != nil {
		return 0, err
	}
	n, err := s.w.Write(p)
	s.size += int64(n)
	return n, err
}

func (s *shaWriter) digest() string { return hex.EncodeToString(s.h.Sum(nil)) }

// Mint 是唯一铸造入口：fill 负责把确定性归档写入传入 writer 并返回统计，
// 且在空归档时必须返回错误（WriteDirArchive / SanitizeTarStream 已保证）。
func (s *SnapshotStore) Mint(sessionID string, fill func(w io.Writer) (ArchiveStats, error)) (SnapshotRef, error) {
	if sessionID == "" {
		return SnapshotRef{}, fmt.Errorf("%w: mint requires session id", ErrInvalidSpec)
	}
	tmp, err := os.CreateTemp(s.root, ".mint-*.tar")
	if err != nil {
		return SnapshotRef{}, err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	hw := newSHAWriter(tmp)

	stats, ferr := fill(hw)
	if ferr != nil {
		tmp.Close()
		return SnapshotRef{}, ferr
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return SnapshotRef{}, err
	}
	if err := tmp.Close(); err != nil {
		return SnapshotRef{}, err
	}
	if hw.size == 0 || stats.FileCount == 0 {
		return SnapshotRef{}, ErrWorkspaceEmpty
	}
	id := hw.digest()
	if err := os.Rename(tmpName, s.archivePath(id)); err != nil {
		return SnapshotRef{}, err
	}
	now := time.Now().UTC()

	s.mu.Lock()
	meta, ok := s.index[id]
	if !ok {
		meta = &snapshotMeta{
			ID: id, SizeBytes: hw.size, FileCount: stats.FileCount, DirCount: stats.DirCount,
			Skipped: stats.Skipped, SkippedAgg: stats.SkippedAgg, TruncSk: stats.TruncSk,
		}
		s.index[id] = meta
	}
	meta.SizeBytes = hw.size
	owned := false
	for _, m := range meta.Minters {
		if m.SessionID == sessionID {
			owned = true
			break
		}
	}
	if !owned {
		meta.Minters = append(meta.Minters, minterEvent{SessionID: sessionID, MintedAt: now})
	}
	payload, jerr := json.Marshal(meta)
	s.mu.Unlock()
	if jerr != nil {
		return SnapshotRef{}, jerr
	}
	if err := AtomicWriteFile(s.metaPath(id), payload, 0o600); err != nil {
		return SnapshotRef{}, err
	}
	return SnapshotRef{
		ID: id, SessionID: sessionID, CreatedAt: now,
		SizeBytes: hw.size, FileCount: stats.FileCount, Skipped: stats.Skipped,
	}, nil
}

// Open 按 (sessionID, snapshotID) 打开归档：归属与完整性两道校验均失败即拒绝。
// 归档字节哈希逐次复算（消费侧唯一可信凭据是内容哈希本身）。
func (s *SnapshotStore) Open(sessionID, snapshotID string) (string, SnapshotRef, error) {
	if !validSnapshotID(snapshotID) {
		return "", SnapshotRef{}, fmt.Errorf("%w: snapshot id malformed", ErrRelPathEscape)
	}
	if sessionID == "" {
		return "", SnapshotRef{}, fmt.Errorf("%w: open requires session id", ErrInvalidSpec)
	}
	s.mu.RLock()
	meta, ok := s.index[snapshotID]
	s.mu.RUnlock()
	if !ok {
		return "", SnapshotRef{}, fmt.Errorf("%w: snapshot %s not found", ErrNotFound, snapshotID)
	}
	var firstMint time.Time
	owned := false
	for _, m := range meta.Minters {
		if m.SessionID == sessionID {
			owned = true
			if firstMint.IsZero() || m.MintedAt.Before(firstMint) {
				firstMint = m.MintedAt
			}
		}
	}
	if !owned {
		return "", SnapshotRef{}, fmt.Errorf("%w: snapshot %s not minted by session %s", ErrOwnership, snapshotID, "<redacted-session>")
	}
	path := s.archivePath(snapshotID)
	got, size, err := hashFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", SnapshotRef{}, fmt.Errorf("%w: snapshot %s archive missing", ErrNotFound, snapshotID)
		}
		return "", SnapshotRef{}, err
	}
	if got != snapshotID {
		return "", SnapshotRef{}, fmt.Errorf("%w: snapshot %s digest %s", ErrSnapshotCorrupt, snapshotID, got)
	}
	ref := SnapshotRef{
		ID: snapshotID, SessionID: sessionID, CreatedAt: firstMint,
		SizeBytes: size, FileCount: meta.FileCount, Skipped: meta.Skipped,
	}
	return path, ref, nil
}

// List 返回库内全部快照概览（运维观测用）。
func (s *SnapshotStore) List() []SnapshotRef {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]SnapshotRef, 0, len(s.index))
	for _, m := range s.index {
		out = append(out, SnapshotRef{
			ID: m.ID, SizeBytes: m.SizeBytes, FileCount: m.FileCount, Skipped: m.Skipped,
		})
	}
	return out
}

// Reconcile 清理：.mint-* 临时残留、无 meta 归档、无归档 meta、不可解码 meta。
func (s *SnapshotStore) Reconcile() (ReapReport, error) {
	var rep ReapReport
	entries, err := os.ReadDir(s.root)
	if err != nil {
		return rep, err
	}
	keep := map[string]bool{}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id := range s.index {
		keep[id] = true
	}
	for _, e := range entries {
		name := e.Name()
		full := filepath.Join(s.root, name)
		switch {
		case strings.HasPrefix(name, ".mint-"):
			_ = os.Remove(full)
		case strings.HasSuffix(name, ".tar"):
			id := strings.TrimSuffix(name, ".tar")
			if !keep[id] {
				_ = os.Remove(full)
				rep.RemovedSnapshotIDs = append(rep.RemovedSnapshotIDs, id)
			}
		case strings.HasSuffix(name, ".meta.json") && !strings.HasPrefix(name, "."):
			id := strings.TrimSuffix(name, ".meta.json")
			if !keep[id] {
				_ = os.Remove(full)
			}
		}
	}
	return rep, nil
}

// ReapOlderThan 删除最后铸造时间早于 cutoff 且不再被任何有效会话引用的快照。
func (s *SnapshotStore) ReapOlderThan(cutoff time.Time) ([]string, error) {
	var removed []string
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, meta := range s.index {
		latest := time.Time{}
		for _, m := range meta.Minters {
			if m.MintedAt.After(latest) {
				latest = m.MintedAt
			}
		}
		if !latest.Before(cutoff) {
			continue
		}
		if err := os.Remove(s.archivePath(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return removed, err
		}
		_ = os.Remove(s.metaPath(id))
		delete(s.index, id)
		removed = append(removed, id)
	}
	return removed, nil
}

func hashFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}
