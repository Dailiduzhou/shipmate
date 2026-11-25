package releaseauth

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/schema"
	"github.com/gowebpki/jcs"
)

// MaxManifestBytes 上限：manifest.json 为单文件 Release 资产，64KB 足够富余。
const MaxManifestBytes = 64 * 1024

// MigrationMode 枚举（Expand-Only 铁律：仅 none / expand）。
const (
	MigrationNone   = "none"
	MigrationExpand = "expand"
)

// Manifest 为 PRD §8.1 定义的获批发布清单强类型（严格 Schema 解码产物）。
type Manifest schema.Manifest

// ExpiryTime 解析并返回 expires_at（RFC3339）。
func (m *Manifest) ExpiryTime() (time.Time, error) {
	return time.Parse(time.RFC3339, m.ExpiresAt)
}

// IsExpand 报告本次发布是否携带 expand 迁移。
func (m *Manifest) IsExpand() bool { return m.MigrationMode == MigrationExpand }

// StrictDecodeManifest 严格解码 manifest.json 字节流。
func StrictDecodeManifest(raw []byte) (*Manifest, error) {
	m, err := schema.DecodeStrict[Manifest](bytes.NewReader(raw), MaxManifestBytes, schema.NameManifest)
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// CanonicalManifestHash 计算规范化 manifest_hash：
// sha256( JCS(RFC 8785) 规范化原始字节 ) 的 64 位小写 hex。
// 相同语义、不同键序/空白的清单在 ALREADY_APPLIED 复核中哈希一致（DEP06）。
func CanonicalManifestHash(raw []byte) (string, error) {
	canonical, err := jcs.Transform(raw)
	if err != nil {
		return "", fmt.Errorf("canonicalize manifest: %w", err)
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

// ProdRecord 是严格解码后的 student-ops 发布请求。
type ProdRecord = schema.ProdRequest

const maxProdRecordBytes = 64 * 1024

// StrictDecodeProdRecord 严格解码 requests/prod.json（不可变 ops_commit 反查产物）。
func StrictDecodeProdRecord(raw []byte) (*ProdRecord, error) {
	record, err := schema.DecodeStrict[ProdRecord](bytes.NewReader(raw), maxProdRecordBytes, schema.NameRequestsProd)
	if err != nil {
		return nil, err
	}
	return &record, nil
}

// ProdBindsMatch 按 ops_commit 逐字段核对发布请求与 manifest 的 100% 一致性
// （cmd/deployer/AGENTS.md §二.4：防 Release 资产被事后替换）。
// 字段清单固定：app_id、source_sha、build_run_id、image、config_revision、
// migration_mode、migration_target_version、migrations_sha256。
func ProdBindsMatch(rec *ProdRecord, m *Manifest) (ok bool, diff string) {
	bindings := []struct {
		name        string
		inProd, inM string
	}{
		{"app_id", rec.AppID, m.AppID},
		{"source_sha", rec.SourceSha, m.SourceSha},
		{"build_run_id", rec.BuildRunID, m.BuildRunID},
		{"image", rec.Image, m.Image},
		{"config_revision", rec.ConfigRevision, m.ConfigRevision},
		{"migration_mode", rec.MigrationMode, m.MigrationMode},
		{"migration_target_version", strconv.FormatInt(rec.MigrationTargetVersion, 10), strconv.FormatInt(m.MigrationTargetVersion, 10)},
		{"migrations_sha256", rec.MigrationsSha256, m.MigrationsSha256},
	}
	for _, b := range bindings {
		if b.inProd != b.inM {
			return false, b.name + " mismatch: prod.json=" + b.inProd + " manifest=" + b.inM
		}
	}
	return true, ""
}
