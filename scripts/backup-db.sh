#!/usr/bin/env bash
# backup-db.sh — 生产数据库一致性加密备份 + 异地对象存储上传（幂等产物、Fail-Closed）。
#
# 契约（scripts/AGENTS.md §二.4）：
#   * 使用 app_backup 只读账号运行 pg_dump --format=custom --no-owner --no-acl；
#   * 流式经 age 公钥加密生成 .dump.age（明文 dump 全程不落盘，仅流经内存管线）；
#   * 校验非空后上传异地对象存储（保留 RETENTION_DAYS 天，契约区间 7–14 天）；
#   * 成功后在 /var/lib/student-deployer/last-backup.json 原子更新备份成功时间戳与
#     SHA256（供 Deployer 发布前 expand 门禁核验最近有效性）；
#   * 失败立即调用 cmd/notifier 发送独立告警（ERR_BACKUP_FAILED / P1_HIGH），
#     notifier 不可用时将标准载荷落盘 alerts-undelivered/（绝不静默丢失）。
#
# 一致性与完整性设计：
#   * psql 会话先 BEGIN REPEATABLE READ + pg_export_snapshot()，逐表行数统计与
#     pg_dump --snapshot 共用同一 MVCC 快照（写入高峰期也零漂移）；
#   * 元数据（行数、schema_migrations 最高版本、明文 dump SHA256/字节数）同样经
#     age 加密为 .meta.age 随 dump 上传；restore-verify.sh 解密后逐表断言行数、
#     断言最高迁移版本、断言明文 SHA256 复现（零丢失判据）；
#   * 数据库密码仅经 root-only 私密文件进入容器只读挂载的 pgpass，
#     绝不进入 argv、日志或远端产物。
#
# 配置来源（优先级：已导出的环境变量 > --config 配置文件 > 内置默认）：
#   BACKUP_REMOTE          异地对象存储："/abs/path"（本地目录；DR 演练/验收）
#                          或 "<rclone-remote>:<path>"（如 s3prod:student-app-backups）
#   BACKUP_AGE_RECIPIENT   age 公钥（age1...；误配私钥显式拒绝）
#   RETENTION_DAYS         远端保留天数（默认 14，契约区间 [7,14]）
#   PG_IMAGE               客户端镜像（须为 PostgreSQL 16 系，防 pg_dump 降级拒连）
#   DB_NETWORK / DB_HOST   内部 Docker 网络名 / PostgreSQL 容器网络别名
#   DB_NAME / DB_USER      库名 / 备份账号（契约固定 app_backup）
#   DB_PASSWORD_FILE       备份账号密码文件（默认 /etc/student-app/secrets/db_backup_password）
#   STAGING_ROOT / BACKUP_LAST_DIR / LAST_BACKUP_JSON   本地目录族
#
# 退出码：0 成功；1 备份/校验/上传失败（已发独立告警）；2 配置/环境错误。

set -euo pipefail

SELF_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
# shellcheck source=lib/common.sh
. "$SELF_DIR/lib/common.sh"

CONFIG_FILE=${BACKUP_ENV_FILE:-/etc/student-app/backup.env}
while [[ $# -gt 0 ]]; do
  case $1 in
    --config) CONFIG_FILE=$2; shift 2 ;;
    -h|--help) sed -n '2,38p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) sm_fatal 2 "未知参数：$1（支持 --config <file>）" ;;
  esac
done
# 已导出的环境变量优先于配置文件（sm_load_env 跳过已存在键）
sm_load_env "$CONFIG_FILE"

BACKUP_REMOTE=${BACKUP_REMOTE:-}
BACKUP_AGE_RECIPIENT=${BACKUP_AGE_RECIPIENT:-}
RETENTION_DAYS=${RETENTION_DAYS:-14}
PG_IMAGE=${PG_IMAGE:-postgres:16}
DB_NETWORK=${DB_NETWORK:-student-app-db}
DB_HOST=${DB_HOST:-student-app-postgres}
DB_NAME=${DB_NAME:-student_app}
DB_USER=${DB_USER:-app_backup}
DB_PASSWORD_FILE=${DB_PASSWORD_FILE:-/etc/student-app/secrets/db_backup_password}
STAGING_ROOT=${STAGING_ROOT:-/var/lib/student-backup}
BACKUP_LAST_DIR=${BACKUP_LAST_DIR:-$STAGING_ROOT/last}
LAST_BACKUP_JSON=${LAST_BACKUP_JSON:-/var/lib/student-deployer/last-backup.json}

