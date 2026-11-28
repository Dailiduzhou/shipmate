package builder

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/Dailiduzhou/shipmate/internal/sandbox"
)

// OCIImageSpec 描述一个单镜像 OCI Image Layout，不包含多架构 index。
type OCIImageSpec struct {
	Manifest  PreloadArtifact
	Config    PreloadArtifact
	Layers    []PreloadArtifact
	Reference string
}

var (
	ociManifestMediaTypes = map[string]bool{
		"application/vnd.oci.image.manifest.v1+json":           true,
		"application/vnd.docker.distribution.manifest.v2+json": true,
	}
	ociConfigMediaTypes = map[string]bool{
		"application/vnd.oci.image.config.v1+json":       true,
		"application/vnd.docker.container.image.v1+json": true,
	}
	ociLayerMediaTypes = map[string]bool{
		"application/vnd.oci.image.layer.v1.tar":            true,
		"application/vnd.oci.image.layer.v1.tar+gzip":       true,
		"application/vnd.oci.image.layer.v1.tar+zstd":       true,
		"application/vnd.docker.image.rootfs.diff.tar":      true,
		"application/vnd.docker.image.rootfs.diff.tar.gzip": true,
		"application/vnd.docker.image.rootfs.diff.tar.zstd": true,
	}
)

type ociManifestDocument struct {
	SchemaVersion int    `json:"schemaVersion"`
	MediaType     string `json:"mediaType"`
	Config        struct {
		MediaType string `json:"mediaType"`
		Digest    string `json:"digest"`
		Size      int64  `json:"size"`
	} `json:"config"`
	Layers []struct {
		MediaType string `json:"mediaType"`
		Digest    string `json:"digest"`
		Size      int64  `json:"size"`
	} `json:"layers"`
}

// WriteOCIImageLayout 先下载并核验全部对象，再写入标准 OCI Image Layout。
// 该目录不是 BuildKit 的元数据数据库，后续导入必须显式执行。
func WriteOCIImageLayout(ctx context.Context, dir string, spec OCIImageSpec, proxy *EgressProxy) error {
	if proxy == nil {
		return fmt.Errorf("%w: EgressProxy is required for OCI download", ErrInvalidSpec)
	}
	artifacts := []PreloadArtifact{spec.Manifest, spec.Config}
	artifacts = append(artifacts, spec.Layers...)
	for _, artifact := range artifacts {
		if err := validatePreloadArtifact(artifact); err != nil {
			return err
		}
	}
	bodies := make(map[string][]byte, len(artifacts))
	for _, artifact := range artifacts {
		body, err := fetchPreloadArtifact(ctx, proxy, artifact)
		if err != nil {
			return err
		}
		bodies[artifact.SHA256] = body
	}
	var manifest ociManifestDocument
	if err := json.Unmarshal(bodies[spec.Manifest.SHA256], &manifest); err != nil {
		return fmt.Errorf("oci manifest sha256:%s is invalid", spec.Manifest.SHA256)
	}
	if manifest.SchemaVersion != 2 || !ociManifestMediaTypes[manifest.MediaType] {
		return fmt.Errorf("oci manifest sha256:%s has unsupported schema or mediaType", spec.Manifest.SHA256)
	}
	if !ociConfigMediaTypes[manifest.Config.MediaType] {
		return fmt.Errorf("oci config sha256:%s has unsupported mediaType", spec.Config.SHA256)
	}
	if len(manifest.Layers) != len(spec.Layers) {
		return fmt.Errorf("oci layer count mismatch for sha256:%s", spec.Manifest.SHA256)
	}
	for i, layer := range manifest.Layers {
		if !ociLayerMediaTypes[layer.MediaType] {
			return fmt.Errorf("oci layer sha256:%s has unsupported mediaType", spec.Layers[i].SHA256)
		}
	}
	if manifest.Config.Digest != "sha256:"+spec.Config.SHA256 ||
		manifest.Config.Size != int64(len(bodies[spec.Config.SHA256])) {
		return fmt.Errorf("oci config binding mismatch for sha256:%s", spec.Config.SHA256)
	}
	for i, layer := range manifest.Layers {
		artifact := spec.Layers[i]
		if layer.Digest != "sha256:"+artifact.SHA256 ||
			layer.Size != int64(len(bodies[artifact.SHA256])) {
			return fmt.Errorf("oci layer binding mismatch for sha256:%s", artifact.SHA256)
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return fmt.Errorf("%w: OCI layout directory must be empty", sandbox.ErrStateConflict)
	}
	for digest, body := range bodies {
		blobDir := filepath.Join(dir, "blobs", "sha256")
		if err := os.MkdirAll(blobDir, 0o700); err != nil {
			return err
		}
		if err := writePreloadArtifact(filepath.Join(blobDir, digest), body); err != nil {
			return err
		}
	}
	if err := writePreloadArtifact(filepath.Join(dir, "oci-layout"),
		[]byte("{\"imageLayoutVersion\":\"1.0.0\"}\n")); err != nil {
		return err
	}
	manifestEntry := map[string]any{
		"mediaType": manifest.MediaType,
		"digest":    "sha256:" + spec.Manifest.SHA256,
		"size":      len(bodies[spec.Manifest.SHA256]),
	}
	if spec.Reference != "" {
		manifestEntry["annotations"] = map[string]string{"org.opencontainers.image.ref.name": spec.Reference}
	}
	index := map[string]any{
		"schemaVersion": 2,
		"manifests":     []map[string]any{manifestEntry},
	}
	raw, err := json.Marshal(index)
	if err != nil {
		return err
	}
	return writePreloadArtifact(filepath.Join(dir, "index.json"), append(raw, '\n'))
}
