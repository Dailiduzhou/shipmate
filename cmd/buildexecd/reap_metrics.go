package main

import (
	"sync"

	"github.com/Dailiduzhou/shipmate/internal/sandbox"
)

// reapStats 记录容量压力下的回收行为，用于判断长跑撞 ERR_SANDBOX_CAPACITY 时
// 回收策略是否真的在工作。只在容量重试的编排层累加，回收器本身无状态。
//
// 字段含义：
//   Triggered        进入容量重试分支的次数（含回收后仍满的轮次）
//   Succeeded        回收后重试创建成功的次数
//   Rejected         回收后仍满、最终以 ERR_SANDBOX_CAPACITY 拒绝的次数
//   LastReapIdleSecs 最近一次成功回收中，被回收实例的最小空闲秒数（0 表示没有回收任何实例）
//   LastDestroyed    最近一次回收销毁的实例数
type reapStats struct {
	mu                sync.Mutex
	triggered         uint64
	succeeded         uint64
	rejected          uint64
	lastReapIdleSecs  float64
	lastDestroyed     int
	lastReapThreshold float64
}

// reapSnapshot 是对外暴露的只读快照。字段为值类型，调用方可安全持有。
type reapSnapshot struct {
	Triggered         uint64  `json:"triggered"`
	Succeeded         uint64  `json:"succeeded"`
	Rejected          uint64  `json:"rejected"`
	LastReapIdleSecs  float64 `json:"last_reap_idle_seconds"`
	LastDestroyed     int     `json:"last_destroyed"`
	LastReapThreshold float64 `json:"last_reap_threshold_seconds"`
}

// recordCapacityRetry 记录一次容量重试：rep 为回收报告，rejected 表示回收后仍然满。
// idleSecs 是本次回收中可回收实例的空闲时长下界（调用方按阈值估算），0 表示未回收。
func (s *reapStats) recordCapacityRetry(rep sandbox.ReapReport, threshold float64, rejected bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.triggered++
	if rejected {
		s.rejected++
	} else {
		s.succeeded++
	}
	s.lastDestroyed = len(rep.DestroyedInstanceIDs)
	s.lastReapThreshold = threshold
	if len(rep.DestroyedInstanceIDs) > 0 && threshold > 0 {
		s.lastReapIdleSecs = threshold
	} else {
		s.lastReapIdleSecs = 0
	}
}

func (s *reapStats) snapshot() reapSnapshot {
	if s == nil {
		return reapSnapshot{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return reapSnapshot{
		Triggered:         s.triggered,
		Succeeded:         s.succeeded,
		Rejected:          s.rejected,
		LastReapIdleSecs:  s.lastReapIdleSecs,
		LastDestroyed:     s.lastDestroyed,
		LastReapThreshold: s.lastReapThreshold,
	}
}