# ---------------------------------------------------------------------------
# 运行态变量与清理
# ---------------------------------------------------------------------------
CLIENT_NAME="student-backup-client-$$"
STAGING_DIR=
PGPASS_PATH=
ALERT_SENT=0

cleanup() { # EXIT 收口：非零退出必达一次独立告警（含 errexit 提前终止的路径）
  local rc=$?
  set +e
  [[ -n ${PGPASS_PATH:-} ]] && rm -f "${PGPASS_PATH}"
  docker rm -fv "${CLIENT_NAME}" >/dev/null 2>&1
  if [[ $rc -eq 0 ]]; then
    [[ -n ${STAGING_DIR:-} ]] && rm -rf "${STAGING_DIR}"
  else
    [[ -n ${STAGING_DIR:-} ]] && sm_warn "失败现场保留（pgpass 已删，无秘密）：${STAGING_DIR}"
    if [[ $ALERT_SENT -eq 0 ]]; then
      sm_err "备份失败退出码=${rc}（本路径未触发结构性告警，由 EXIT 收口补发）"
      sm_send_alert P1_HIGH ERR_BACKUP_FAILED \
        "生产数据库备份失败（exit=${rc}；现场：${STAGING_DIR:-无}；runbook：student-ops/runbooks/ERR_BACKUP_FAILED.md）" \
        || sm_err "告警投递亦失败（本地落盘兜底已执行或不可用）"
    fi
  fi
  exit $rc
}
trap cleanup EXIT
trap 'sm_err "收到中断信号：Fail-Closed 退出（不产出 last-backup.json）"; exit 130' INT TERM

fail_with_alert() { # fail_with_alert <detail>
  sm_err "备份失败：$1"
  ALERT_SENT=1
  sm_send_alert P1_HIGH ERR_BACKUP_FAILED \
    "生产数据库备份失败：$1（runbook：student-ops/runbooks/ERR_BACKUP_FAILED.md）" \
    || sm_err "告警投递亦失败（本地落盘兜底已执行或不可用）"
  exit 1
}

# ---------------------------------------------------------------------------
# 前置校验（Fail-Closed：缺一即 2 类退出）
# ---------------------------------------------------------------------------
validate_config() {
  [[ -n $BACKUP_REMOTE ]] || sm_fatal 2 "BACKUP_REMOTE 未配置（异地对象存储目标缺失）"
  [[ -n $BACKUP_AGE_RECIPIENT ]] || sm_fatal 2 "BACKUP_AGE_RECIPIENT 未配置（age 公钥缺失）"
  case $BACKUP_AGE_RECIPIENT in
    age1*) ;;
    *) sm_fatal 2 "BACKUP_AGE_RECIPIENT 必须为 age1 开头的公钥（当前前缀：'${BACKUP_AGE_RECIPIENT:0:8}'）" ;;
  esac
  case $BACKUP_AGE_RECIPIENT in
    *AGE-SECRET-KEY*) sm_fatal 2 "BACKUP_AGE_RECIPIENT 疑似 age 私钥：严禁私钥作加密公钥" ;;
  esac
  [[ $RETENTION_DAYS -ge 7 && $RETENTION_DAYS -le 14 ]] \
    || sm_fatal 2 "RETENTION_DAYS=$RETENTION_DAYS 越界（契约区间 7–14 天）"
  [[ -r $DB_PASSWORD_FILE ]] || sm_fatal 2 "备份账号密码文件不可读：$DB_PASSWORD_FILE"
  command -v docker >/dev/null 2>&1 || sm_fatal 2 "缺少依赖 docker"
  command -v age >/dev/null 2>&1 || sm_fatal 2 "缺少依赖 age"
  command -v python3 >/dev/null 2>&1 || sm_fatal 2 "缺少依赖 python3"
}

