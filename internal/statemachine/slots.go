// Package statemachine 实现生产 Deployer 的排他锁、WAL journal 状态机、
// 蓝绿槽位编排、Caddy 原子切流协作、崩溃自愈 Reconcile 与 ≤120s 自动回滚。
//
// 阶段语义与收敛动作严格对齐 cmd/deployer/AGENTS.md §三 的八阶段表格；
// 事件流输出 PRD.md §8.4 契约的 deploy-events.jsonl / timings.json。
package statemachine

import "fmt"

// Slot 为蓝绿槽位标识。
type Slot string

const (
	SlotBlue  Slot = "blue"  // 127.0.0.1:18080
	SlotGreen Slot = "green" // 127.0.0.1:18081
)

// Port 返回槽位固定本地端口。
func (s Slot) Port() int {
	if s == SlotGreen {
		return 18081
	}
	return 18080
}

// Validate 校验槽位取值合法。
func (s Slot) Validate() error {
	if s != SlotBlue && s != SlotGreen {
		return fmt.Errorf("invalid slot %q", string(s))
	}
	return nil
}

// OtherSlot 返回互补槽位。
func OtherSlot(s Slot) Slot {
	if s == SlotBlue {
		return SlotGreen
	}
	return SlotBlue
}

// SlotFromPort 由端口反查槽位（Caddy 当前行内路由探测用）。
func SlotFromPort(port int) (Slot, bool) {
	switch port {
	case 18080:
		return SlotBlue, true
	case 18081:
		return SlotGreen, true
	}
	return "", false
}

// ComposeProject 由槽位派生固定 compose 工程名（PRD §FR-07 双槽位命名）。
func (s Slot) ComposeProject() string { return "student-app-" + string(s) }
