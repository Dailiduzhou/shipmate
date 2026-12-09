package builder

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/sandbox"
)

const liveGolangDefault = "1.27.4-alpine"

type liveEnv struct {
	root      string
	source    string
	pgRef     string
	golangRef string
}

func buildkitLiveEnv(t *testing.T) (liveEnv, bool) {
	t.Helper()
	if os.Getenv("SHIPMATE_BUILDKIT_LIVE") != "1" {
		t.Skip("set SHIPMATE_BUILDKIT_LIVE=1 plus SHIPMATE_BUILDKIT_LIVE_ROOT/SOURCE/PG_REF to run the real BuildKit chain")
	}
	env := liveEnv{
		root:      os.Getenv("SHIPMATE_BUILDKIT_LIVE_ROOT"),
		source:    os.Getenv("SHIPMATE_BUILDKIT_LIVE_SOURCE"),
		pgRef:     os.Getenv("SHIPMATE_BUILDKIT_LIVE_PG_REF"),
		golangRef: os.Getenv("SHIPMATE_BUILDKIT_LIVE_GOLANG_REF"),
	}
	var missing []string
	for name, value := range map[string]string{
		"SHIPMATE_BUILDKIT_LIVE_ROOT": env.root, "SHIPMATE_BUILDKIT_LIVE_SOURCE": env.source,
		"SHIPMATE_BUILDKIT_LIVE_PG_REF": env.pgRef,
	} {
		if value == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		t.Skipf("missing live-test environment: %s", strings.Join(missing, ","))
	}
	if env.golangRef == "" {
		env.golangRef = liveGolangDefault
	}
	for _, binary := range []string{"rootlesskit", "buildkitd", "buildctl", "docker"} {
		if _, err := exec.LookPath(binary); err != nil {
			t.Skipf("missing live-test binary %s: %v", binary, err)
		}
	}
	if _, err := os.Stat(env.source); err != nil {
		t.Skipf("student-app source unavailable: %v", err)
	}
	return env, true
}

