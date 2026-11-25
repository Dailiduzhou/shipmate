package audit

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
)

// fileStore 以 O_APPEND 追加写实现 recordStore。
type fileStore struct {
	f *os.File
}

func openFileStore(path string, perm os.FileMode) (*fileStore, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, perm)
	if err != nil {
		return nil, fmt.Errorf("audit: open %s: %w", path, err)
	}
	return &fileStore{f: f}, nil
}

func (s *fileStore) AppendLine(line []byte) error {
	_, err := s.f.Write(line)
	return err
}

func (s *fileStore) Sync() error { return s.f.Sync() }

func (s *fileStore) Close() error { return s.f.Close() }

// writeOutboxLine 以 JSONL 行追加 Outbox 条目并强制 fsync。
func writeOutboxLine(store recordStore, entry OutboxEntry) error {
	encoded, err := entry.encode()
	if err != nil {
		return err
	}
	if err := store.AppendLine(encoded); err != nil {
		return err
	}
	return store.Sync()
}

// healTornTail 截断无 '\n' 结尾的残缺尾行：fsync 未完成的写入不构成已确认记录，
// 其对应的外部副作用因 Fail-Closed 从未发生，安全可丢弃。返回是否发生了截断。
func healTornTail(path string, perm os.FileMode) (bool, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		f, cerr := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, perm)
		if cerr != nil {
			return false, fmt.Errorf("audit: create %s: %w", path, cerr)
		}
		f.Close()
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("audit: read %s: %w", path, err)
	}
	if len(data) == 0 || data[len(data)-1] == '\n' {
		return false, nil
	}
	cut := bytes.LastIndexByte(data, '\n') + 1
	if err := atomicWriteFile(path, data[:cut], perm); err != nil {
		return false, fmt.Errorf("audit: heal torn tail of %s: %w", path, err)
	}
	return true, nil
}

// atomicWriteFile 与事件包的通用原子写语义一致（临时文件 + fsync + rename +
// 父目录 fsync）；本包为维持零同层依赖（不 import 其他 internal 包）而就地实现。
func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-"+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		tmp.Close()
		os.Remove(tmpName)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Chmod(tmpName, perm); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// lastLineSeq 解析尾行（可能无 '\n' 且截断不可解析）的 seq 字段，供断链定位；
// JSON 解析失败时退化为 `"seq":([0-9]+)` 字段扫描（规范链行 seq 必在行首段）。
var tornSeqRe = regexp.MustCompile(`"seq":(\d{1,20})`)

func lastLineSeq(data []byte) (uint64, bool) {
	tail := data
	if i := bytes.LastIndexByte(data, '\n'); i >= 0 {
		tail = data[i+1:]
	}
	var probe struct {
		Seq uint64 `json:"seq"`
	}
	if err := json.Unmarshal(tail, &probe); err == nil {
		if probe.Seq > 0 {
			return probe.Seq, true
		}
		return 0, false
	}
	if m := tornSeqRe.FindSubmatch(tail); m != nil {
		if seq, err := strconv.ParseUint(string(m[1]), 10, 64); err == nil && seq > 0 {
			return seq, true
		}
	}
	return 0, false
}

// loadPendingAfterBoot 载入持久 Outbox 未投递条目，剔除 seq 大于链头的
// “链外幻影”（Outbox 写成功但链写失败被 Fail-Closed 拦截，重启后清理）。
func loadPendingAfterBoot(path string, headSeq uint64) ([]OutboxEntry, error) {
	if _, err := healTornTail(path, 0o600); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("audit: read outbox %s: %w", path, err)
	}
	var pending []OutboxEntry
	for _, line := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var entry OutboxEntry
		if err := json.Unmarshal(line, &entry); err != nil {
			return nil, fmt.Errorf("audit: corrupt outbox line: %.96q: %w", line, err)
		}
		if entry.Seq == 0 || entry.Seq > headSeq {
			continue
		}
		pending = append(pending, entry)
	}
	return pending, nil
}
