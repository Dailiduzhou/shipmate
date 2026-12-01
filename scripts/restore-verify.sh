#!/usr/bin/env bash
#
# restore-verify.sh — 空白实例加密备份恢复验证（实测 RPO/RTO 计时 JSON）
#
# 用法（在隔离的空白测试实例执行；不是生产主机）
#   AGE_IDENTITY_FILE=/secure/backup.key \
#   RESTORE_BACKUP_PATH=/secure/student-20261125T033012Z.dump.age \
#   RESTORE_APP_IMAGE=ghcr.io/shipmate-demo/student-app@sha256:... \
#   RESTORE_APP_CONFIG=/path/to/app.yaml \
#   bash scripts/restore-verify.sh [--skip-app-smoke] [--output /tmp/restore.json]
#
# 流程
#   1. 拉取/定位最新 .dump.age，用受控 age 私钥解密；
#   2. 在全新一次性 PostgreSQL 16 容器（独立 Docker 网络、tmpfs 数据、无公网端口）
#      上 pg_restore 全量导入；
#   3. 校验 schema_migrations 最高版本与业务表行数完整性（支持期望值比对）；
#   4. 以非 root 只读应用容器拉起并通过 /livez、/readyz、/version 与
#      POST /internal/smoke 读写 Smoke（--skip-app-smoke 可显式跳过）；
#   5. 输出实测 RPO 与 RTO 计时 JSON（验收红线：RPO <= 24h，RTO <= 60min）。
#
# 退出码
#   0    恢复验证通过且满足 RPO/RTO 红线
#   1    恢复或验证失败（含 RTO/RPO 超红线）
#   2    输入/环境配置缺失（私钥、备份文件、镜像或 --skip-app-smoke 未声明）
#   64   用法错误
#
# 环境变量
#   AGE_IDENTITY_FILE       必填：age 恢复私钥文件（admin 受控，0400）
#   RESTORE_BACKUP_PATH     备份文件路径（或提供 RESTORE_DOWNLOAD_CMD）
#   RESTORE_DOWNLOAD_CMD    从对象存储拉取备份的命令模板，%s 为目标路径
#   RESTORE_APP_IMAGE       只读应用容器镜像（含 @sha256:digest；未提供且未
#                           --skip-app-smoke 时硬性报错）
#   RESTORE_APP_CONFIG      应用配置 yaml（bind 只读挂载到 /run/config/app.yaml）
#   STUDENT_DB_NAME         数据库名（默认 student_app，与 bootstrap.sh 一致）
#   STUDENT_PG_IMAGE        PostgreSQL 镜像（默认 postgres:16）
#   RESTORE_EXPECTED_SHA256 备份期望 SHA256（可选）
#   RESTORE_EXPECTED_MAX_VERSION  期望 schema_migrations 最高版本（可选）
#   RESTORE_EXPECTED_ROWS   期望行数，如 "tasks=42,smoke_probes=0"（可选）
#   BACKUP_TAKEN_AT         备份时刻 RFC3339（默认从文件名 student-<UTC>.dump.age 解析）
#
set -euo pipefail

DB_NAME="${STUDENT_DB_NAME:-student_app}"
PG_IMAGE="${STUDENT_PG_IMAGE:-postgres:16}"
IDENTITY_FILE="${AGE_IDENTITY_FILE:-}"
SECRETS_DIR="${SECRETS_DIR:-/etc/student-app/secrets}"
BACKUP_PATH="${RESTORE_BACKUP_PATH:-}"
DOWNLOAD_CMD="${RESTORE_DOWNLOAD_CMD:-}"
APP_IMAGE="${RESTORE_APP_IMAGE:-}"
APP_CONFIG="${RESTORE_APP_CONFIG:-}"
EXPECTED_SHA256="${RESTORE_EXPECTED_SHA256:-}"
EXPECTED_MAX_VERSION="${RESTORE_EXPECTED_MAX_VERSION:-}"
EXPECTED_ROWS="${RESTORE_EXPECTED_ROWS:-}"
BACKUP_TAKEN_AT="${BACKUP_TAKEN_AT:-}"
SHA256_CMD="${SHA256_CMD:-sha256sum}"