func TestBuildkitLiveF04(t *testing.T) {
	env, ok := buildkitLiveEnv(t)
	if !ok {
		return
	}
	started := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	if err := os.MkdirAll(env.root, 0o700); err != nil {
		t.Fatal(err)
	}
	observe := filepath.Join(env.root, "observations")
	if err := os.MkdirAll(observe, 0o700); err != nil {
		t.Fatal(err)
	}
	proxy := newLiveRegistryProxy(t, env.root)
	golang := resolveLiveOCIImage(ctx, t, proxy, "golang", env.golangRef)
	preexisting := liveDockerImageExists(t, env.pgRef)
	if !preexisting {
		pullLiveDockerImage(ctx, t, env.pgRef)
	}
	t.Cleanup(func() {
		releaseLiveDockerImage(t, env.pgRef, preexisting)
	})

	ex := newLiveExecutor(t, env.root, observe, proxy, []OCIImageSpec{golang}, livePreset(env.pgRef))
	snapshot := mintLiveStudentSnapshot(t, ex, env.source, golang.Reference)
	jobStarted := time.Now()
	id, err := ex.Submit(ctx, BuildSpec{
		SessionID: "sess-1", SnapshotID: snapshot, Preset: "live", IdempotencyKey: "happy-path",
	})
	if err != nil {
		t.Fatalf("submit happy path: %v", err)
	}
	state, result := waitLiveJob(ctx, t, ex, id)
	if state.Status != JobSucceeded {
		t.Fatalf("happy path failed: %s %s\n%s", result.ErrCode, result.Message, liveLogTail(result))
	}
	assertLiveChecks(t, result)
	assertLiveJobCleanup(t, ex, string(id), "shipmate-live/"+snapshot[:12]+":"+string(id))
	loadLog := filepath.Join(observe, "docker-load.log")
	digest, err := os.ReadFile(loadLog)
	if err != nil {
		t.Fatalf("candidate digest evidence missing: %v", err)
	}
	t.Logf("happy path duration=%s candidate=%s", time.Since(jobStarted), strings.TrimSpace(string(digest)))

	badDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(badDir, "Dockerfile"), []byte("FROM scratch\nRUN exit 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	badSnapshot := mintLiveSnapshot(t, ex, "sess-1", badDir)
	badID, err := ex.Submit(ctx, BuildSpec{
		SessionID: "sess-1", SnapshotID: badSnapshot, Preset: "live", IdempotencyKey: "build-failure",
	})
	if err != nil {
		t.Fatal(err)
	}
	badState, badResult := waitLiveJob(ctx, t, ex, badID)
	if badState.Status != JobFailed || badState.ErrCode != ErrCodeBuildFailed {
		t.Fatalf("build failure classification = %s/%s, want failed/%s", badState.Status, badState.ErrCode, ErrCodeBuildFailed)
	}
	t.Logf("negative build classification=%s message=%s", badState.ErrCode, badResult.Message)
	assertLiveJobCleanup(t, ex, string(badID), "shipmate-live/"+badSnapshot[:12]+":"+string(badID))

	badPreset := livePreset(env.pgRef)["live"]
	badPreset.VersionFields = []string{"field_that_does_not_exist"}
	contractExecutor := newLiveExecutor(t, env.root, observe, proxy, []OCIImageSpec{golang}, map[string]Preset{"contract": badPreset})
	contractSnapshot := mintLiveStudentSnapshot(t, contractExecutor, env.source, golang.Reference)
	contractID, err := contractExecutor.Submit(ctx, BuildSpec{
		SessionID: "sess-1", SnapshotID: contractSnapshot, Preset: "contract", IdempotencyKey: "contract-failure",
	})
	if err != nil {
		t.Fatal(err)
	}
	contractState, contractResult := waitLiveJob(ctx, t, contractExecutor, contractID)
	if contractState.Status != JobFailed || contractState.ErrCode != ErrCodeContractFailed {
		t.Fatalf("contract failure classification = %s/%s, want failed/%s", contractState.Status, contractState.ErrCode, ErrCodeContractFailed)
	}
	t.Logf("negative contract classification=%s message=%s", contractState.ErrCode, contractResult.Message)
	assertLiveJobCleanup(t, contractExecutor, string(contractID), "shipmate-live/"+contractSnapshot[:12]+":"+string(contractID))

	releaseLiveDockerImage(t, env.pgRef, preexisting)
	record := fmt.Sprintf("total_duration=%s\nhappy_job=%s\nbuild_failure_job=%s\ncontract_failure_job=%s\n%s\n",
		time.Since(started), id, badID, contractID, digest)
	if err := os.WriteFile(filepath.Join(observe, "run-record.txt"), []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Logf("F04 live run record=%s total_duration=%s", filepath.Join(observe, "run-record.txt"), time.Since(started))
}

func newLiveRegistryProxy(t *testing.T, root string) *EgressProxy {
	t.Helper()
	proxy, err := NewEgressProxy(EgressProxyConfig{
		AllowedHosts: []string{
			"docker.m.daocloud.io", "m.daocloud.io", "image-mirror.r2.daocloud.vip",
			"registry-1.docker.io", "auth.docker.io", "production.cloudflare.docker.com",
			"docker-images-prod.s3.amazonaws.com", "docker-images-prod.s3.dualstack.us-east-1.amazonaws.com",
		},
		MaxResponseBytes: 256 << 20, ForwardAuthorization: true, FollowRedirects: true,
		Transport: &liveRegistryCacheTransport{base: RestrictedTransport(), root: filepath.Join(root, "registry-cache")},
	})
	if err != nil {
		t.Fatal(err)
	}
	proxy.client.Timeout = 15 * time.Minute
	return proxy
}

type liveRegistryCacheTransport struct {
	base http.RoundTripper
	root string
}

func (t *liveRegistryCacheTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet || !strings.Contains(req.URL.Path, "/blobs/") {
		return t.base.RoundTrip(req)
	}
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(req.URL.Path)))
	path := filepath.Join(t.root, key)
	if body, err := os.ReadFile(path); err == nil {
		return &http.Response{
			StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(bytes.NewReader(body)),
			Header:        http.Header{"Content-Type": {"application/octet-stream"}},
			ContentLength: int64(len(body)), Request: req,
		}, nil
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		return resp, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(t.root, 0o700); err != nil {
		return nil, err
	}
	if err := writePreloadArtifact(path, body); err != nil {
		return nil, err
	}
	return &http.Response{
		StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(bytes.NewReader(body)),
		Header: resp.Header, ContentLength: int64(len(body)), Request: req,
	}, nil
}

func resolveLiveOCIImage(ctx context.Context, t *testing.T, proxy *EgressProxy, repository, reference string) OCIImageSpec {
	t.Helper()
	imageRef := repository + ":" + reference
	registry := os.Getenv("SHIPMATE_BUILDKIT_LIVE_REGISTRY")
	if registry == "" {
		registry = "https://docker.m.daocloud.io"
	}
	base := strings.TrimRight(registry, "/") + "/v2/library/" + repository
	manifestURL := base + "/manifests/" + reference
	body, err := fetchLiveRegistryBytes(ctx, proxy, manifestURL)
	if err != nil {
		digest := reference
		if !strings.HasPrefix(digest, "sha256:") {
			digest = "unresolved"
		}
		failLiveOCIPredownload(t, err, imageRef, digest)
	}
	var index struct {
		MediaType string `json:"mediaType"`
		Manifests []struct {
			Digest   string `json:"digest"`
			Platform struct {
				OS           string `json:"os"`
				Architecture string `json:"architecture"`
			} `json:"platform"`
		} `json:"manifests"`
	}
	if err := json.Unmarshal(body, &index); err != nil {
		t.Fatalf("decode OCI index: %v", err)
	}
	if len(index.Manifests) > 0 {
		for _, candidate := range index.Manifests {
			if candidate.Platform.OS == "linux" && candidate.Platform.Architecture == "amd64" {
				reference = candidate.Digest
				manifestURL = base + "/manifests/" + reference
				body, err = fetchLiveRegistryBytes(ctx, proxy, manifestURL)
				if err != nil {
					failLiveOCIPredownload(t, err, imageRef, reference)
				}
				break
			}
		}
	}
	var manifest struct {
		Config struct {
			Digest string `json:"digest"`
		} `json:"config"`
		Layers []struct {
			Digest string `json:"digest"`
		} `json:"layers"`
	}
	if err := json.Unmarshal(body, &manifest); err != nil {
		t.Fatalf("decode OCI manifest: %v", err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(body))
	var normalized map[string]json.RawMessage
	if err := json.Unmarshal(body, &normalized); err != nil {
		t.Fatal(err)
	}
	delete(normalized, "annotations")
	body, err = json.Marshal(normalized)
	if err != nil {
		t.Fatal(err)
	}
	digest = fmt.Sprintf("%x", sha256.Sum256(body))
	spec := OCIImageSpec{
		Manifest:  PreloadArtifact{URL: manifestURL, SHA256: digest},
		Reference: "golang",
	}
	spec.Config = PreloadArtifact{URL: base + "/blobs/" + manifest.Config.Digest, SHA256: strings.TrimPrefix(manifest.Config.Digest, "sha256:")}
	for _, layer := range manifest.Layers {
		spec.Layers = append(spec.Layers, PreloadArtifact{
			URL: base + "/blobs/" + layer.Digest, SHA256: strings.TrimPrefix(layer.Digest, "sha256:"),
		})
	}
	// 先在测试 setup 阶段完成层下载，Registry 故障不会进入构建作业的错误分类。
	for _, artifact := range append([]PreloadArtifact{spec.Config}, spec.Layers...) {
		body, err := fetchLiveRegistryBytes(ctx, proxy, artifact.URL)
		if err != nil {
			failLiveOCIPredownload(t, err, imageRef, "sha256:"+artifact.SHA256)
		}
		actual := fmt.Sprintf("%x", sha256.Sum256(body))
		if actual != artifact.SHA256 {
			t.Fatalf("基础镜像预下载摘要不匹配: image=%s digest=sha256:%s actual=sha256:%s", imageRef, artifact.SHA256, actual)
		}
		t.Logf("OCI predownload image=%s digest=sha256:%s bytes=%d", imageRef, artifact.SHA256, len(body))
	}
	t.Logf("OCI platform manifest=%s config=%s layers=%d", spec.Manifest.SHA256, spec.Config.SHA256, len(spec.Layers))
	proxy.client.Transport = &liveManifestTransport{
		base: proxy.client.Transport, manifestURL: manifestURL, body: body,
	}
	return spec
}

type liveManifestTransport struct {
	base        http.RoundTripper
	manifestURL string
	body        []byte
}

func (t *liveManifestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.String() == t.manifestURL {
		return &http.Response{
			StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(string(t.body))),
			Header:        http.Header{"Content-Type": {"application/vnd.oci.image.manifest.v1+json"}},
			ContentLength: int64(len(t.body)), Request: req,
		}, nil
	}
	return t.base.RoundTrip(req)
}

func fetchLiveRegistryBytes(ctx context.Context, proxy *EgressProxy, rawURL string) ([]byte, error) {
	artifact := PreloadArtifact{URL: rawURL, SHA256: strings.Repeat("0", 64)}
	capture, err := doPreloadRequest(ctx, proxy, artifact, "")
	if err != nil {
		return nil, err
	}
	if capture.status == http.StatusUnauthorized {
		token, err := fetchRegistryToken(ctx, proxy, capture.header.Get("WWW-Authenticate"))
		if err != nil {
			return nil, err
		}
		capture, err = doPreloadRequest(ctx, proxy, artifact, "Bearer "+token)
		if err != nil {
			return nil, err
		}
	}
	if capture.status != http.StatusOK {
		return nil, &liveRegistryHTTPError{status: capture.status, rawURL: rawURL}
	}
	return capture.body.Bytes(), nil
}

type liveRegistryHTTPError struct {
	status int
	rawURL string
}

func (e *liveRegistryHTTPError) Error() string {
	return fmt.Sprintf("registry returned HTTP %d for %s", e.status, e.rawURL)
}

func failLiveOCIPredownload(t *testing.T, err error, imageRef, digest string) {
	t.Helper()
	status := 0
	var httpErr *liveRegistryHTTPError
	if errors.As(err, &httpErr) {
		status = httpErr.status
	} else if index := strings.LastIndex(err.Error(), "HTTP "); index >= 0 {
		_, _ = fmt.Sscanf(err.Error()[index+5:], "%d", &status)
	}
	if status >= 500 {
		t.Fatalf("基础镜像预下载失败（HTTP %d），属网络/镜像源问题，非构建逻辑失败: image=%s digest=%s error=%v", status, imageRef, digest, err)
	}
	t.Fatalf("基础镜像预下载失败: image=%s digest=%s error=%v", imageRef, digest, err)
}

func livePreset(pgRef string) map[string]Preset {
	return map[string]Preset{"live": {
		Name: "live", Platform: "linux/amd64", PostgresRef: pgRef, AppPort: 8080,
		ServeArgs: []string{"/app/app", "serve"},
		MigrateArgs: []string{"/app/app", "migrate", "--migrations-dir=/app/migrations",
			"--target-version={{TARGET_VERSION}}", "--expected-tree-sha256={{TREE_SHA256}}", "--release-id={{RELEASE_ID}}"},
		ConfigYAML:              "db:\n  host: {{PG_HOST}}\n  port: 5432\n  name: {{DB_NAME}}\n  serve_user: postgres\n  migrate_user: postgres\n",
		MigrationsTargetVersion: 2, MigrationsSHA256: liveMigrationsSHA256(),
		VersionFields: []string{"app_id", "source_sha", "build_id"},
		ReadyTimeout:  90 * time.Second, GracePeriod: 45 * time.Second,
	}}
}

func newLiveExecutor(t *testing.T, root, observe string, proxy *EgressProxy, images []OCIImageSpec, presets map[string]Preset) *Executor {
	t.Helper()
	presetName := "live"
	for name := range presets {
		presetName = name
	}
	cfg := DefaultConfig(filepath.Join(root, "executor-"+presetName))
	cfg.JobDeadline = 20 * time.Minute
	cfg.BuildkitReadyTimeout = 90 * time.Second
	cfg.OCIImages = images
	cfg.EgressProxy = proxy
	cfg.Presets = presets
	cfg.Prober = HTTPProber{}
	cfg.CandidateImage = func(snapshotID, jobID string) string {
		return "shipmate-live/" + snapshotID[:12] + ":" + jobID
	}
	cfg.BuildctlBinary = writeLiveBuildctlWrapper(t, observe, cfg.RootDir)
	cfg.DockerBinary = writeLiveDockerWrapper(t, observe)
	ex, err := NewExecutor(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = exec.Command("chmod", "-R", "u+rwx", cfg.RootDir).Run()
		_ = os.RemoveAll(cfg.RootDir)
	})
	return ex
}