# ---------------------------------------------------------------------------
# 容器内快照一致性采集脚本（跟随 staging 挂载为 /work/inner.sh）
#   stdout 专属 pg_dump 明文字节流（宿主侧立即 age 加密）；一切日志走 stderr
# ---------------------------------------------------------------------------
write_inner_script() {
  cat > "$STAGING_DIR/inner.sh" <<'INNER'
#!/usr/bin/env bash
set -euo pipefail
export PGHOST="$DB_HOST" PGUSER="$DB_USER" PGDATABASE="$DB_NAME" PGPASSFILE=/work/pgpass
log() { printf '[backup-inner] %s\n' "$*" >&2; }

coproc PSQL { psql -X -q -A -t -v ON_ERROR_STOP=1; }
psql_send() { printf '%s\n' "$1" >&"${PSQL[1]}"; }
psql_read() { # psql_read <timeout-s>
  local line
  IFS= read -r -t "$1" -u "${PSQL[0]}" line || { log "快照会话读取超时/中断"; exit 1; }
  printf '%s' "$line"
}

psql_send "BEGIN TRANSACTION ISOLATION LEVEL REPEATABLE READ READ ONLY;"
psql_send "SELECT pg_export_snapshot();"
SNAP=$(psql_read 20)
[[ -n $SNAP ]] || { log "未取得导出快照 ID"; exit 1; }
log "exported snapshot: $SNAP"

psql_send "SELECT to_regclass('public.schema_migrations') IS NOT NULL;"
HAS_MIG=$(psql_read 20)
MAX_VERSION=0
if [[ $HAS_MIG == t ]]; then
  psql_send "SELECT coalesce(max(version), 0) FROM public.schema_migrations;"
  MAX_VERSION=$(psql_read 20)
fi
psql_send "SHOW server_version;"
PG_SERVER_VERSION=$(psql_read 20)

psql_send "SELECT count(*) FROM pg_tables WHERE schemaname = 'public';"
TABLE_COUNT=$(psql_read 20)
psql_send "SELECT format('%I.%I', schemaname, tablename) FROM pg_tables WHERE schemaname = 'public' ORDER BY tablename;"
TABLES=()
i=0
while [[ $i -lt $TABLE_COUNT ]]; do
  TABLES+=("$(psql_read 20)")
  i=$((i + 1))
done
log "snapshot-consistent tables: ${TABLE_COUNT}（schema_migrations_max_version=${MAX_VERSION}）"

# 逐表行数：短事务 SET TRANSACTION SNAPSHOT 复用导出快照（与 dump 完全一致）
: > /work/counts.tsv
for t in "${TABLES[@]}"; do
  n=$(psql -X -q -A -t -v ON_ERROR_STOP=1 </dev/null -c \
    "BEGIN TRANSACTION ISOLATION LEVEL REPEATABLE READ READ ONLY; SET TRANSACTION SNAPSHOT '$SNAP'; SELECT count(*) FROM $t; COMMIT;")
  printf '%s\t%s\n' "$t" "$n" >> /work/counts.tsv
done

# dump 必须在导出事务保持打开期间执行（快照 ID 仅在导出事务存活期内可被导入）
log "running pg_dump --format=custom --no-owner --no-acl --snapshot=$SNAP"
printf '%s\n%s\n' "MAX_VERSION=$MAX_VERSION" "PG_SERVER_VERSION=$PG_SERVER_VERSION" \
  > /work/meta-extra.env
# 注意：pg_dump 的 -f - 会落盘为名为 "-" 的文件；无 -f 时 custom 格式直接写 stdout
exec 1>&1
pg_dump --snapshot="$SNAP" --format=custom --no-owner --no-acl
log "dump streamed; releasing snapshot session"

# 释放快照会话（此后不再有连接依赖导出事务）
psql_send "COMMIT;"
kill "$PSQL_PID" 2>/dev/null || true
INNER
}

