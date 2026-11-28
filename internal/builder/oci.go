package builder

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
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

type ociDescriptor struct {
	MediaType string
	Digest    string
	Size      int64
}

type ociManifestDocument struct {
	SchemaVersion int
	MediaType     string
	Config        ociDescriptor
	Layers        []ociDescriptor
}

func DecodeExactObject(data []byte, allowed map[string]bool) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	token, err := dec.Token()
	if err != nil || token != json.Delim('{') {
		return nil, fmt.Errorf("expected JSON object")
	}
	out := make(map[string]json.RawMessage)
	for dec.More() {
		keyToken, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := keyToken.(string)
		if !ok || !allowed[key] {
			return nil, fmt.Errorf("unexpected JSON key %q", key)
		}
		if _, exists := out[key]; exists {
			return nil, fmt.Errorf("duplicate JSON key %q", key)
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, err
		}
		out[key] = raw
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return nil, fmt.Errorf("trailing JSON content")
	}
	return out, nil
}

func RequiredJSON(obj map[string]json.RawMessage, key string) (json.RawMessage, error) {
	raw, ok := obj[key]
	if !ok || len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, fmt.Errorf("required JSON key %q is missing or null", key)
	}
	return raw, nil
}

func parseOCIDescriptor(data []byte) (ociDescriptor, error) {
	var out ociDescriptor
	obj, err := DecodeExactObject(data, map[string]bool{"mediaType": true, "digest": true, "size": true})
	if err != nil {
		return out, err
	}
	for _, field := range []struct {
		name   string
		target *string
	}{{"mediaType", &out.MediaType}, {"digest", &out.Digest}} {
		raw, err := RequiredJSON(obj, field.name)
		if err != nil {
			return out, err
		}
		if err := json.Unmarshal(raw, field.target); err != nil {
			return out, fmt.Errorf("%s must be a string", field.name)
		}
	}
	rawSize, err := RequiredJSON(obj, "size")
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(rawSize, &out.Size); err != nil {
		return out, fmt.Errorf("size must be an integer")
	}
	if out.Size < 0 {
		return out, fmt.Errorf("size must be non-negative")
	}
	return out, nil
}

func parseOCIManifest(data []byte) (ociManifestDocument, error) {
	var out ociManifestDocument
	root, err := DecodeExactObject(data, map[string]bool{
		"schemaVersion": true, "mediaType": true, "config": true, "layers": true,
	})
	if err != nil {
		return out, err
	}
	rawVersion, err := RequiredJSON(root, "schemaVersion")
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(rawVersion, &out.SchemaVersion); err != nil {
		return out, fmt.Errorf("schemaVersion must be an integer")
	}
	rawType, err := RequiredJSON(root, "mediaType")
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(rawType, &out.MediaType); err != nil {
		return out, fmt.Errorf("mediaType must be a string")
	}
	rawConfig, err := RequiredJSON(root, "config")
	if err != nil {
		return out, err
	}
	out.Config, err = parseOCIDescriptor(rawConfig)
	if err != nil {
		return out, fmt.Errorf("invalid config descriptor: %w", err)
	}
	rawLayers, err := RequiredJSON(root, "layers")
	if err != nil {
		return out, err
	}
	var layerData []json.RawMessage
	if err := json.Unmarshal(rawLayers, &layerData); err != nil {
		return out, fmt.Errorf("layers must be an array")
	}
	for _, rawLayer := range layerData {
		descriptor, err := parseOCIDescriptor(rawLayer)
		if err != nil {
			return out, fmt.Errorf("invalid layer descriptor: %w", err)
		}
		out.Layers = append(out.Layers, descriptor)
	}
	return out, nil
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
		body, err := fetchRegistryArtifact(ctx, proxy, artifact)
		if err != nil {
			return err
		}
		bodies[artifact.SHA256] = body
	}
	manifest, err := parseOCIManifest(bodies[spec.Manifest.SHA256])
	if err != nil {
		return fmt.Errorf("oci manifest sha256:%s is invalid: %w", spec.Manifest.SHA256, err)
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