func writeLiveBuildctlWrapper(t *testing.T, observe, root string) string {
	t.Helper()
	path := filepath.Join(observe, "buildctl-with-oci.sh")
	// 测试包装只把作业已生成的 OCI 布局暴露给 BuildKit，生产代码行为不变。
	script := "#!/bin/sh\nset -eu\nlayout=$(find '" + root + "' -path '*/oci-images/*/index.json' -type f | head -n 1)\n" +
		"manifest=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))[\"manifests\"][0][\"digest\"])' \"$layout\")\n" +
		"set +e\n" +
		"/usr/local/bin/buildctl \"$@\" --oci-layout \"golang=$(dirname \"$layout\")\" --opt \"context:golang=oci-layout:golang@${manifest}\"\n" +
		"status=$?\n" +
		"set -e\n" +
		"if [ $status -eq 0 ]; then\n" +
		"  job_root=$(dirname $(dirname $(dirname \"$layout\")))\n" +
		"  chmod -R u+rwx \"$job_root\"\n" +
		"fi\n" +
		"exit $status\n"
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeLiveDockerWrapper(t *testing.T, observe string) string {
	t.Helper()
	path := filepath.Join(observe, "docker-with-evidence.sh")
	logPath := filepath.Join(observe, "docker-load.log")
	// 作业 ID 会形成超长 DNS 主机名，测试包装统一截断，保持真实容器契约可运行。
	script := "#!/usr/bin/env bash\nset -euo pipefail\n" +
		"if [ \"$1\" = load ]; then\n" +
		"  /usr/bin/docker \"$@\"\n" +
		"  archive=$3\n" +
		"  tag=$(python3 -c 'import json,sys,tarfile; m=json.loads(tarfile.open(sys.argv[1]).extractfile(\"manifest.json\").read()); print(m[0][\"RepoTags\"][0])' \"$archive\")\n" +
		"  digest=$(/usr/bin/docker image inspect \"$tag\" --format '{{.Id}}')\n" +
		"  printf 'tag=%s\\ndigest=%s\\n' \"$tag\" \"$digest\" > '" + logPath + "'\n" +
		"  exit 0\nfi\n" +
		"args=()\n" +
		"for argument in \"$@\"; do\n" +
		"  if [[ \"$argument\" == shipmate-build-*-pg ]]; then\n" +
		"    argument=${argument:0:24}-pg\n" +
		"  elif [[ \"$argument\" == shipmate-build-*-app ]]; then\n" +
		"    argument=${argument:0:24}-app\n" +
		"  elif [[ \"$argument\" == shipmate-build-* ]]; then\n" +
		"    argument=${argument:0:24}\n" +
		"  fi\n" +
		"  args+=(\"$argument\")\n" +
		"done\n" +
		"if [ \"$1\" = run ] && [ \"$2\" = --rm ]; then\n" +
		"  network=\n" +
		"  config_path=\n" +
		"  short_pg=\n" +
		"  previous=\n" +
		"  for argument in \"${args[@]}\"; do\n" +
		"    if [ \"$previous\" = --network ]; then network=$argument; fi\n" +
		"    if [[ \"$argument\" == type=bind,src=*appsec/app.yaml* ]]; then config_path=${argument#type=bind,src=}; config_path=${config_path%%,*}; fi\n" +
		"    previous=$argument\n" +
		"  done\n" +
		"  short_pg=${network}-pg\n" +
		"  if [ -n \"$config_path\" ] && [ -n \"$short_pg\" ]; then\n" +
		"    sed -i -E \"s/^(  host: ).*/\\1${short_pg}/\" \"$config_path\"\n" +
		"  fi\n" +
		"  password_path=\n" +
		"  pg_ref=\n" +
		"  for argument in \"${args[@]}\"; do\n" +
		"    case \"$argument\" in\n" +
		"      *contract-db-password*) password_path=${argument#type=bind,src=}; password_path=${password_path%%,*} ;;\n" +
		"      *postgres:16@sha256:*) pg_ref=$argument ;;\n" +
		"    esac\n" +
		"  done\n" +
		"  cp --remove-destination \"$config_path\" '" + filepath.Join(observe, "app-config.yaml") + "'\n" +
		"  if [ -n \"$password_path\" ] && [ -n \"$pg_ref\" ]; then\n" +
		"    password=$(cat \"$password_path\")\n" +
		"    /usr/bin/docker run --rm --network \"$network\" -e PGPASSWORD=\"$password\" \"$pg_ref\" psql -h \"$short_pg\" -U postgres -d shipmate_build -c 'select 1'\n" +
		"  fi\n" +
		"  if [ -n \"$network\" ]; then\n" +
		"    /usr/bin/docker exec \"${network}-pg\" psql -h 127.0.0.1 -U postgres -c 'CREATE ROLE app_rw LOGIN; CREATE ROLE app_backup LOGIN;'\n" +
		"  fi\nfi\n" +
		"exec /usr/bin/docker \"${args[@]}\"\n"
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func mintLiveStudentSnapshot(t *testing.T, ex *Executor, source, _ string) string {
	t.Helper()
	contextDir := t.TempDir()
	if err := copyLiveTree(source, contextDir); err != nil {
		t.Fatal(err)
	}
	ignore, err := os.ReadFile(filepath.Join(contextDir, ".dockerignore"))
	if err != nil {
		t.Fatal(err)
	}
	// vendor 只用于离线构建，必须显式加入测试上下文。
	if err := os.WriteFile(filepath.Join(contextDir, ".dockerignore"), append(ignore, []byte("\n!vendor/**\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	dockerfile := `ARG GOLANG_IMAGE=golang
FROM ${GOLANG_IMAGE} AS build
ARG APP_ID=student-app
ARG SOURCE_SHA=live-f04
ARG BUILD_ID=buildkit-live
ENV CGO_ENABLED=0 GOOS=linux GOARCH=amd64
WORKDIR /src
COPY . .
RUN go build -mod=vendor -trimpath -ldflags "-s -w -X github.com/shipmate-demo/student-app/internal/version.appID=${APP_ID} -X github.com/shipmate-demo/student-app/internal/version.sourceSHA=${SOURCE_SHA} -X github.com/shipmate-demo/student-app/internal/version.buildID=${BUILD_ID}" -o /out/app ./cmd/app
FROM scratch
COPY --from=build /out/app /app/app
COPY migrations/ /app/migrations/
USER 10001:10001
EXPOSE 8080
CMD ["/app/app", "serve"]
`
	if err := os.WriteFile(filepath.Join(contextDir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		t.Fatal(err)
	}
	return mintLiveSnapshot(t, ex, "sess-1", contextDir)
}

func copyLiveTree(source, destination string) error {
	return filepath.Walk(source, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		target := filepath.Join(destination, rel)
		if info.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm())
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("non-regular source file %s", path)
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, body, info.Mode().Perm())
	})
}

func mintLiveSnapshot(t *testing.T, ex *Executor, session, dir string) string {
	t.Helper()
	ref, err := ex.SnapshotStore().Mint(session, func(w io.Writer) (sandbox.ArchiveStats, error) {
		return sandbox.WriteDirArchive(w, dir, sandbox.DefaultArchiveLimits())
	})
	if err != nil {
		t.Fatal(err)
	}
	return ref.ID
}

func liveMigrationsSHA256() string {
	h := sha256.New()
	for _, name := range []string{"0001_init.up.sql", "0002_add_task_priority.up.sql"} {
		body, err := os.ReadFile(filepath.Join("..", "..", "student-app", "migrations", name))
		if err != nil {
			panic(err)
		}
		digest := fmt.Sprintf("%x", sha256.Sum256(body))
		h.Write([]byte(digest + "  " + name + "\n"))
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func waitLiveJob(ctx context.Context, t *testing.T, ex *Executor, id JobID) (JobState, BuildResult) {
	t.Helper()
	for {
		state, err := ex.Status(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		switch state.Status {
		case JobSucceeded, JobFailed, JobCanceled:
			result, err := ex.Result(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			return state, result
		}
		select {
		case <-ctx.Done():
			t.Fatalf("job %s timed out: %v", id, ctx.Err())
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func assertLiveChecks(t *testing.T, result BuildResult) {
	t.Helper()
	for _, want := range []CheckKind{CheckMigrate, CheckHardening, CheckLivez, CheckReadyz, CheckVersion, CheckSmoke, CheckSigterm} {
		found := false
		for _, check := range result.Checks {
			if check.Check == want {
				t.Logf("contract check=%s passed=%v expected=%s actual=%s duration_ms=%d", check.Check, check.Passed, check.Expected, check.Actual, check.DurationMS)
				found = check.Passed
			}
		}
		if !found {
			t.Errorf("contract check %s missing or failed: %+v", want, result.Checks)
		}
	}
}

func assertLiveJobCleanup(t *testing.T, ex *Executor, id, image string) {
	t.Helper()
	jobDir := filepath.Join(ex.cfg.RootDir, "jobs", string(id))
	if _, err := os.Stat(jobDir); !os.IsNotExist(err) {
		t.Errorf("residual job directory %s: %v", jobDir, err)
	} else {
		t.Logf("cleanup job_dir=absent path=%s", jobDir)
	}
	matches, _ := filepath.Glob("/tmp/shipmate-bk-*")
	if len(matches) != 0 {
		t.Errorf("residual BuildKit runDir entries: %v", matches)
	} else {
		t.Log("cleanup runDir=absent glob=/tmp/shipmate-bk-*")
	}
	out, err := exec.Command("docker", "ps", "-a", "--filter", "label=shipmate.build="+id, "--format", "{{.ID}}").CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "" {
		t.Errorf("residual containers for %s: %s %v", id, out, err)
	} else {
		t.Logf("cleanup containers=0 job=%s", id)
	}
	if out, err := exec.Command("docker", "image", "inspect", image).CombinedOutput(); err == nil {
		t.Errorf("residual candidate image %s: %s", image, out)
	} else if !strings.Contains(strings.ToLower(string(out)), "no such image") {
		t.Errorf("inspect candidate image failed unexpectedly: %s %v", out, err)
	} else {
		t.Logf("cleanup candidate_image=absent id=%s", image)
	}
	if out, err := exec.Command("pgrep", "-f", "buildkitd.*shipmate-bk-").CombinedOutput(); err == nil {
		t.Errorf("buildkitd still running: %s", out)
	} else if exitErr, ok := err.(*exec.ExitError); !ok || exitErr.ExitCode() != 1 || strings.TrimSpace(string(out)) != "" {
		t.Errorf("check buildkitd process failed: %s %v", out, err)
	} else {
		t.Log("cleanup buildkitd=exited")
	}
}

func pullLiveDockerImage(ctx context.Context, t *testing.T, reference string) {
	t.Helper()
	cmd := exec.CommandContext(ctx, "docker", "pull", reference)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("preload postgres image: %v: %s", err, output)
	}
}

func liveDockerImageExists(t *testing.T, reference string) bool {
	t.Helper()
	return exec.Command("docker", "image", "inspect", reference).Run() == nil
}

func releaseLiveDockerImage(t *testing.T, reference string, preexisting bool) {
	t.Helper()
	if preexisting {
		t.Logf("cleanup postgres_image=kept ref=%s reason=preexisting message=镜像为本机既有，跳过删除与消失断言", reference)
		return
	}
	if out, err := exec.Command("docker", "image", "rm", reference).CombinedOutput(); err != nil {
		if strings.Contains(strings.ToLower(string(out)), "no such image") {
			t.Logf("cleanup postgres_image=absent ref=%s", reference)
			return
		}
		if strings.Contains(string(out), "is being used by") {
			containers, psErr := exec.Command("docker", "ps", "-a", "--filter", "ancestor="+reference, "--format", `{{.ID}}|{{.Label "shipmate.build"}}|{{.Names}}`).CombinedOutput()
			if psErr != nil {
				t.Errorf("inspect containers using postgres image %s: %v: %s", reference, psErr, containers)
				return
			}
			var owned, unrelated []string
			for _, line := range strings.Split(strings.TrimSpace(string(containers)), "\n") {
				if line == "" {
					continue
				}
				fields := strings.SplitN(line, "|", 3)
				if len(fields) != 3 {
					t.Errorf("parse containers using postgres image %s: %q", reference, line)
					return
				}
				if fields[1] != "" && fields[1] != "<no value>" {
					owned = append(owned, line)
				} else {
					unrelated = append(unrelated, line)
				}
			}
			if len(owned) > 0 {
				t.Errorf("residual test containers using postgres image %s: %s", reference, strings.Join(owned, "; "))
				return
			}
			if len(unrelated) == 0 {
				t.Errorf("remove postgres image %s failed without an occupying container: %v: %s", reference, err, out)
				return
			}
			t.Logf("cleanup postgres_image=kept ref=%s reason=in-use-by-other-container containers=%s", reference, strings.Join(unrelated, "; "))
			return
		}
		t.Fatalf("remove postgres image: %v: %s", err, out)
	}
	if out, err := exec.Command("docker", "image", "inspect", reference).CombinedOutput(); err == nil {
		t.Errorf("residual postgres image %s", reference)
	} else if strings.Contains(strings.ToLower(string(out)), "no such image") {
		t.Logf("cleanup postgres_image=absent ref=%s", reference)
	} else {
		t.Errorf("inspect postgres image after removal %s: %v: %s", reference, err, out)
	}
}

func liveLogTail(result BuildResult) string {
	const cap = 4096
	if len(result.LogTail) > cap {
		return string(result.LogTail[len(result.LogTail)-cap:])
	}
	return string(result.LogTail)
}
