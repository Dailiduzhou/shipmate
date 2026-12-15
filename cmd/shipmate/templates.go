package main

import (
	"fmt"
	"strings"
)

func (o initOptions) templates(stack string) map[string]string {
	test := map[string]string{"python": "python3 -m compileall .", "go": "go vet ./... && go test ./...", "node": "npm test --if-present", "unknown": "test -f Dockerfile"}[stack]
	meta, config := statelessMeta, "{}\n"
	if o.profile == "postgres-app" {
		meta, config = postgresMeta, postgresConfig
	}
	gate, needs := "", "verify-candidate"
	if o.mode == "team" {
		gate, needs = teamGate, "[verify-candidate, approve-production]"
	}
	render := strings.NewReplacer("@APP@", o.id, "@REPO@", strings.ToLower(o.app), "@MODE@", o.mode, "@PROFILE@", o.profile,
		"@TEST@", test, "@META@", meta, "@GATE@", gate, "@NEEDS@", needs, "@DOMAIN@", o.domain)
	files := map[string]string{
		"app/.github/workflows/ci.yaml":            render.Replace(ciWorkflow),
		"app/.github/workflows/image-publish.yaml": render.Replace(imageWorkflow),
		"ops/.github/workflows/release.yaml":       render.Replace(releaseWorkflow),
		"host/profile.conf":                        render.Replace(hostProfile),
		"host/config/prod-cfg-v1.yaml":             config,
		"NEXT_STEPS.md":                            o.nextSteps(),
	}
	if o.blue != 0 {
		files["host/deployer.env"] = fmt.Sprintf(deployerEnv, o.stateRoot, o.id, o.blue, o.green)
	}
	return files
}

const deployerEnv = `STUDENT_DEPLOYER_STATE_DIR=%[1]s
STUDENT_DEPLOYER_LOCK_FILE=%[1]s/deployer.lock
STUDENT_DEPLOYER_HOST_POLICY=/etc/shipmate/%[2]s/host-policy.json
STUDENT_DEPLOYER_PROFILE_CONF=/etc/shipmate/%[2]s/profile.conf
STUDENT_DEPLOYER_CONFIG_DIR=/etc/shipmate/%[2]s/config
STUDENT_DEPLOYER_CADDYFILE=/etc/shipmate/%[2]s/Caddyfile
STUDENT_DEPLOYER_COMPOSE_PREFIX=%[2]s-
STUDENT_DEPLOYER_SLOT_PORT_BLUE=%[3]d
STUDENT_DEPLOYER_SLOT_PORT_GREEN=%[4]d
`

const hostProfile = `tls_mode=http
# 同源策略采用 caddyctl 的精确来源列表
cors_mode=allowlist
cors_origins=http://@DOMAIN@
external_url=http://@DOMAIN@
admin_addr=127.0.0.1:2019
`
const postgresConfig = `db:
  host: db
  port: 5432
  name: student_app
  sslmode: disable
  serve_user: app_rw
  migrate_user: app_migrator
`

const ciWorkflow = `name: ci
on:
  pull_request:
    branches: [main]
permissions: { contents: read }
jobs:
  pr-checks:
    runs-on: ubuntu-24.04
    steps:
      - uses: actions/checkout@11bd71901bbe5b1630ceea73d27597364c9af683
        with:
          persist-credentials: false
          fetch-depth: 0
      - name: Syntax and unit tests
        run: |
          set -euo pipefail
          @TEST@
      - uses: hadolint/hadolint-action@54c9adbab1582c2ef04b2016b760714a4bfde3cf
        with:
          failure-threshold: error
      - name: Gitleaks
        run: |
          set -euo pipefail
          docker run --rm -v "$GITHUB_WORKSPACE:/repo:ro" -w /repo \
            zricethezav/gitleaks@sha256:e1b35e12a8c6fa8901f060459cfb6b2fc4c484d3afbe3b029733a3bbfab07055 \
            detect --source . --redact --no-banner --exit-code 1
      - name: Docker build smoke
        run: |
          set -euo pipefail
          docker buildx build --build-arg APP_ID=@APP@ --build-arg SOURCE_SHA="$GITHUB_SHA" \
            --build-arg BUILD_ID="$GITHUB_RUN_ID" --load -t @APP@:pr .
      - name: F05 no checkout in image-publish
        run: |
          set -euo pipefail
          ruby -ryaml -e '
            job = YAML.safe_load_file(".github/workflows/image-publish.yaml").fetch("jobs").fetch("image-publish")
            abort "F05 permissions" unless job["permissions"] == {"packages" => "write"}
            abort "F05 checkout" if job.to_s.downcase.include?("actions/checkout")
          '
`