SKIP_APP_SMOKE=0
OUTPUT_FILE=""
DR_ID=""
NET_NAME=""
PG_NAME=""
APP_NAME=""
WORK_DIR=""

log()  { printf '[ok]   %s\n' "$*"; }
err()  { printf '[FAIL] %s\n' "$*" >&2; }
usage() { sed -n '2,/^#$/p' "$0" | sed 's/^# \{0,1\}//'; }

gen_hex() { od -An -N"${1:-32}" -tx1 /dev/urandom | tr -d ' \n'; }

die2() { err "restore-verify: $*"; exit 2; }

cleanup() {
  local rc="$?"
  [ -n "$APP_NAME" ] && docker rm -f "$APP_NAME" >/dev/null 2>&1 || true
  [ -n "$PG_NAME" ] && docker rm -f "$PG_NAME" >/dev/null 2>&1 || true
  [ -n "$NET_NAME" ] && docker network rm "$NET_NAME" >/dev/null 2>&1 || true
  if [ -n "$WORK_DIR" ] && [ -d "$WORK_DIR" ]; then
    if command -v shred >/dev/null 2>&1; then
      shred -u "$WORK_DIR/restore.dump" 2>/dev/null || true
    fi
    rm -rf "$WORK_DIR" 2>/dev/null || true
  fi
  exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

psql_local() {  # psql_local <container> <sql> —— 容器内本地接口执行（不用 -i，避免吞 while 循环的 stdin）
  docker exec "$1" psql -v ON_ERROR_STOP=1 -U postgres -d "$DB_NAME" -tAc "$2" 2>/dev/null
}

wait_until() {  # wait_until <tries> <cmd...> —— 轮询至成功，返回 1 表示超时
  local tries="$1"; shift
  local i=0
  until "$@" >/dev/null 2>&1; do
    i=$((i + 1))
    [ "$i" -lt "$tries" ] || return 1
    sleep 2
  done
  return 0
}

iso_to_epoch() {  # "YYYY-MM-DDTHH:MM:SSZ" -> epoch；GNU date 失败时用纯 awk days-from-civil 兑底
  local s="$1" out
  out="$(date -u -d "$s" +%s 2>/dev/null || true)"
  if [ -n "$out" ] && [ "$out" -eq "$out" ] 2>/dev/null; then
    printf '%s' "$out"
    return 0
  fi
  printf '%s' "$s" | awk '
    function epoch_of(y, mo, d, h, mi, sc,    era, yoe, doy, doe) {
      y -= (mo <= 2)
      era = int((y >= 0 ? y : y - 399) / 400)
      yoe = y - era * 400
      doy = int((153 * (mo + (mo > 2 ? -3 : 9)) + 2) / 5) + d - 1
      doe = yoe * 365 + int(yoe / 4) - int(yoe / 100) + doy
      return (era * 146097 + doe - 719468) * 86400 + h * 3600 + mi * 60 + sc
    }
    {
      if ($0 ~ /^[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9][T ][0-9][0-9]:[0-9][0-9]:[0-9][0-9]/) {
        print epoch_of(substr($0, 1, 4) + 0, substr($0, 6, 2) + 0, substr($0, 9, 2) + 0,
                       substr($0, 12, 2) + 0, substr($0, 15, 2) + 0, substr($0, 18, 2) + 0)
      } else { exit 1 }
    }'
}
main() {
  local arg start_ts now_ts decrypt_s restore_s smoke_s=0 rto_s
  local epw sum size parsed_version max_version tables_json fail_reason=""
  local app_smoke_state="pass" rpo_s="" rpo_reported="null"

  while [ "$#" -gt 0 ]; do
    case "$1" in
      --skip-app-smoke) SKIP_APP_SMOKE=1; shift ;;
      --output)
        [ "$#" -ge 2 ] || { err "--output 需要路径参数"; exit 64; }
        OUTPUT_FILE="$2"
        shift 2
        ;;
      --output=*) OUTPUT_FILE="${1#--output=}"; shift ;;
      -h|--help) usage; exit 0 ;;
      *) err "未知参数：$1"; usage >&2; exit 64 ;;
    esac
  done

  [ "$(id -u)" -eq 0 ] || die2 "需要 root 运行（创建容器、网络与临时目录）"

  command -v docker >/dev/null 2>&1 || die2 "缺少 docker"
  command -v age >/dev/null 2>&1 || die2 "缺少 age（bootstrap.sh 已包含安装）"
  command -v curl >/dev/null 2>&1 || die2 "缺少 curl（应用容器不内置 curl，宿主探测需要）"
  [ -n "$IDENTITY_FILE" ] && [ -f "$IDENTITY_FILE" ] || die2 "AGE_IDENTITY_FILE 未设置或文件不存在"
  [ -n "$APP_IMAGE" ] || { [ "$SKIP_APP_SMOKE" -eq 1 ] || die2 "RESTORE_APP_IMAGE 未提供：要么提供应用镜像跑读写 Smoke，要么显式 --skip-app-smoke"; }
  if [ "$SKIP_APP_SMOKE" -eq 0 ]; then
    [ -n "$APP_CONFIG" ] && [ -f "$APP_CONFIG" ] || die2 "RESTORE_APP_CONFIG 未提供或不存在（应用容器需要只读挂载 /run/config/app.yaml）"
  fi

  WORK_DIR="$(mktemp -d /tmp/student-dr.XXXXXX)"
  chmod 0700 "$WORK_DIR"

  # --- 定位备份文件 -------------------------------------------------------------
  if [ -z "$BACKUP_PATH" ]; then
    if [ -z "$DOWNLOAD_CMD" ]; then
      die2 "RESTORE_BACKUP_PATH 或 RESTORE_DOWNLOAD_CMD 必须提供其一"
    fi
    case "$DOWNLOAD_CMD" in
      *%s*) : ;;
      *) die2 "RESTORE_DOWNLOAD_CMD 必须包含 %s 占位（目标路径）" ;;
    esac
    BACKUP_PATH="${WORK_DIR}/downloaded.dump.age"
    local qpath
    qpath="$(printf '%q' "$BACKUP_PATH")"
    if ! timeout 900 sh -c "${DOWNLOAD_CMD//%s/$qpath}"; then
      die2 "从对象存储拉取备份失败"
    fi
    log "已拉取异地备份：${BACKUP_PATH}"
  fi
  [ -s "$BACKUP_PATH" ] || die2 "备份文件不存在或为空：${BACKUP_PATH}"

  DR_ID="student-dr-$(date -u +%Y%m%dT%H%M%SZ)"
  NET_NAME="${DR_ID}-net"
  PG_NAME="${DR_ID}-pg"
  APP_NAME="${DR_ID}-app"

  start_ts="$(date +%s)"

  # --- 隔离空白 PostgreSQL 16 ----------------------------------------------------
  docker network create "$NET_NAME" >/dev/null
  epw="$(gen_hex 32)"
  docker run -d --name "$PG_NAME" \
    --network "$NET_NAME" \
    --restart no \
    --tmpfs /var/lib/postgresql/data:rw,size=1024m \
    -e POSTGRES_PASSWORD="$epw" \
    "$PG_IMAGE" >/dev/null
  log "一次性备份容器已启动：${PG_NAME}（tmpfs 数据、独立网络、无任何端口发布）"

  if ! wait_until 60 docker exec "$PG_NAME" pg_isready -U postgres; then
    err "空白 PostgreSQL 60 次轮询内未就绪"; exit 1
  fi

  # --- 解密并校验 SHA256 ---------------------------------------------------------
  local t0 t1
  t0="$(date +%s)"
  if ! age --decrypt --identity "$IDENTITY_FILE" -o "$WORK_DIR/restore.dump" "$BACKUP_PATH"; then
    err "age 解密失败（私钥与备份不匹配，或备份文件损坏）"; exit 1
  fi
  t1="$(date +%s)"
  decrypt_s=$(( t1 - t0 ))
  [ -s "$WORK_DIR/restore.dump" ] || { err "解密产物为空"; exit 1; }
  sum="$("$SHA256_CMD" "$WORK_DIR/restore.dump" | awk '{print $1}')"
  size="$(stat -c '%s' "$WORK_DIR/restore.dump" 2>/dev/null || stat -f '%z' "$WORK_DIR/restore.dump")"
  log "解密完成（${size} 字节，sha256=${sum}，耗时 ${decrypt_s}s）"
  if [ -n "$EXPECTED_SHA256" ]; then
    [ "$EXPECTED_SHA256" = "$sum" ] || { err "SHA256 不匹配：期望 ${EXPECTED_SHA256}，实际 ${sum}"; exit 1; }
    log "SHA256 与期望值一致"
  fi

  # --- 恢复进全新实例 -------------------------------------------------------------
  docker cp "$WORK_DIR/restore.dump" "${PG_NAME}:/tmp/restore.dump"
  docker exec "$PG_NAME" createdb -U postgres "$DB_NAME" >/dev/null

  # 三权分立账号是集群级对象，不在单库 dump 内；空白实例恢复必须先按宿主
  # secrets 建角色，否则应用以 app_rw/app_migrator 连接会报 "role does not exist"。
  # 口令可能含 $ ` \ 等字符：SQL 用占位符 + sed 单引号转义注入，避免 shell 二次展开。
  if [[ -s $SECRETS_DIR/db_app_password && -s $SECRETS_DIR/db_migrator_password \
        && -s $SECRETS_DIR/db_backup_password ]]; then
    sql_escape() { printf '%s' "$1" | sed "s/'/''/g"; }
    cat > "$WORK_DIR/roles.sql" <<'SQL'