# ---------------------------------------------------------------------------
# 主流程
# ---------------------------------------------------------------------------
main() {
  validate_config

  local backup_id
  backup_id="student-app-$(date -u '+%Y%m%dT%H%M%SZ')"
  STAGING_DIR="$STAGING_ROOT/staging/$backup_id"
  mkdir -p "$STAGING_DIR" && chmod 0700 "$STAGING_DIR"

  # 客户端容器以宿主运维 uid 运行（--cap-drop ALL 下没有 CAP_DAC_OVERRIDE，
  # 容器 root 读不了宿主 0700/0600 文件）：同 uid 才能只读挂载 pgpass 与 inner.sh，
  # 密码仍不经 argv/环境变量外泄。

  # pgpass：密码仅经 root-only 文件只读挂载进容器（argv/ps/日志零泄漏）
  PGPASS_PATH="$STAGING_DIR/pgpass"
  { printf '*:*:%s:%s:' "${DB_NAME}" "${DB_USER}"; cat "${DB_PASSWORD_FILE}"; printf '\n'; } > "${PGPASS_PATH}"
  chmod 0600 "$PGPASS_PATH"

  write_inner_script

  sm_info "启动备份客户端容器（network=$DB_NETWORK image=$PG_IMAGE host=$DB_HOST/$DB_NAME user=${DB_USER}）"
  docker run -d --rm --name "$CLIENT_NAME" \
    --network "$DB_NETWORK" \
    --entrypoint /bin/bash \
    --user "$(id -u):$(id -g)" \
    -e HOME=/work \
    -v "$STAGING_DIR:/work" \
    --log-driver none \
    --cap-drop ALL \
    --security-opt no-new-privileges \
    "$PG_IMAGE" -c 'sleep 7200' >/dev/null \
    || fail_with_alert "备份客户端容器启动失败（image=$PG_IMAGE network=${DB_NETWORK}）"

  # 明文流的 SHA256 + 字节数在宿主侧旁路计算（完成后原子落盘，无竞态）
  local dump_age="$STAGING_DIR/$backup_id.dump.age"
  local hash_out="$STAGING_DIR/dump.sha256" hash_tmp="$STAGING_DIR/dump.sha256.$$"
  rm -f "$hash_out"
  sm_info "快照一致导出 + 流式 age 加密开始（${backup_id}）"
  # errexit 抢跑会让 PIPESTATUS 检查失效：显式关闭后统一分类失败
  set +e
  docker exec -i \
      -e DB_HOST="${DB_HOST}" -e DB_USER="${DB_USER}" -e DB_NAME="${DB_NAME}" \
      "${CLIENT_NAME}" bash /work/inner.sh \
    | tee >(
        python3 -c '
import sys, hashlib
h = hashlib.sha256()
n = 0
while True:
    b = sys.stdin.buffer.read(1 << 20)
    if not b:
        break
    h.update(b)
    n += len(b)
out = sys.argv[1]
with open(out, "w") as f:
    f.write(h.hexdigest() + "\n" + str(n) + "\n")
' "$hash_tmp"
        mv -f "$hash_tmp" "$hash_out" 2>/dev/null || true
      ) \
    | age -r "$BACKUP_AGE_RECIPIENT" -o "$dump_age"
  local pipe_status=("${PIPESTATUS[@]}")
  set -e
  [[ ${pipe_status[0]} == 0 ]] || fail_with_alert "快照导出/行数采集失败（详见 stderr 客户端日志）"
  [[ ${pipe_status[1]} == 0 ]] || fail_with_alert "age 旁路哈希采集管道失败（磁盘/写入异常）"
  [[ ${pipe_status[2]} == 0 ]] || fail_with_alert "age 加密流水线失败（recipient 配置异常）"

  # 等待旁路哈希落盘（原子 mv 信号；上限 30s）
  local waited=0
  while [[ ! -s $hash_out ]]; do
    sleep 0.2
    waited=$((waited + 1))
    [[ $waited -ge 150 ]] && break
  done
  [[ -s $hash_out ]] || fail_with_alert "明文哈希采集缺失（管道异常中断）"
  [[ -s $dump_age ]] || fail_with_alert "加密产物为空：$dump_age"

  # 空白库（首发布迁移前）public 表数为 0，counts.tsv 合法为空文件：
  # 判据是「采集确实完成」，不是「非空」。
  [[ -f $STAGING_DIR/counts.tsv ]] || fail_with_alert "行数采集文件缺失（快照会话异常）"

  local dump_sha_plain plain_bytes max_version pg_server_version enc_sha enc_size
  dump_sha_plain=$(sed -n 1p "$hash_out")
  plain_bytes=$(sed -n 2p "$hash_out")
  max_version=$(awk -F= '/^MAX_VERSION=/{print $2}' "$STAGING_DIR/meta-extra.env")
  pg_server_version=$(awk -F= '/^PG_SERVER_VERSION=/{print $2}' "$STAGING_DIR/meta-extra.env")
  [[ -n $dump_sha_plain && -n $plain_bytes && -n $max_version && -n $pg_server_version ]] \
    || fail_with_alert "元数据采集不完整（sha/bytes/max_version/pg_version）"

  # —— 元数据 JSON（确定性键序）→ age 加密 → .meta.age ——
  local meta_json="$STAGING_DIR/$backup_id.meta.json" meta_age="$STAGING_DIR/$backup_id.meta.age"
  python3 - "$meta_json" "$backup_id" "$DB_NAME" "$(sm_iso_now)" \
       "$max_version" "$pg_server_version" "$dump_sha_plain" "$plain_bytes" \
       "$STAGING_DIR/counts.tsv" <<'PYEOF'
import json, sys
(out, backup_id, database, completed_at, maxver, pgver, dump_sha, plain_bytes, counts_path) = sys.argv[1:10]
rows = {}
with open(counts_path) as f:
    for line in f:
        line = line.rstrip("\n")
        if not line:
            continue
        name, _, n = line.rpartition("\t")
        if name:
            rows[name] = int(n)
meta = {
    "backup_id": backup_id,
    "completed_at": completed_at,
    "database": database,
    "format": "pg_dump --format=custom --no-owner --no-acl",
    "schema_migrations_max_version": int(maxver),
    "pg_server_version": pgver,
    "dump_sha256": dump_sha,
    "dump_size_bytes": int(plain_bytes),
    "rows": rows,
}
with open(out, "w") as f:
    json.dump(meta, f, ensure_ascii=False, indent=2, sort_keys=True)
    f.write("\n")
PYEOF
  sm_age_encrypt_file "$BACKUP_AGE_RECIPIENT" "$meta_json" "$meta_age"
  rm -f "$meta_json"

  enc_sha=$(openssl dgst -sha256 "$dump_age" 2>/dev/null | awk '{print $NF}')
  [[ -n $enc_sha ]] || enc_sha=$(shasum -a 256 "$dump_age" 2>/dev/null | awk '{print $1}')
  [[ $enc_sha =~ ^[0-9a-fA-F]{64}$ ]] || fail_with_alert "加密产物哈希计算失败"
  enc_size=$(wc -c < "$dump_age" | tr -d ' ')

  # —— 校验非空后上传异地 ——
  sm_info "上传异地产物（retention=${RETENTION_DAYS}d）：$BACKUP_REMOTE/$backup_id.{dump,meta}.age"
  sm_remote_put "$BACKUP_REMOTE" "$dump_age" "$backup_id.dump.age" \
    || fail_with_alert "上传 dump.age 失败（remote=${BACKUP_REMOTE}）"
  sm_remote_put "$BACKUP_REMOTE" "$meta_age" "$backup_id.meta.age" \
    || fail_with_alert "上传 meta.age 失败（remote=${BACKUP_REMOTE}）"

  # —— last-backup.json：成功后原子更新（Deployer expand 门禁读取）——
  sm_atomic_write "$LAST_BACKUP_JSON" <<JSON
{
  "backup_id": "$backup_id",
  "completed_at": "$(sm_iso_now)",
  "sha256": "$enc_sha",
  "size_bytes": $enc_size,
  "dump_sha256": "$dump_sha_plain",
  "dump_size_bytes": $plain_bytes,
  "remote_object": "$BACKUP_REMOTE/$backup_id.dump.age",
  "remote_meta_object": "$BACKUP_REMOTE/$backup_id.meta.age",
  "local_object": "$BACKUP_LAST_DIR/$backup_id.dump.age",
  "migrations_max_version": $max_version
}
JSON
  chmod 0640 "$LAST_BACKUP_JSON" 2>/dev/null || true

  # —— 本地保留最新一对（快速应急恢复），清理旧对 ——
  mkdir -p "$BACKUP_LAST_DIR"
  local f
  for f in "$BACKUP_LAST_DIR"/student-app-*.dump.age "$BACKUP_LAST_DIR"/student-app-*.meta.age; do
    [[ -f $f ]] || continue
    case $f in
      "$BACKUP_LAST_DIR/$backup_id.dump.age"|"$BACKUP_LAST_DIR/$backup_id.meta.age") ;;
      *) rm -f "$f" ;;
    esac
  done
  mv -f "$dump_age" "$BACKUP_LAST_DIR/$backup_id.dump.age"
  mv -f "$meta_age" "$BACKUP_LAST_DIR/$backup_id.meta.age"

  # —— 异地保留窗口清理（契约 7–14 天；失败仅告警不影响本周期备份有效性）——
  sm_remote_prune "$BACKUP_REMOTE" "student-app-" "$RETENTION_DAYS" \
    || sm_warn "异地保留清理未完成（下轮备份将重试）"

  docker rm -fv "$CLIENT_NAME" >/dev/null 2>&1 || true
  rm -rf "$STAGING_DIR" "$PGPASS_PATH"
  PGPASS_PATH=
  STAGING_DIR=
  sm_info "备份完成：${backup_id}（enc_sha256=${enc_sha:0:16}… plain_bytes=$plain_bytes migrations_max_version=${max_version}）"
}

main