const statelessMeta = `          jq -n '{migrations_sha256: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
                  highest_migration_version: 0}' > migration.json`

const postgresMeta = `          python3 - <<'PY'
          import hashlib, json, pathlib, re
          tree = hashlib.sha256()
          highest = 0
          for path in sorted(pathlib.Path("migrations").iterdir()):
              if path.suffix != ".sql":
                  continue
              if path.is_symlink() or not re.fullmatch(r"[0-9]{4}_[A-Za-z0-9_-]+\.up\.sql", path.name):
                  raise SystemExit("invalid expand-only migration")
              digest = hashlib.sha256(path.read_bytes()).hexdigest()
              tree.update(f"{digest}  {path.name}\n".encode())
              highest = max(highest, int(path.name[:4]))
          pathlib.Path("migration.json").write_text(json.dumps(
              dict(migrations_sha256=tree.hexdigest(), highest_migration_version=highest)))
          PY`

const imageWorkflow = `name: image-publish
on:
  push:
    branches: [main]
permissions: { contents: read }
jobs:
  main-verify-build:
    runs-on: ubuntu-24.04
    permissions: { contents: read }
    outputs:
      artifact_id: ${{ steps.upload.outputs.artifact-id }}
    steps:
      - uses: actions/checkout@11bd71901bbe5b1630ceea73d27597364c9af683
        with:
          persist-credentials: false
      - name: Verify and build
        run: |
          set -euo pipefail
          @TEST@
          docker buildx build --platform linux/amd64 --build-arg APP_ID=@APP@ \
            --build-arg SOURCE_SHA="$GITHUB_SHA" --build-arg BUILD_ID="$GITHUB_RUN_ID" \
            --output "type=docker,dest=$RUNNER_TEMP/image.tar" -t @APP@:verify .
      - uses: aquasecurity/trivy-action@ed142fd0673e97e23eac54620cfb913e5ce36c25
        with:
          input: ${{ runner.temp }}/image.tar
          scanners: vuln
          severity: HIGH,CRITICAL
          exit-code: '1'
      - uses: aquasecurity/trivy-action@ed142fd0673e97e23eac54620cfb913e5ce36c25
        with:
          input: ${{ runner.temp }}/image.tar
          format: spdx-json
          output: sbom.spdx.json
      - name: Bind build metadata
        run: |
          set -euo pipefail
@META@
          jq '. + {schema_version: 1, app_id: "@APP@", platform: "linux/amd64",
                   source_repository_id: env.GITHUB_REPOSITORY_ID, source_sha: env.GITHUB_SHA,
                   build_run_id: env.GITHUB_RUN_ID}' migration.json > meta.json
          mv "$RUNNER_TEMP/image.tar" image.tar
      - uses: actions/upload-artifact@ea165f8d65b6e75b540449e92b4886f43607fa02
        id: upload
        with:
          name: main-verify-build
          path: |
            image.tar
            sbom.spdx.json
            meta.json
          if-no-files-found: error
  image-publish:
    needs: main-verify-build
    runs-on: ubuntu-24.04
    permissions: { packages: write }
    steps:
      - uses: actions/download-artifact@d3f86a106a0bac45b974a628896c90dbdf5c8093
        with:
          artifact-ids: ${{ needs.main-verify-build.outputs.artifact_id }}
          merge-multiple: true
      - name: Push verified image
        env:
          GH_TOKEN: ${{ github.token }}
        run: |
          set -euo pipefail
          test ! -d .git
          repo="ghcr.io/${GITHUB_REPOSITORY,,}"
          docker load -i image.tar
          docker tag @APP@:verify "$repo:$GITHUB_SHA"
          printf '%s' "$GH_TOKEN" | docker login ghcr.io -u "$GITHUB_ACTOR" --password-stdin
          docker push "$repo:$GITHUB_SHA"
          image="$(docker inspect --format '{{index .RepoDigests 0}}' "$repo:$GITHUB_SHA")"
          [[ "$image" == "$repo"@sha256:* && "$image" =~ @sha256:[a-f0-9]{64}$ ]]
          jq --arg image "$image" '. + {image:$image}' meta.json > candidate.json
      - uses: actions/upload-artifact@ea165f8d65b6e75b540449e92b4886f43607fa02
        with:
          name: candidate.json
          path: candidate.json
          if-no-files-found: error
`

