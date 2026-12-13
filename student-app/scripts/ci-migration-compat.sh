#!/usr/bin/env bash
# ci-migration-compat.sh — 在线 expand 迁移的 N / N−1 双版本兼容集成测试（PR CI）。
#
# 判据（student-app/AGENTS.md §三.3、F06、DATA01）：
#   1. N−1 镜像在 base 提交的迁移集合上 migrate 后 serve，通过完整 smoke；
#   2. 在线执行当前 PR 的 expand 迁移（N 的迁移集合）后，**N−1 仍可读写**；
#   3. 并行拉起 N 容器，双版本同时读写同一库，跨版本可见性正常。
#
# 所有容器都按生产姿态加固（非 root、只读根、tmpfs noexec、cap_drop ALL、
# no-new-privileges、init），仅绑定回环端口。缺 docker 时以 77 退出（CI 视为未验证）。
set -euo pipefail

BASE_REF="${BASE_REF:-origin/main}"
PG_IMAGE="${PG_IMAGE:-postgres:16@sha256:07abc3f43c9395b0bdbbab36bc25ddb0e8d83cd4fcafb5fb7d6abe14ff156dd8}"
PORT_N1="${PORT_N1:-18081}"
PORT_N="${PORT_N:-18082}"
TIMEOUT="${TIMEOUT:-180}"

command -v docker >/dev/null 2>&1 || { echo "SKIP: docker unavailable (N/N-1 compat not verified)" >&2; exit 77; }
command -v go >/dev/null 2>&1 || { echo "SKIP: go unavailable (smoke not verified)" >&2; exit 77; }

WORK="$(mktemp -d "${TMPDIR:-/tmp}/compat.XXXXXX")"
NET="compat-net-$$"
PG="compat-pg-$$"
N1_APP="compat-n1-$$"
N_APP="compat-n-$$"
cleanup() {
  set +e
  docker rm -f "$N_APP" "$N1_APP" "$PG" >/dev/null 2>&1
  docker network rm "$NET" >/dev/null 2>&1
  git worktree remove --force "$WORK/base" >/dev/null 2>&1
  rm -rf "$WORK"
}
trap cleanup EXIT

log() { printf '[compat] %s\n' "$*"; }
die() { printf '[compat] FATAL: %s\n' "$*" >&2; exit 1; }

log "准备 base（N−1）工作树：$BASE_REF"
git worktree add --detach "$WORK/base" "$BASE_REF" >/dev/null

mapfile -t base_meta < <("$WORK/base/scripts/migrations-meta.sh" "$WORK/base/migrations")
mapfile -t head_meta < <(./scripts/migrations-meta.sh migrations)
BASE_TREE="${base_meta[0]}"; BASE_TARGET="${base_meta[1]}"
HEAD_TREE="${head_meta[0]}"; HEAD_TARGET="${head_meta[1]}"
log "N−1 迁移：tree=$BASE_TREE target=$BASE_TARGET"
log "N   迁移：tree=$HEAD_TREE target=$HEAD_TARGET"

log "构建 N−1 与 N 镜像"
docker build -q \
  --build-arg APP_ID=student-app \
  --build-arg SOURCE_SHA="$BASE_REF" \
  --build-arg BUILD_ID=compat-n1 \
  -t compat-n1:local "$WORK/base" >/dev/null
docker build -q \
  --build-arg APP_ID=student-app \
  --build-arg SOURCE_SHA="$(git rev-parse HEAD)" \
  --build-arg BUILD_ID=compat-n \
  -t compat-n:local . >/dev/null

log "启动临时 PostgreSQL 16"
docker network create "$NET" >/dev/null
docker run -d --name "$PG" --network "$NET" \
  -e POSTGRES_DB=student_app -e POSTGRES_USER=postgres \
  -e POSTGRES_HOST_AUTH_METHOD=trust "$PG_IMAGE" >/dev/null

wait_pg() {
  local i
  for i in $(seq 1 60); do
    if docker exec "$PG" pg_isready -h 127.0.0.1 -U postgres -d student_app >/dev/null 2>&1; then return 0; fi
    sleep 1
  done
  return 1
}
wait_pg || die "PostgreSQL 未在 60s 内就绪"
docker exec -i "$PG" psql -U postgres -d student_app -v ON_ERROR_STOP=1 \
  < docker/db-init/10-roles.sql >/dev/null