DO $do$ BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'app_rw') THEN
    CREATE ROLE app_rw LOGIN PASSWORD '__RW_PW__';
  ELSE ALTER ROLE app_rw LOGIN PASSWORD '__RW_PW__'; END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'app_migrator') THEN
    CREATE ROLE app_migrator LOGIN PASSWORD '__MIG_PW__';
  ELSE ALTER ROLE app_migrator LOGIN PASSWORD '__MIG_PW__'; END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'app_backup') THEN
    CREATE ROLE app_backup LOGIN PASSWORD '__BAK_PW__';
  ELSE ALTER ROLE app_backup LOGIN PASSWORD '__BAK_PW__'; END IF;
END $do$;
GRANT pg_read_all_data TO app_backup;
SQL
    sed -i "s|__RW_PW__|$(sql_escape "$(cat "$SECRETS_DIR/db_app_password")")|g; \
            s|__MIG_PW__|$(sql_escape "$(cat "$SECRETS_DIR/db_migrator_password")")|g; \
            s|__BAK_PW__|$(sql_escape "$(cat "$SECRETS_DIR/db_backup_password")")|g" "$WORK_DIR/roles.sql"
    if ! docker exec -i "$PG_NAME" psql -U postgres -d postgres -X -v ON_ERROR_STOP=1 \
          < "$WORK_DIR/roles.sql" >/dev/null 2>&1; then
      err "恢复实例创建三权账号失败"
      exit 1
    fi
    log "三权账号已按 secrets 在恢复实例创建（app_rw / app_migrator / app_backup）"
  else
    err "跳过三权账号创建：secrets 不完整，应用 Smoke 可能因 role 缺失失败"
  fi

  # 三权分立账号是集群级对象，不在单库 dump 内；空白实例恢复必须先按宿主
  # secrets 建角色，否则 pg_restore 后的应用以 app_rw/app_migrator 连接会
  # 报 "role does not exist"。口令来源与 bootstrap.sh 一致（secrets 目录）。
  if [[ -s $SECRETS_DIR/db_app_password && -s $SECRETS_DIR/db_migrator_password \
        && -s $SECRETS_DIR/db_backup_password ]] && command -v sha256sum >/dev/null 2>&1; then
    rw_pw=$(cat "$SECRETS_DIR/db_app_password")
    mig_pw=$(cat "$SECRETS_DIR/db_migrator_password")
    bak_pw=$(cat "$SECRETS_DIR/db_backup_password")
    docker exec -i "$PG_NAME" psql -U postgres -d postgres -X -v ON_ERROR_STOP=1 >/dev/null <<SQL || { err "恢复实例创建三权账号失败"; fail_json "role-bootstrap"; exit 1; }
