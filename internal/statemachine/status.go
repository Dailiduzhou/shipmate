package statemachine

import (
	"context"
	"encoding/json"
	"os"

	"github.com/Dailiduzhou/shipmate/internal/releaseauth"
)

// SlotSummary 为状态某一角色的视图。
type SlotSummary struct {
	Slot         Slot   `json:"slot"`
	ReleaseID    string `json:"release_id"`
	Generation   int64  `json:"generation"`
	SourceSHA    string `json:"source_sha"`
	Image        string `json:"image"`
	ManifestHash string `json:"manifest_hash"`
}

// StatusReport 为 `deployer status` 的机器可读输出。
type StatusReport struct {
	ApprovalMode             string      `json:"approval_mode,omitempty"`
	AppProfile               string      `json:"app_profile,omitempty"`
	GeneratedAt              string      `json:"generated_at"`
	ManualRequired           bool        `json:"manual_required"`
	ManualRequiredReason     string      `json:"manual_required_reason,omitempty"`
	Active                   SlotSummary `json:"active"`
	Previous                 SlotSummary `json:"previous,omitempty"`
	JournalPhase             Phase       `json:"journal_phase,omitempty"`
	JournalInProgress        bool        `json:"journal_in_progress"`
	JournalReleaseID         string      `json:"journal_release_id,omitempty"`
	RoutePort                int         `json:"route_port"`
	RouteSlot                Slot        `json:"route_slot"`
	RouteDetected            bool        `json:"route_detected"`
	LocalActiveHealthy       bool        `json:"local_active_healthy"`
	LocalProbeDetail         string      `json:"local_probe_detail,omitempty"`
	ExternalHealthy          bool        `json:"external_healthy"`
	ExternalVersionSHA       string      `json:"external_version_sha"`
	ExternalInternalBlocked  bool        `json:"external_internal_blocked"`
	LastSuccessfulGeneration int64       `json:"last_successful_generation"`
	AppliedSchemaVersion     int         `json:"applied_schema_version"`
	FailedReleaseIDs         []string    `json:"failed_release_ids"`
	LastPolledReleaseID      string      `json:"last_polled_release_id"`
	EventsTail               []string    `json:"events_tail,omitempty"`
}

func summarize(st *State) (active, previous SlotSummary) {
	active = SlotSummary{Slot: st.ActiveSlot, ReleaseID: st.ActiveReleaseID,
		Generation: st.ActiveGeneration, SourceSHA: st.ActiveSourceSHA,
		Image: st.ActiveImage, ManifestHash: st.ActiveManifestHash}
	previous = SlotSummary{Slot: st.PreviousSlot, ReleaseID: st.PreviousReleaseID,
		Generation: st.PreviousGeneration, SourceSHA: st.PreviousSourceSHA,
		Image: st.PreviousImage, ManifestHash: st.PreviousManifestHash}
	return
}

// statusCommand 汇报当前状态（只读快照，不执行 Reconcile）。
func (m *Machine) statusCommand(ctx context.Context, st *State) (*Result, error) {
	report := StatusReport{
		GeneratedAt:              m.now().UTC().Format("2006-01-02T15:04:05Z07:00"),
		ManualRequired:           st.ManualRequired,
		ManualRequiredReason:     st.ManualRequiredReason,
		LastSuccessfulGeneration: st.LastSuccessfulGeneration,
		AppliedSchemaVersion:     st.AppliedSchemaVersion,
		FailedReleaseIDs:         st.FailedReleaseIDs,
		LastPolledReleaseID:      st.LastPolledReleaseID,
	}
	if m.Policy != nil {
		report.ApprovalMode = m.Policy.EffectiveApprovalMode()
		report.AppProfile = m.Policy.EffectiveAppProfile()
	}
	j, jerr := LoadJournal(m.Paths.JournalFile)
	if jerr == nil && j != nil {
		report.JournalPhase = j.Phase
		report.JournalInProgress = j.InProgress
		report.JournalReleaseID = j.ReleaseID
	}
	report.RouteDetected = false
	if port, ok, rerr := m.Caddy.CurrentUpstream(ctx); rerr == nil && ok {
		report.RouteDetected = true
		report.RoutePort = port
		if slot, isSlot := m.Paths.SlotFromPort(port); isSlot {
			report.RouteSlot = slot
		}
	}
	active, previous := summarize(st)
	report.Active, report.Previous = active, previous

	if st.ActiveSlot != "" {
		if err := m.Prober.LocalReady(ctx, st.ActiveSlot); err == nil {
			report.LocalActiveHealthy = true
		} else {
			report.LocalProbeDetail = err.Error()
		}
	}
	if ver, err := m.Prober.ExternalVersion(ctx); err == nil {
		report.ExternalVersionSHA = ver.SourceSha
		report.ExternalHealthy = true
	} else {
		report.ExternalHealthy = false
	}
	if err := m.Prober.ExternalInternalBlocked(ctx); err == nil {
		report.ExternalInternalBlocked = true
	} else if report.ExternalHealthy {
		report.ExternalHealthy = false
	}

	report.EventsTail = readEventsTail(m.Paths.EventsFile, 8)

	raw, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return nil, err
	}
	res := &Result{Message: string(raw), Report: &report}
	if st.ManualRequired {
		res.Code = releaseauth.ErrCodeManualRequired
	}
	return res, nil
}

// readEventsTail 读取最近 n 行事件（只读诊断）。
func readEventsTail(path string, n int) []string {
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 {
		return nil
	}
	lines := []string{}
	start := 0
	for i, c := range raw {
		if c == '\n' {
			if line := string(raw[start:i]); line != "" {
				lines = append(lines, line)
			}
			start = i + 1
		}
	}
	if line := string(raw[start:]); line != "" {
		lines = append(lines, line)
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines
}