# 临时配置与秘密（仅本作业使用；trust 认证下值不重要，但仍不入 argv/日志）。
mkdir -p "$WORK/config" "$WORK/secrets"
cat > "$WORK/config/app.yaml" <<YAML
db:
  host: ${PG}
  port: 5432
  name: student_app
  sslmode: disable
  serve_user: app_rw
  migrate_user: app_migrator
YAML
printf 'compat-placeholder\n' > "$WORK/secrets/db_app_password"
printf 'compat-placeholder\n' > "$WORK/secrets/db_migrator_password"
chmod 0755 "$WORK" "$WORK/config" "$WORK/secrets"
chmod 0444 "$WORK/config/app.yaml" "$WORK/secrets/db_app_password" "$WORK/secrets/db_migrator_password"

run_migrate() { # run_migrate <image> <target> <tree>
  local image="$1" target="$2" tree="$3"
  docker run --rm --network "$NET" \
    --user 10001:10001 --read-only --tmpfs /tmp:noexec,nosuid,nodev \
    --cap-drop ALL --security-opt no-new-privileges --init \
    --mount "type=bind,src=$WORK/config/app.yaml,dst=/run/config/app.yaml,ro" \
    --mount "type=bind,src=$WORK/secrets/db_migrator_password,dst=/run/secrets/db_migrator_password,ro" \
    -e APP_CONFIG_FILE=/run/config/app.yaml \
    -e DB_PASSWORD_FILE=/run/secrets/db_migrator_password \
    "$image" /app/app migrate \
    --migrations-dir=/app/migrations \
    --target-version="$target" \
    --expected-tree-sha256="$tree" \
    --release-id="compat-$$-$target"
}

serve() { # serve <name> <image> <port>
  local name="$1" image="$2" port="$3"
  docker run -d --name "$name" --network "$NET" \
    --user 10001:10001 --read-only --tmpfs /tmp:noexec,nosuid,nodev \
    --cap-drop ALL --security-opt no-new-privileges --init \
    --stop-timeout 30 \
    -p "127.0.0.1:${port}:8080" \
    --mount "type=bind,src=$WORK/config/app.yaml,dst=/run/config/app.yaml,ro" \
    --mount "type=bind,src=$WORK/secrets/db_app_password,dst=/run/secrets/db_app_password,ro" \
    -e APP_CONFIG_FILE=/run/config/app.yaml \
    -e DB_PASSWORD_FILE=/run/secrets/db_app_password \
    "$image" /app/app serve >/dev/null
}

wait_ready() { # wait_ready <port>
  local i
  for i in $(seq 1 60); do
    if curl -fsS --max-time 2 "http://127.0.0.1:$1/readyz" >/dev/null 2>&1; then return 0; fi
    sleep 1
  done
  return 1
}

smoke() { # smoke <primary-port> [extra-port]
  local primary="$1" extra="${2:-}"
  SMOKE_REQUIRED=1 \
  SMOKE_BASE_URL="http://127.0.0.1:${primary}" \
  SMOKE_EXTRA_BASE_URL="${extra:+http://127.0.0.1:${extra}}" \
  SMOKE_PRIORITY_MODE=optional \
  go test -count=1 -timeout "${TIMEOUT}s" ./tests/smoke
}

log "N−1：migrate(base) → serve → smoke"
run_migrate compat-n1:local "$BASE_TARGET" "$BASE_TREE"
serve "$N1_APP" compat-n1:local "$PORT_N1"
wait_ready "$PORT_N1" || die "N−1 容器未就绪"
smoke "$PORT_N1"

log "在线执行 N 的 expand 迁移（旧版本必须继续可读写）"
run_migrate compat-n:local "$HEAD_TARGET" "$HEAD_TREE"
privileged=$(docker exec "$PG" psql -U app_rw -d student_app -XAt -v ON_ERROR_STOP=1 \
  -c "SELECT has_schema_privilege('public','CREATE') OR has_table_privilege('public.schema_migrations','INSERT,UPDATE,DELETE,TRUNCATE');")
[[ "$privileged" == f ]] || die "app_rw 持有建表或迁移账本写权限"
smoke "$PORT_N1"

log "并行拉起 N 容器，验证双版本并发读写与跨版本可见性"
serve "$N_APP" compat-n:local "$PORT_N"
wait_ready "$PORT_N" || die "N 容器未就绪"
smoke "$PORT_N1" "$PORT_N"

log "N / N−1 双版本迁移兼容测试通过（N−1 在 expand 后仍可读写，双版本跨版本可见）"
