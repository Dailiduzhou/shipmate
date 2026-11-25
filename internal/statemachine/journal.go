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

// Phase 为 WAL journal 八阶段（PRD §8.3 枚举固定）。
type Phase string

const (
	PhaseValidated      Phase = "Validated"
	PhasePrepared       Phase = "Prepared"
	PhaseMigrating      Phase = "Migrating"
	PhaseCandidateReady Phase = "CandidateReady"
	PhaseSwitching      Phase = "Switching"
	PhaseSwitched       Phase = "Switched"
	PhaseRollingBack    Phase = "RollingBack"
	PhaseCommitted      Phase = "Committed"
)

// Journal 为 journal.json（WAL）强类型。在 §8.3 固定字段之外，
// 追加 TargetSourceSHA（Switching 收敛时外部 /version 比对锚点）与
// MigrationExitCode（41–44 持久化，供崩溃后隔离裁断）。
type Journal struct {
	SchemaVersion          int    `json:"schema_version"`
	InProgress             bool   `json:"in_progress"`
	ReleaseID              string `json:"release_id"`
	Generation             int64  `json:"generation"`
	ManifestHash           string `json:"manifest_hash"`
	Phase                  Phase  `json:"phase"`
	PreviousSlot           Slot   `json:"previous_slot"`
	TargetSlot             Slot   `json:"target_slot"`
	TargetImage            string `json:"target_image"`
	TargetSourceSHA        string `json:"target_source_sha"`
	MigrationMode          string `json:"migration_mode"`
	MigrationTargetVersion int    `json:"migration_target_version"`
	MigrationCompleted     bool   `json:"migration_completed"`
	MigrationExitCode      int    `json:"migration_exit_code"`
	UpdatedAt              string `json:"updated_at"`
}

const journalMaxBytes = 64 * 1024

// LoadJournal 读取 journal.json；不存在返回 (nil, nil)（无在途事务）。
func LoadJournal(path string) (*Journal, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read journal: %w", err)
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("%s: journal file empty", releaseauth.ErrCodeStateDamaged)
	}
	j, err := schema.DecodeStrict[Journal](bytes.NewReader(raw), journalMaxBytes, schema.NameJournal)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", releaseauth.ErrCodeStateDamaged, err)
	}
	return &j, nil
}

// Save 以原子写持久化 journal（先审计/后副作用的 WAL 纪律）。
func (j *Journal) Save(path string, now time.Time) error {
	j.SchemaVersion = 1
	j.UpdatedAt = now.UTC().Format(time.RFC3339Nano)
	raw, err := json.Marshal(j)
	if err != nil {
		return err
	}
	return AtomicWriteFile(path, raw, 0o600)
}

// NewJournal 构造 Validated 起始 WAL 事务（含崩溃收敛所需全部绑定量）。
func NewJournal(releaseID string, generation int64, manifestHash string, prev, target Slot,
	targetImage, targetSourceSHA, migrationMode string, migrationTargetVersion int, now time.Time) *Journal {
	return &Journal{
		SchemaVersion:          1,
		InProgress:             true,
		ReleaseID:              releaseID,
		Generation:             generation,
		ManifestHash:           manifestHash,
		Phase:                  PhaseValidated,
		PreviousSlot:           prev,
		TargetSlot:             target,
		TargetImage:            targetImage,
		TargetSourceSHA:        targetSourceSHA,
		MigrationMode:          migrationMode,
		MigrationTargetVersion: migrationTargetVersion,
		UpdatedAt:              now.UTC().Format(time.RFC3339Nano),
	}
}

// finish 将 WAL 事务终结（in_progress=false）。
func (j *Journal) finish(path string, now time.Time) error {
	j.InProgress = false
	return j.Save(path, now)
}
