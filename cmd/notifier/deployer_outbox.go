package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/Dailiduzhou/shipmate/internal/schema"
)

// deployerAlert is the append-only local wire format written by statemachine.OutboxAlerter.
type deployerAlert struct {
	Level     string `json:"level"`
	ErrCode   string `json:"err_code"`
	ReleaseID string `json:"release_id,omitempty"`
	Message   string `json:"message"`
	Runbook   string `json:"runbook"`
	At        string `json:"at"`
}

const maxOutboxLine = 64 << 10
const maxOutboxResyncRounds = 3

// outboxResyncState 只记录最近一次半行游标，限制同一进程内连续空转；
// 新路径、新 offset 或成功对齐都会重置计数，避免引入跨组件状态机。
var outboxResyncState = struct {
	sync.Mutex
	path   string
	offset int64
	rounds int
}{}

func nextOutboxResyncRound(path string, offset int64) int {
	outboxResyncState.Lock()
	defer outboxResyncState.Unlock()
	if outboxResyncState.path != path || outboxResyncState.offset != offset {
		outboxResyncState.path = path
		outboxResyncState.offset = offset
		outboxResyncState.rounds = 0
	}
	outboxResyncState.rounds++
	return outboxResyncState.rounds
}

func clearOutboxResyncState(path string) {
	outboxResyncState.Lock()
	defer outboxResyncState.Unlock()
	if outboxResyncState.path == path {
		outboxResyncState.path = ""
		outboxResyncState.offset = 0
		outboxResyncState.rounds = 0
	}
}

// drainDeployerOutbox checkpoints each line only after delivery or fsync of
// the notifier's retry spool. The cursor and lock sit alongside the outbox.
func drainDeployerOutbox(ctx context.Context, path string, dispatch func(context.Context, *Alert) (string, error)) (int, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer f.Close()
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return 0, err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return 0, fmt.Errorf("lock deployer outbox: %w", err)
	}
	cursor := path + ".offset"
	var offset int64
	data, err := os.ReadFile(cursor)
	if err == nil {
		offset, err = strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
		if err != nil || offset < 0 {
			return 0, errors.New("invalid deployer outbox cursor")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if offset > st.Size() {
		return 0, errors.New("deployer outbox truncated before delivery cursor")
	}
	count := 0
	originalOffset := offset
	reportOffset := originalOffset
	if offset > 0 {
		var previous [1]byte
		if _, err := f.ReadAt(previous[:], offset-1); err != nil {
			return 0, err
		}
		if previous[0] == '\n' {
			clearOutboxResyncState(path)
		}
		if previous[0] != '\n' {
			round := nextOutboxResyncRound(path, originalOffset)
			slog.Default().Warn("deployer outbox cursor resynchronized", "offset", originalOffset, "round", round)
			if round >= maxOutboxResyncRounds {
				return count, fmt.Errorf("deployer outbox cursor still midline at %d after %d rounds", originalOffset, round)
			}
			if _, err := f.Seek(offset, io.SeekStart); err != nil {
				return 0, err
			}
			// 游标落在记录中间时，仅跳过当前残段，下一条完整记录才是可投递边界。
			skipped, err := bufio.NewReaderSize(f, maxOutboxLine).ReadSlice('\n')
			if err == io.EOF {
				return count, nil
			}
			if err != nil {
				return count, fmt.Errorf("read deployer outbox at %d: %w", originalOffset, err)
			}
			offset += int64(len(skipped))
			reportOffset = offset
			clearOutboxResyncState(path)
			if err := AtomicWriteFile(cursor, []byte(strconv.FormatInt(offset, 10)+"\n"), 0o600); err != nil {
				return count, err
			}
		}
	} else {
		clearOutboxResyncState(path)
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return 0, err
	}
	r := bufio.NewReaderSize(f, maxOutboxLine)
	for {
		if err := ctx.Err(); err != nil {
			return count, err
		}
		line, err := r.ReadSlice('\n')
		if err == io.EOF && len(line) == 0 {
			return count, nil
		}
		if err == io.EOF {
			// 末尾半行保持原游标，等待追加方补齐后再做严格 JSON 校验。
			return count, nil
		}
		if err != nil {
			return count, fmt.Errorf("read deployer outbox at %d: %w", reportOffset, err)
		}
		row, err := schema.DecodeStrict[deployerAlert](bytes.NewReader(line), maxOutboxLine, "")
		if err != nil {
			return count, fmt.Errorf("decode deployer outbox at %d: %w", reportOffset, err)
		}
		sev := row.Level
		switch sev {
		case "P1_MAJOR":
			sev = string(SevP1)
		case "P2_INFO":
			sev = string(SevP2)
		}
		a, err := NewAlert(AlertIntake{AppID: "student-app", Environment: "production", Timestamp: row.At,
			Severity: sev, ReleaseID: row.ReleaseID, ErrCode: row.ErrCode, Summary: row.Message})
		if err != nil {
			return count, fmt.Errorf("normalize deployer outbox at %d: %w", reportOffset, err)
		}
		if _, err := dispatch(ctx, a); err != nil {
			return count, err
		}
		offset += int64(len(line))
		if err := AtomicWriteFile(cursor, []byte(strconv.FormatInt(offset, 10)+"\n"), 0o600); err != nil {
			return count, err
		}
		count++
		reportOffset = offset
	}
}
