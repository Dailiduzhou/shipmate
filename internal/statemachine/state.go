package statemachine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/releaseauth"
	"github.com/Dailiduzhou/shipmate/internal/schema"
)

// State 为 state.json 强类型：active/previous 双版本记账 + 单调序号 +
// 失败隔离列表 + 需人工冻结标志（Submit 后由 commit 步骤原子翻转）。
type State struct {
	SchemaVersion            int      `json:"schema_version"`
	ActiveSlot               Slot     `json:"active_slot"`
	ActiveReleaseID          string   `json:"active_release_id"`
	ActiveManifestHash       string   `json:"active_manifest_hash"`
	ActiveImage              string   `json:"active_image"`
	ActiveSourceSHA          string   `json:"active_source_sha"`
	ActiveGeneration         int64    `json:"active_generation"`
	PreviousSlot             Slot     `json:"previous_slot"`
	PreviousReleaseID        string   `json:"previous_release_id"`
	PreviousManifestHash     string   `json:"previous_manifest_hash"`
	PreviousImage            string   `json:"previous_image"`
	PreviousSourceSHA        string   `json:"previous_source_sha"`
	PreviousGeneration       int64    `json:"previous_generation"`
	AppliedSchemaVersion     int      `json:"applied_schema_version"`
	LastSuccessfulGeneration int64    `json:"last_successful_generation"`
	LastETag                 string   `json:"last_etag"`
	LastPolledReleaseID      string   `json:"last_polled_release_id"`
	FailedReleaseIDs         []string `json:"failed_release_ids"`
	ManualRequired           bool     `json:"manual_required"`
	ManualRequiredReason     string   `json:"manual_required_reason"`
	UpdatedAt                string   `json:"updated_at"`
}

const stateMaxBytes = 256 * 1024

// MaxFailedReleaseIDs 限制隔离列表长度（防无限膨胀；最早条目被淘汰）。
const MaxFailedReleaseIDs = 256

// NewState 返回空白初始状态。
func NewState() *State {
	return &State{SchemaVersion: 1, FailedReleaseIDs: []string{}}
}

// LoadState 读取 state.json；文件不存在返回空白初始状态（首次部署）；
// 存在但无法严格解码时返回 ERR_STATE_DAMAGED（Fail-Closed）。
func LoadState(path string) (*State, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return NewState(), nil
		}
		return nil, fmt.Errorf("read state: %w", err)
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("%s: state file empty", releaseauth.ErrCodeStateDamaged)
	}
	st, err := schema.DecodeStrict[State](bytes.NewReader(raw), stateMaxBytes, schema.NameDeployerState)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", releaseauth.ErrCodeStateDamaged, err)
	}
	return &st, nil
}

// Save 以原子写持久化状态（含校准时钟时间戳）。
func (st *State) Save(path string, now time.Time) error {
	st.UpdatedAt = now.UTC().Format(time.RFC3339Nano)
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return AtomicWriteFile(path, raw, 0o600)
}

// QuarantineFailed 将 release_id 计入失败隔离列表（幂等）并持久化。
func (st *State) QuarantineFailed(releaseID string) bool {
	for _, id := range st.FailedReleaseIDs {
		if id == releaseID {
			return false
		}
	}
	// 每个失败 release 记录两行审计事件对应一次失败；列表超限淘汰最早条目。
	if len(st.FailedReleaseIDs) >= MaxFailedReleaseIDs {
		st.FailedReleaseIDs = st.FailedReleaseIDs[1:]
	}
	st.FailedReleaseIDs = append(st.FailedReleaseIDs, releaseID)
	return true
}

// IsFailedRelease 判定 release_id 是否处于隔离列表。
func (st *State) IsFailedRelease(releaseID string) bool {
	for _, id := range st.FailedReleaseIDs {
		if id == releaseID {
			return true
		}
	}
	return false
}

// CurrentState 投影为 releaseauth 核验所需的本地状态视图。
func (st *State) CurrentState() releaseauth.CurrentState {
	return releaseauth.CurrentState{
		ActiveReleaseID:          st.ActiveReleaseID,
		ActiveManifestHash:       st.ActiveManifestHash,
		ActiveGeneration:         st.ActiveGeneration,
		FailedReleaseIDs:         st.FailedReleaseIDs,
		LastSuccessfulGeneration: st.LastSuccessfulGeneration,
	}
}