const teamGate = `  approve-production:
    needs: verify-candidate
    runs-on: ubuntu-24.04
    environment: production
    steps:
      - name: Record approval
        run: |
          set -euo pipefail
          echo "Approved $GITHUB_SHA" >> "$GITHUB_STEP_SUMMARY"
`

const releaseWorkflow = `# approval_mode=@MODE@
name: release
on:
  push:
    branches: [main]
    paths: ['requests/prod.json']
permissions: { contents: read }
concurrency: { group: production-release, cancel-in-progress: false }
jobs:
  verify-candidate:
    permissions: { contents: read, actions: read }
    runs-on: ubuntu-24.04
    outputs:
      verified: ${{ steps.verify.outputs.verified }}
    steps:
      - uses: actions/checkout@11bd71901bbe5b1630ceea73d27597364c9af683
        with:
          persist-credentials: false
      - name: Resolve release workflow ID
        env:
          GH_TOKEN: ${{ github.token }}
        run: |
          set -euo pipefail
          gh api "repos/$GITHUB_REPOSITORY/actions/workflows/release.yaml" --jq .id > "$RUNNER_TEMP/workflow-id"
      - name: Verify request, policy and trusted build
        id: verify
        env:
          GH_TOKEN: ${{ secrets.STUDENT_APP_READER_TOKEN }}
        run: |
          set -euo pipefail
          test -n "$GH_TOKEN"
          python3 -I - <<'PY'
          import io, json, os, re, zipfile
          from pathlib import Path
          from urllib.request import Request, urlopen

          def require(ok, label):
              if not ok:
                  raise SystemExit("Verification failed: " + label)

          def unique(pairs):
              obj = dict(pairs)
              require(len(pairs) == len(obj), "duplicate key")
              return obj

          def load(data):
              require(len(data) <= 1048576, "JSON size")
              obj = json.loads(data, object_pairs_hook=unique)
              require(type(obj) is dict, "JSON object")
              return obj

          def api(path):
              req = Request("https://api.github.com/repos/@REPO@/" + path, headers={
                  "Accept": "application/vnd.github+json", "X-GitHub-Api-Version": "2022-11-28",
                  "User-Agent": "shipmate-cli/1.0"})
              req.add_unredirected_header("Authorization", "Bearer " + os.environ["GH_TOKEN"])
              with urlopen(req, timeout=30) as response:
                  data = response.read(1048577)
              require(len(data) <= 1048576, "API response size")
              return data

          env = os.environ
          p = load(Path("policies/host-policy.json").read_bytes())
          q = load(Path("requests/prod.json").read_bytes())
          wid = (Path(env["RUNNER_TEMP"]) / "workflow-id").read_text().strip()
          require(set(p) == set("schema_version app_id environment approval_mode app_profile app_repo_id ops_repo_id release_workflow_id image_registry_prefixes allowed_config_revisions ops_scripts_sha256".split()), "policy fields")
          require(type(p["schema_version"]) is int and p["schema_version"] == 1 and
                  p["app_id"] == "@APP@" and p["environment"] == "production" and
                  p["approval_mode"] == "@MODE@" and p["app_profile"] == "@PROFILE@", "policy")
          require(p["ops_repo_id"] == env["GITHUB_REPOSITORY_ID"] and p["release_workflow_id"] == wid
                  and re.fullmatch(r"[1-9][0-9]{0,18}", p["app_repo_id"]), "policy IDs")
          scripts = p["ops_scripts_sha256"]
          require(type(scripts) is dict and len(scripts) <= 32 and all(
              re.fullmatch(r"[A-Za-z0-9._-]+(?:/[A-Za-z0-9._-]+)*/?", k) and
              len(k) <= 512 and not {".", ".."}.intersection(k.split("/")) and
              re.fullmatch(r"[0-9a-f]{64}", v) for k, v in scripts.items()), "script digests")
          if p["app_profile"] == "postgres-app":
              require("scripts/backup-db.sh" in scripts, "backup script digest")
          require(set(q) == set("schema_version app_id source_sha build_run_id image config_revision migration_mode migration_target_version migrations_sha256".split()), "request fields")
          require(type(q["schema_version"]) is int and q["schema_version"] == 1 and q["app_id"] == p["app_id"], "app")
          require(re.fullmatch(r"[a-f0-9]{40}", q["source_sha"]) and re.fullmatch(r"[a-f0-9]{64}", q["migrations_sha256"]), "hashes")
          configs = p["allowed_config_revisions"]
          require(type(configs) is list and q["config_revision"] in configs and
                  all(re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._-]{0,127}", v) for v in configs), "config")
          prefixes = p["image_registry_prefixes"]
          require(re.fullmatch(re.escape("ghcr.io/@REPO@") + r"@sha256:[0-9a-f]{64}", q["image"]) and
                  type(prefixes) is list and all(type(s) is str and len(s) >= 4 for s in prefixes) and
                  q["image"].startswith(tuple(prefixes)), "image")
          rid = q["build_run_id"]
          require(re.fullmatch(r"[1-9][0-9]{0,18}", rid), "run ID")
          run = json.loads(api("actions/runs/" + rid))
          require(str(run["repository"]["id"]) == p["app_repo_id"] and str(run["id"]) == rid and
                  run["path"] == ".github/workflows/image-publish.yaml" and run["event"] == "push" and
                  run["head_branch"] == "main" and run["head_sha"] == q["source_sha"] and
                  run["status"] == "completed" and run["conclusion"] == "success", "build provenance")
          artifacts = json.loads(api("actions/runs/" + rid + "/artifacts"))["artifacts"]
          [aid] = [a["id"] for a in artifacts if a["name"] == "candidate.json" and not a["expired"]]
          data = api(f"actions/artifacts/{aid}/zip")
          with zipfile.ZipFile(io.BytesIO(data)) as z:
              require(z.namelist() == ["candidate.json"] and z.infolist()[0].file_size <= 1048576, "archive")
              candidate = load(z.read("candidate.json"))
          highest = candidate["highest_migration_version"]
          expected = {k:q[k] for k in ("schema_version","app_id","source_sha","build_run_id","image","migrations_sha256")}
          expected.update(source_repository_id=p["app_repo_id"], platform="linux/amd64", highest_migration_version=highest)
          require(candidate == expected and type(candidate["schema_version"]) is int, "candidate binding")
          mode, target = q["migration_mode"], q["migration_target_version"]
          require(type(highest) is int and type(target) is int and 0 <= target <= highest, "migration versions")
          require((mode == "none" and target == highest) or (mode == "expand" and target > 0), "migration mode")
          if p["app_profile"] == "web-stateless":
              require(mode == "none" and highest == 0 and q["migrations_sha256"] ==
                      "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", "stateless")
          q.update(environment=p["environment"], source_repository_id=p["app_repo_id"], platform=candidate["platform"])
          with open(env["GITHUB_STEP_SUMMARY"], "a") as out:
              print("### Verified production request\n\n    " + json.dumps(q), file=out)
          with open(env["GITHUB_OUTPUT"], "a") as out:
              print("verified=" + json.dumps(q, separators=(",", ":")), file=out)
          PY
@GATE@  publish-manifest:
    needs: @NEEDS@
    runs-on: ubuntu-24.04
    permissions: { contents: write }
    steps:
      - name: Assemble manifest
        env:
          VERIFIED: ${{ needs.verify-candidate.outputs.verified }}
        run: |
          set -euo pipefail
          test -n "$VERIFIED"
          jq -en --argjson q "$VERIFIED" --arg expires "$(date -u -d '+24 hours' '+%Y-%m-%dT%H:%M:%SZ')" '
            $q + {release_id: ("prod-" + env.GITHUB_RUN_ID + "-" + env.GITHUB_RUN_ATTEMPT),
                  generation: (env.GITHUB_RUN_NUMBER | tonumber), ops_commit: env.GITHUB_SHA,
                  approval_run_id: env.GITHUB_RUN_ID, approval_run_attempt: (env.GITHUB_RUN_ATTEMPT | tonumber),
                  expires_at: $expires}' > manifest.json
      - uses: actions/upload-artifact@ea165f8d65b6e75b540449e92b4886f43607fa02
        with:
          name: release-prod-${{ github.run_id }}-${{ github.run_attempt }}
          path: manifest.json
          if-no-files-found: error
      - name: Publish immutable release
        env:
          GH_TOKEN: ${{ github.token }}
        run: |
          set -euo pipefail
          tag="release-prod-${GITHUB_RUN_ID}-${GITHUB_RUN_ATTEMPT}"
          gh release create "$tag" manifest.json --repo "$GITHUB_REPOSITORY" \
            --target "$GITHUB_SHA" --title "$tag" --notes "Production $GITHUB_SHA"
`

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }

