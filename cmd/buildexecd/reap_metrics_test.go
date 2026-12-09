package main

import (
	"testing"

	"github.com/Dailiduzhou/shipmate/internal/sandbox"
)

// 容量满 + 有可回收实例：回收成功，计入 Succeeded，且不再算拒绝。
func TestReapStatsRecordsSuccessfulRelease(t *testing.T) {
	s := &reapStats{}
	rep := sandbox.ReapReport{DestroyedInstanceIDs: []string{"sbx-1", "sbx-2"}}
	s.recordCapacityRetry(rep, 600, false, true)

	got := s.snapshot()
	if got.Triggered != 1 || got.Succeeded != 1 || got.Rejected != 0 {
		t.Fatalf("counts after successful reap = %+v, want triggered=1 succeeded=1 rejected=0", got)
	}
	if got.LastDestroyed != 2 {
		t.Fatalf("last destroyed = %d, want 2", got.LastDestroyed)
	}
	if got.LastReapIdleSecs != 600 {
		t.Fatalf("last reap idle = %v, want 600", got.LastReapIdleSecs)
	}
}

// 容量满且无可回收：仍被拒绝，计入 Rejected，且空闲时长归零（没有回收任何实例）。
func TestReapStatsRecordsCapacityRejection(t *testing.T) {
	s := &reapStats{}
	s.recordCapacityRetry(sandbox.ReapReport{}, 600, true, false)

	got := s.snapshot()
	if got.Triggered != 1 || got.Succeeded != 0 || got.Rejected != 1 {
		t.Fatalf("counts after rejection = %+v, want triggered=1 succeeded=0 rejected=1", got)
	}
	if got.LastDestroyed != 0 || got.LastReapIdleSecs != 0 {
		t.Fatalf("no instance should be reaped: destroyed=%d idle=%v", got.LastDestroyed, got.LastReapIdleSecs)
	}
}

// 未触发容量重试时三个计数必须都是 0，避免“没发生也报有回收”。
func TestReapStatsSnapshotStaysZeroWithoutRetry(t *testing.T) {
	s := &reapStats{}
	got := s.snapshot()
	if got.Triggered != 0 || got.Succeeded != 0 || got.Rejected != 0 || got.LastDestroyed != 0 {
		t.Fatalf("fresh stats = %+v, want all zero", got)
	}
}

// 连续压力下计数只增不减，便于按小时对比。
func TestReapStatsAccumulatesAcrossRetries(t *testing.T) {
	s := &reapStats{}
	s.recordCapacityRetry(sandbox.ReapReport{DestroyedInstanceIDs: []string{"a"}}, 600, false, true)
	s.recordCapacityRetry(sandbox.ReapReport{}, 600, true, false)
	s.recordCapacityRetry(sandbox.ReapReport{DestroyedInstanceIDs: []string{"b", "c"}}, 600, false, true)

	got := s.snapshot()
	if got.Triggered != 3 || got.Succeeded != 2 || got.Rejected != 1 {
		t.Fatalf("accumulated = %+v, want triggered=3 succeeded=2 rejected=1", got)
	}
	if got.LastDestroyed != 2 {
		t.Fatalf("last destroyed = %d, want 2 (most recent reap)", got.LastDestroyed)
	}
}

// 回收后重试因其他错误（鉴权、网络等）失败时，既不能计入 Succeeded 也不能计入 Rejected：
// 计数只表达容量语义，否则排障时会把无关故障当成回收没起作用。
func TestReapStatsIgnoresNonCapacityErrors(t *testing.T) {
	s := &reapStats{}
	s.recordCapacityRetry(sandbox.ReapReport{DestroyedInstanceIDs: []string{"a"}}, 600, false, false)

	got := s.snapshot()
	if got.Triggered != 1 {
		t.Fatalf("triggered = %d, want 1", got.Triggered)
	}
	if got.Succeeded != 0 || got.Rejected != 0 {
		t.Fatalf("non-capacity error must not be counted as either side: %+v", got)
	}
}