DO \$do\$ BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'app_rw') THEN
    CREATE ROLE app_rw LOGIN PASSWORD '${rw_pw//\'/\'\'}';
  ELSE ALTER ROLE app_rw LOGIN PASSWORD '${rw_pw//\'/\'\'}'; END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'app_migrator') THEN
    CREATE ROLE app_migrator LOGIN PASSWORD '${mig_pw//\'/\'\'}';
  ELSE ALTER ROLE app_migrator LOGIN PASSWORD '${mig_pw//\'/\'\'}'; END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'app_backup') THEN
    CREATE ROLE app_backup LOGIN PASSWORD '${bak_pw//\'/\'\'}';
  ELSE ALTER ROLE app_backup LOGIN PASSWORD '${bak_pw//\'/\'\'}'; END IF;
END \$do\$;
GRANT pg_read_all_data TO app_backup;
SQL
    log "三权账号已按 secrets 在恢复实例创建（app_rw / app_migrator / app_backup）"
  else
    err "跳过三权账号创建：secrets 不完整，应用 Smoke 可能因 role 缺失失败"
  fi
  t0="$(date +%s)"
  if ! docker exec "$PG_NAME" pg_restore -U postgres \
        --dbname "$DB_NAME" --no-owner --no-acl --exit-on-error \
        /tmp/restore.dump > "$WORK_DIR/restore.log" 2>&1; then
    err "pg_restore 失败（--exit-on-error，详见 ${WORK_DIR}/restore.log）"
    cat "$WORK_DIR/restore.log" >&2 || true
    exit 1
  fi
  t1="$(date +%s)"
  restore_s=$(( t1 - t0 ))
  log "pg_restore 全量导入完成（耗时 ${restore_s}s）"

  # --- 数据完整性校验：schema_migrations 最高版本与表行数 ---------------------------
  max_version="$(psql_local "$PG_NAME" \
    "SELECT COALESCE(MAX(version), -1) FROM public.schema_migrations")" \
    || { err "schema_migrations 表不存在或不可读：恢复结果不完整"; exit 1; }
  [ -n "$max_version" ] || max_version=-1
  log "schema_migrations 最高版本：${max_version}"
  if [ -n "$EXPECTED_MAX_VERSION" ]; then
    [ "$EXPECTED_MAX_VERSION" = "$max_version" ] \
      || { err "schema_migrations 最高版本不符：期望 ${EXPECTED_MAX_VERSION}，实际 ${max_version}"; exit 1; }
  fi

  tables_json="{"
  local tname tcount sep="" t idx
  local tables=()
  local pair tname_w want found tcount_w OLDIFS
  while read -r tname; do
    [ -n "$tname" ] || continue
    tables[${#tables[@]}]="$tname"
    tcount="$(psql_local "$PG_NAME" "SELECT COUNT(*) FROM public.\"${tname}\"")" \
      || { err "表 ${tname} 行数统计失败"; exit 1; }
    tables_json="${tables_json}${sep}\"${tname}\":${tcount}"
    sep=","
  done < <(docker exec "$PG_NAME" psql -U postgres -d "$DB_NAME" -tAc \
    "SELECT table_name FROM information_schema.tables WHERE table_schema = 'public' AND table_type = 'BASE TABLE' ORDER BY 1" 2>/dev/null)
  tables_json="${tables_json}}"

  # 期望行数比对：期望的表必须存在且行数一致（缺失即失败，杜绝假绿）
  if [ -n "$EXPECTED_ROWS" ]; then
    OLDIFS="$IFS"
    IFS=","
    for pair in $EXPECTED_ROWS; do
      case "$pair" in
        *=*) tname_w="${pair%%=*}"; want="${pair#*=}" ;;
        *) err "RESTORE_EXPECTED_ROWS 格式非法：$pair（应为 表名=行数）"; exit 64 ;;
      esac
      [ -n "$tname_w" ] && [ -n "$want" ] || { err "RESTORE_EXPECTED_ROWS 格式非法：$pair"; exit 64; }
      case "$want" in ''|*[!0-9]*) err "期望行数非法：$want"; exit 64 ;; esac
      found=0
      for t in "${tables[@]}"; do if [ "$t" = "$tname_w" ]; then found=1; break; fi; done
      [ "$found" -eq 1 ] || { err "期望表 ${tname_w} 在恢复库中不存在（数据丢失）"; exit 1; }
      tcount_w="$(psql_local "$PG_NAME" "SELECT COUNT(*) FROM public.\"${tname_w}\"")" \
        || { err "表 ${tname_w} 行数统计失败"; exit 1; }
      [ "$tcount_w" = "$want" ] \
        || { err "表 ${tname_w} 行数不符：期望 ${want}，实际 ${tcount_w}"; exit 1; }
    done
    IFS="$OLDIFS"
  fi

  # --- 应用容器读写 Smoke ----------------------------------------------------------
  if [ "$SKIP_APP_SMOKE" -eq 1 ]; then
    log "--skip-app-smoke：跳过应用容器验证（仅完成数据层恢复校验）"
    app_smoke_state="skipped"
  else
    local app_pw smoke_url probe_code version_line hostport app_cfg
    # The restored PostgreSQL lives on a one-off Docker network and is only
    # resolvable by its container name. Render a private copy of the operator
    # config pointing `db.host` at that container; never mutate the original.
    app_cfg="${WORK_DIR}/app.yaml"
    sed -E "s|^([[:space:]]*host:[[:space:]]*).*|\1${PG_NAME}|" "$APP_CONFIG" > "$app_cfg"
    chmod 0444 "$app_cfg"
    log "应用配置 db.host 已指向一次性恢复实例：${PG_NAME}"
    app_pw="$(gen_hex 16)"
    docker exec "$PG_NAME" psql -U postgres -d "$DB_NAME" -c \
      "ALTER ROLE app_rw LOGIN PASSWORD '${app_pw}'" >/dev/null \
      || docker exec "$PG_NAME" psql -U postgres -d "$DB_NAME" -c \
        "CREATE ROLE app_rw LOGIN PASSWORD '${app_pw}'" >/dev/null
    docker exec -i "$PG_NAME" psql -v ON_ERROR_STOP=1 -U postgres -d "$DB_NAME" >/dev/null <<SQL