func (o initOptions) nextSteps() string {
	approval := "请独立审查人批准并合并运维 PR，再批准 release.yaml 的 production 环境。先在该环境设置 Required reviewers 并启用 Prevent self-review。"
	if o.mode == "solo" {
		approval = "检查运维 PR、镜像摘要和提交 SHA，输入 DEPLOY 后 CLI 合并 PR。solo 不等待 production 环境审批。"
	}
	preset, migration, db := "web-generic", "none", "无状态服务只需 compose.stateless.yaml 和 Caddyfile.tmpl，迁移目标固定为 0。"
	if o.profile == "postgres-app" {
		preset, migration = "student-app", "expand"
		db = `准备 PostgreSQL、compose.slot.yaml、compose.migrate.yaml、Caddyfile.tmpl 与两个数据库密码文件。核对 host/config/prod-cfg-v1.yaml 的连接参数。在装有备份脚本的主机上执行以下命令，提交更新后的策略。首次有待跑迁移时使用 expand，后续没有新迁移时改为 none。

~~~bash
set -euo pipefail
hash=$(sha256sum /opt/student-app/scripts/backup-db.sh | cut -d ' ' -f1)
jq --arg hash "$hash" '.ops_scripts_sha256["scripts/backup-db.sh"] = $hash' ops/policies/host-policy.json > policy.tmp
mv policy.tmp ops/policies/host-policy.json
~~~`
	}
	install := `从运行 init 的目录开始。准备两个已有 main 分支的仓库，应用源码已推送至 @APPREPO@。配置 GITHUB_TOKEN、SHIPMATE_RUNTIME_URL 和 SHIPMATE_RUNTIME_API_KEY_FILE，确保 gh 可访问两个仓库。只把各自的工作流提交到对应仓库。以下命令为首次安装创建两个 PR。

~~~bash
set -euo pipefail
shipmate doctor
out=@OUT@
work=$(mktemp -d)
for pair in app:@APPREPO@ ops:@OPS@; do
  repo=${pair#*:}
  kind=${pair%%:*}
  gh repo clone "$repo" "$work/$kind" -- --branch main
  (
    cd "$work/$kind"
    git switch -c setup/shipmate
  )
  mkdir -p "$work/$kind/.github/workflows"
  cp "$out/$kind/.github/workflows/"*.yaml "$work/$kind/.github/workflows/"
  git -C "$work/$kind" add .github/workflows
  git -C "$work/$kind" commit -m "Install Shipmate workflows"
  git -C "$work/$kind" push -u origin setup/shipmate
  gh pr create -R "$repo" --head setup/shipmate --base main --title "Install Shipmate workflows" --body "Review workflow permissions"
done
~~~`
	if o.apply {
		install = `审查并合并 @APPREPO@ 与 @OPS@ 的 shipmate/init 接入 PR。已跳过的仓库无需重复提交。配置 GITHUB_TOKEN、SHIPMATE_RUNTIME_URL 和 SHIPMATE_RUNTIME_API_KEY_FILE。在运行 init 的目录准备运维仓。

~~~bash
set -euo pipefail
shipmate doctor
out=@OUT@
work=$(mktemp -d)
gh repo clone @OPS@ "$work/ops" -- --branch main
~~~`
	}
	hostDir, slotArgs, envInstall, envNote := "/etc/student-app", "", "", ""
	if o.blue != 0 {
		hostDir = "/etc/shipmate/" + o.id
		slotArgs = fmt.Sprintf(" --slot-ports %d:%d --state-root %s", o.blue, o.green, o.stateRoot)
		envInstall = "sudo install -D -m 0644 host/deployer.env " + hostDir + "/deployer.env\n"
		envNote = "为该应用的部署器服务设置 EnvironmentFile=" + hostDir + "/deployer.env。运行 status 和 rollback 时也要加载同一份环境变量。"
	}
	return strings.NewReplacer("@APP@", o.id, "@APPREPO@", o.app, "@OPS@", o.ops, "@MODE@", o.mode, "@PROFILE@", o.profile,
		"@HOSTDIR@", hostDir, "@SLOTS@", slotArgs, "@ENVINSTALL@", envInstall, "@ENVNOTE@", envNote,
		"@DIR@", shellQuote(o.dir), "@OUT@", shellQuote(o.out), "@DOMAIN@", o.domain, "@DB@", db, "@APPROVAL@", approval, "@PRESET@", preset, "@MIGRATION@", migration).Replace(`# @APP@ · @PROFILE@ · @MODE@

## 1. 安装工作流

` + install + `

合并两份工作流。在 @OPS@ 启用不可变发布，设置 Actions Secret STUDENT_APP_READER_TOKEN，授予应用仓 Actions 只读权限。@APPROVAL@

## 2. 绑定真实 ID

release.yaml 进入 main 后，在同一终端执行。三个 ID 必须大于 0。

~~~bash
set -euo pipefail
shipmate init --dir @DIR@ --out @OUT@ --app-repo @APPREPO@ --ops-repo @OPS@ --app-id @APP@ --mode @MODE@ --profile @PROFILE@ --domain @DOMAIN@@SLOTS@ --resolve-github
cd "$out"
~~~

@DB@

~~~bash
set -euo pipefail
git -C "$work/ops" fetch origin main
git -C "$work/ops" switch -c setup/policy origin/main
mkdir -p "$work/ops/policies"
cp ops/policies/host-policy.json "$work/ops/policies/"
git -C "$work/ops" add policies/host-policy.json
if ! git -C "$work/ops" diff --cached --quiet; then
  git -C "$work/ops" commit -m "Bind production policy"
  git -C "$work/ops" push -u origin setup/policy
  gh pr create -R @OPS@ --head setup/policy --base main --title "Bind production policy" --body "Review host policy"
fi
~~~

如有策略 PR，先合并。将已审核的策略与 host 目录同步到装好 student-deployer、Docker、Caddy 和宿主模板的生产机。在该机的输出目录运行。@ENVNOTE@

~~~bash
set -euo pipefail
@ENVINSTALL@sudo install -D -m 0644 ops/policies/host-policy.json @HOSTDIR@/host-policy.json
sudo install -D -m 0644 host/profile.conf @HOSTDIR@/profile.conf
sudo install -D -m 0644 host/config/prod-cfg-v1.yaml @HOSTDIR@/config/prod-cfg-v1.yaml
~~~

## 3. 提交应用改造与发布

在开发机运行。已有完整契约的应用可直接使用成功的 main 构建。

~~~bash
set -euo pipefail
shipmate deploy --app-repo @APPREPO@ --preset @PRESET@ --title "补齐容器化和健康检查契约"
~~~

审查并合并应用 PR。等 image-publish.yaml 成功后执行。

~~~bash
set -euo pipefail
shipmate release --app-repo @APPREPO@ --ops-repo @OPS@ --mode @MODE@ --migration-mode @MIGRATION@ --dry-run
shipmate release --app-repo @APPREPO@ --ops-repo @OPS@ --mode @MODE@ --migration-mode @MIGRATION@
~~~

@APPROVAL@ 部署器轮询获取 manifest.json 后，在宿主机执行 shipmate status。需要切回上一版时执行 shipmate rollback 并输入 ROLLBACK。
`)
}
