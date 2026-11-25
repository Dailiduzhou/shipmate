package statemachine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
)

// BackupGate 为发布前快速备份门禁抽象（FR-06 step 1）。
type BackupGate interface {
	// Run 执行一次快速逻辑备份；失败立即终止发布（线上旧槽位零受影响）。
	Run(ctx context.Context) error
}

// ScriptBackupGate 调用宿主 backup-db.sh：
//   - 先核对脚本文件 SHA256 与 host-policy 登记值一致（防脚本被篡改后仍被 root 执行）；
//   - 再 exec.CommandContext 直接执行，严禁 shell 拼接。
type ScriptBackupGate struct {
	Path           string
	ExpectedSHA256 string
}

// NewScriptBackupGate 由 host-policy 构造。
func NewScriptBackupGate(path, expectedSHA256 string) *ScriptBackupGate {
	return &ScriptBackupGate{Path: path, ExpectedSHA256: expectedSHA256}
}

func (g *ScriptBackupGate) Run(ctx context.Context) error {
	raw, err := os.ReadFile(g.Path)
	if err != nil {
		return fmt.Errorf("backup script unreadable: %w", err)
	}
	sum := sha256.Sum256(raw)
	got := hex.EncodeToString(sum[:])
	if g.ExpectedSHA256 != "" && got != g.ExpectedSHA256 {
		return fmt.Errorf("backup script sha256 %s != host-policy pinned %s", got, g.ExpectedSHA256)
	}
	//备份脚本经 stdio 直写结果；成功后自行原子更新 last-backup.json。
	cmd := exec.CommandContext(ctx, g.Path)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("backup-db.sh failed: %w: %s", err, tailApprox(out, 400))
	}
	return nil
}