GRANT USAGE ON SCHEMA public TO app_rw;
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO app_rw;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO app_rw;
SQL
    printf '%s' "$app_pw" > "$WORK_DIR/db_app_password"
    chown 10001:10001 "$WORK_DIR/db_app_password"
    chmod 0400 "$WORK_DIR/db_app_password"

    t0="$(date +%s)"
    docker run -d --name "$APP_NAME" \
      --network "$NET_NAME" \
      --user "10001:10001" \
      --read-only \
      --cap-drop ALL \
      --security-opt no-new-privileges:true \
      --init \
      --tmpfs /tmp:rw,size=64m,mode=1777,noexec,nosuid,nodev \
      -e APP_CONFIG_FILE=/run/config/app.yaml \
      -e DB_PASSWORD_FILE=/run/secrets/db_app_password \
      -v "${app_cfg}:/run/config/app.yaml:ro" \
      -v "${WORK_DIR}/db_app_password:/run/secrets/db_app_password:ro" \
      -p 127.0.0.1:0:8080 \
      "$APP_IMAGE" >/dev/null
    log "只读应用容器已启动：${APP_NAME}"

    hostport="$(docker port "$APP_NAME" 8080 2>/dev/null | awk -F: '/127.0.0.1/{print $NF}' | head -1)" || true
    [ -n "$hostport" ] || { err "应用容器未映射宿主回环端口"; exit 1; }
    smoke_url="http://127.0.0.1:${hostport}"

    if ! wait_until 90 curl -fsS "${smoke_url}/readyz"; then
      err "应用容器 /readyz 90 次轮询内未就绪（恢复的数据库连接或应用启动异常）"
      docker logs "$APP_NAME" >&2 2>/dev/null || true
      exit 1
    fi
    curl -fsS "${smoke_url}/livez" >/dev/null || { err "/livez 失败"; exit 1; }
    version_line="$(curl -fsS "${smoke_url}/version" || true)"
    probe_code="$(curl -s -o "$WORK_DIR/smoke.out" -w '%{http_code}' -X POST "${smoke_url}/internal/smoke")"
    case "$probe_code" in
      200|201|204) : ;;
      *) err "POST /internal/smoke 失败（HTTP ${probe_code}）：恢复库读写闭环未通过"; exit 1 ;;
    esac
    t1="$(date +%s)"
    smoke_s=$(( t1 - t0 ))
    log "应用 Smoke 通过：/livez、/readyz、/version、/internal/smoke（HTTP ${probe_code}）均正常"
    log "/version 返回：${version_line:-（空）}"
  fi

  # --- RPO / RTO 实测 ---------------------------------------------------------------
  now_ts="$(date +%s)"
  rto_s=$(( now_ts - start_ts ))
  if [ -n "$BACKUP_TAKEN_AT" ]; then
    parsed_version="$(iso_to_epoch "$(printf '%s' "$BACKUP_TAKEN_AT" \
      | sed -E 's/^([0-9]{4}-[0-9]{2}-[0-9]{2})T([0-9]{2}:[0-9]{2}:[0-9]{2}).*$/\1T\2Z/')" || true)"
  else
    parsed_version=""
    local base stamp human
    base="$(basename -- "$BACKUP_PATH")"
    case "$base" in
      student-[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]T[0-9][0-9][0-9][0-9][0-9][0-9]Z.dump.age|student-app-[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]T[0-9][0-9][0-9][0-9][0-9][0-9]Z.dump.age)
        stamp="$(printf '%s' "$base" | sed -E 's/^student-(app-)?([0-9]{8}T[0-9]{6}Z)\.dump\.age$/\2/')"
        human="$(printf '%s' "$stamp" | sed -E 's/^([0-9]{4})([0-9]{2})([0-9]{2})T([0-9]{2})([0-9]{2})([0-9]{2})Z$/\1-\2-\3T\4:\5:\6Z/')"
        parsed_version="$(iso_to_epoch "$human" || true)"
        ;;
    esac
  fi
  if [ -n "${parsed_version:-}" ]; then
    rpo_s=$(( now_ts - parsed_version ))
    rpo_reported="$rpo_s"
  fi

  # --- 判定与输出 ---------------------------------------------------------------------
  local pass=true
  [ "$rto_s" -le 3600 ] || { pass=false; fail_reason="RTO ${rto_s}s > 3600s"; }
  if [ "$rpo_reported" != "null" ]; then
    [ "$rpo_s" -le 86400 ] || { pass=false; fail_reason="RPO ${rpo_s}s > 86400s"; }
  fi

  local json
  json=$(cat <<EOF
{
  "restore_id": "${DR_ID}",
  "restore_started_at_epoch": ${start_ts},
  "database": "${DB_NAME}",
  "backup_path": "${BACKUP_PATH}",
  "backup_sha256": "${sum}",
  "backup_size_bytes": ${size},
  "schema_migrations_max_version": ${max_version},
  "table_rows": ${tables_json},
  "app_smoke": "${app_smoke_state}",
  "t_decrypt_seconds": ${decrypt_s},
  "t_restore_seconds": ${restore_s},
  "t_smoke_seconds": ${smoke_s},
  "rto_seconds": ${rto_s},
  "rto_budget_seconds": 3600,
  "rpo_seconds": ${rpo_reported},
  "rpo_budget_seconds": 86400,
  "pass": ${pass},
  "fail_reason": "${fail_reason}"
}
EOF
)
  printf '%s\n' "$json"
  if [ -n "$OUTPUT_FILE" ]; then
    printf '%s\n' "$json" > "$OUTPUT_FILE"
    log "计时 JSON 已写入 ${OUTPUT_FILE}"
  fi

  if [ "$pass" = "true" ]; then
    log "恢复验证通过：RTO ${rto_s}s <= 3600s$([ "$rpo_reported" != "null" ] && printf '，RPO %ss <= 86400s' "$rpo_s" || printf '，RPO 未测（备份文件名无时间戳）')"
    exit 0
  fi
  err "恢复验证不达标：${fail_reason}"
  exit 1
}

main "$@"
