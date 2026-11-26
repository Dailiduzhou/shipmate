package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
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
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return 0, err
	}
	r := bufio.NewReaderSize(f, maxOutboxLine)
	count := 0
	for {
		if err := ctx.Err(); err != nil {
			return count, err
		}
		line, err := r.ReadSlice('\n')
		if err == io.EOF && len(line) == 0 {
			return count, nil
		}
		if err != nil {
			return count, fmt.Errorf("read deployer outbox at %d: %w", offset, err)
		}
		row, err := schema.DecodeStrict[deployerAlert](bytes.NewReader(line), maxOutboxLine, "")
		if err != nil {
			return count, fmt.Errorf("decode deployer outbox at %d: %w", offset, err)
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
			return count, fmt.Errorf("normalize deployer outbox at %d: %w", offset, err)
		}
		if _, err := dispatch(ctx, a); err != nil {
			return count, err
		}
		offset += int64(len(line))
		if err := AtomicWriteFile(cursor, []byte(strconv.FormatInt(offset, 10)+"\n"), 0o600); err != nil {
			return count, err
		}
		count++
	}
}
