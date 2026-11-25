#!/usr/bin/env bash
# common.sh — student-app 主机运维脚本共享库（bash 3.2+ 兼容，Ubuntu/macOS 双栈可测）。
#
# 消费者：scripts/bootstrap.sh、scripts/backup-db.sh、scripts/restore-verify.sh。
# 职责边界：
#   * 统一日志约定：人读日志一律走 stderr（前缀 INFO/WARN/ERROR/STEP），
#     stdout 仅输出机器可读产物（JSON、--dry-run 计划文本）；
#   * 原子写：临时文件 + （尽力）fsync + rename，供 last-backup.json 等落盘点复用；
#   * SQL 字面量转义：秘密只经文件与 stdin 流转，绝不进入 argv 或日志；
#   * 异地对象存储抽象：BACKUP_REMOTE 既可为 rclone remote（"name:path"），
#     也可为本地绝对路径（DR 演练/验收环境），行为显式且一致；
#   * 独立告警：cmd/notifier 缺位时将告警载荷落盘至 alerts-undelivered/（绝不静默丢失）。
#
# 退出码约定（三脚本一致，对齐 migration-lint.py）：
#   0 合规/成功；1 验证失败或验收红线未达标；2 用法/环境/配置错误。

SM_LIB_COMMON=1

# ---------------------------------------------------------------------------
# 日志
# ---------------------------------------------------------------------------

sm_log() { printf '%s %s\n' "$(date -u '+%Y-%m-%dT%H:%M:%SZ')" "$*" >&2; }
sm_info() { sm_log "INFO  $*"; }
sm_warn() { sm_log "WARN  $*"; }
sm_err() { sm_log "ERROR $*"; }
sm_fatal() { # sm_fatal <exit_code> <message>...
  local code=$1; shift
  sm_err "$*"
  exit "$code"
}
sm_step() { sm_log "STEP  $*"; }

sm_iso_now() { date -u '+%Y-%m-%dT%H:%M:%SZ'; }
sm_epoch_now() { date -u '+%s'; }

# ---------------------------------------------------------------------------
# 环境与校验辅助
# ---------------------------------------------------------------------------

sm_load_env() { # sm_load_env <file>：解析 KEY=VALUE（# 注释；不支持引号展开），注入环境
  # 优先级：已导出的环境变量 > 文件值（文件仅填充缺失键）
  local f=$1
  [[ -r "$f" ]] || return 0
  local key val line existing
  while IFS= read -r line || [[ -n "$line" ]]; do
    line=${line%$'\r'}
    [[ -z "$line" || "$line" == \#* ]] && continue
    [[ "$line" != *=* ]] && { sm_err "配置行缺少 '=': $f: $line"; return 2; }
    key=${line%%=*}; val=${line#*=}
    key=${key%"${key##*[![:space:]]}"}
    case "$key" in
      ''|*[!A-Za-z0-9_]*) sm_err "配置键非法: '$key'"; return 2 ;;
    esac
    existing=$(eval "printf '%s' \"\${$key+SET}\"" 2>/dev/null || true)
    [[ $existing == SET ]] && continue          # 已导出的环境变量优先
    export "$key=$val"
  done < "$f"
}

sm_require_cmd() { # sm_require_cmd <bin> <purpose>
  command -v "$1" >/dev/null 2>&1 || sm_fatal 2 "缺少依赖 '$1'（$2）"
}

sm_rand_secret() { # 32 字节密码学随机 → base64 一行（无换行）
  head -c 32 /dev/urandom | base64 | tr -d '\n'
}

# ---------------------------------------------------------------------------
# 原子写（临时文件 + rename；GNU coreutils 下附带针对目标文件的 fsync）
# ---------------------------------------------------------------------------

sm_atomic_write() { # sm_atomic_write <file>：stdin 内容原子写入，权限 0640
  local file=$1 dir tmp
  dir=$(dirname "$file")
  mkdir -p "$dir" || return 1
  tmp="$dir/.${file##*/}.tmp.$$"
  cat > "$tmp" || { rm -f "$tmp"; return 1; }
  chmod 0640 "$tmp"
  sync "$tmp" 2>/dev/null || true   # GNU: 仅 fsync 该文件；BSD: 全局 sync 兜底
  mv -f "$tmp" "$file" || { rm -f "$tmp"; return 1; }
}

# ---------------------------------------------------------------------------
# SQL 字面量转义（PostgreSQL standard_conforming_strings：仅单引号双重化）
# ---------------------------------------------------------------------------

sm_sql_literal() { # sm_sql_literal <value>：stdout 输出带引号字面量
  local s=$1
  s=${s//\'/\'\'}
  printf "'%s'" "$s"
}

# ---------------------------------------------------------------------------
# JSON 生成（无第三方依赖；仅处理字符串/数字两种值，保持输出确定性）
# ---------------------------------------------------------------------------

sm_json_escape() { # sm_json_escape <string>：stdout 输出 JSON 字符串（含引号；按字节处理，UTF-8 原样透传）
  local s=$1 out='' ch code
  local LC_ALL=C
  while [[ -n "$s" ]]; do
    ch=${s:0:1}
    case "$ch" in
      '"') out="$out\\\"" ;;
      '\\') out="$out\\\\" ;;
      $'\n') out="$out\\n" ;;
      $'\r') out="$out\\r" ;;
      $'\t') out="$out\\t" ;;
      $'\b') out="$out\\b" ;;
      $'\f') out="$out\\f" ;;
      *)
        # 控制字节转义（防注入外部渲染层），其余字节原样保留
        if [[ "$ch" < ' ' ]]; then
          code=$(printf '%d' "'$ch")
          out="$out$(printf '\\u%04x' "$code")"
        else
          out="$out$ch"
        fi ;;
    esac
    s=${s:1}
  done
  printf '"%s"' "$out"
}

# ---------------------------------------------------------------------------
# 独立人类告警（旁路 AgentKit）
# ---------------------------------------------------------------------------

# sm_send_alert <severity> <err_code> <summary> [release_id]
#   * 摘要必须已脱敏：调用方不得传入密码/连接串原文；
#   * NOTIFIER_BIN 存在 → 透传 CLI；否则将标准载荷落盘至 STATE_DIR/alerts-undelivered/
#     （Fail-Closed：告警绝不静默丢弃，轮转清理由人工恢复路径处理）。
sm_send_alert() {
  local severity=$1 err_code=$2 summary=$3 release_id=${4:--}
  local notifier=${NOTIFIER_BIN:-/usr/local/bin/student-notifier}
  local app_id=${APP_ID:-student-app} env_name=${APP_ENV:-production}
  local runbook="student-ops/runbooks/${err_code}.md"

  if [[ -x "$notifier" ]]; then
    if "$notifier" alert \
        --severity "$severity" \
        --err-code "$err_code" \
        --app-id "$app_id" \
        --environment "$env_name" \
        --release-id "$release_id" \
        --summary "$summary" >&2; then
      sm_info "告警已送达（severity=$severity err_code=${err_code}）"
      return 0
    fi
    sm_err "notifier 调用失败（err_code=${err_code}），转入本地落盘兜底"
  fi

  local dir="${STATE_DIR:-/var/lib/student-deployer}/alerts-undelivered"
  if ! mkdir -p "$dir" 2>/dev/null; then
    sm_err "告警落盘目录不可写：${dir}（告警内容仅保留本地 stderr）"
    return 1
  fi
  local payload
  payload="$(printf '{%s,%s,%s,%s,%s,%s,%s}\n' \
    "\"timestamp\":\"$(sm_iso_now)\"" \
    "\"severity\":\"$severity\"" \
    "\"app_id\":\"$app_id\"" \
    "\"environment\":\"$env_name\"" \
    "\"release_id\":\"$release_id\"" \
    "\"err_code\":\"$err_code\"" \
    "\"summary\":$(sm_json_escape "$summary"),\"runbook_path\":\"$runbook\"")"
  printf '%s\n' "$payload" > "$dir/$(date -u '+%Y%m%dT%H%M%SZ')-${err_code}.json" 2>/dev/null || {
    sm_err "告警落盘失败：$dir"
    return 1
  }
  sm_info "告警已落盘待投递：$dir/${err_code}.json（runbook=${runbook}）"
  return 0
}

# ---------------------------------------------------------------------------
# 异地对象存储抽象
#   BACKup_REMOTE 语法："/abs/path"（本地目录）或 "<rclone-remote>:<path>"。
#   判定唯一：以 "/" 开头即本地目录，其余按 rclone remote 处理。
# ---------------------------------------------------------------------------

sm_remote_kind() { # stdout: "local" | "rclone"
  case "$1" in
    /*|"$PWD"/*) echo local ;;
    '') echo __missing__ ;;
    *) echo rclone ;;
  esac
}

sm_remote_put() { # sm_remote_put <remote> <localfile> <object-name>
  local remote=$1 localfile=$2 name=$3
  [[ -n "$remote" ]] || sm_fatal 2 "BACKUP_REMOTE 未配置（异地对象存储目标缺失）"
  if [[ "$(sm_remote_kind "$remote")" == local ]]; then
    mkdir -p "$remote" && cp "$localfile" "$remote/$name"
  else
    sm_require_cmd rclone "异地备份上传（BACKUP_REMOTE=${remote}）"
    rclone copyto "$localfile" "$remote/$name"
  fi
}

sm_remote_get() { # sm_remote_get <remote> <object-name> <destfile>
  local remote=$1 name=$2 dest=$3
  [[ -n "$remote" ]] || sm_fatal 2 "BACKUP_REMOTE 未配置（异地对象存储目标缺失）"
  if [[ "$(sm_remote_kind "$remote")" == local ]]; then
    [[ -f "$remote/$name" ]] || sm_fatal 2 "对象不存在: $remote/$name"
    mkdir -p "$(dirname "$dest")" && cp "$remote/$name" "$dest"
  else
    sm_require_cmd rclone "异地备份拉取（BACKUP_REMOTE=${remote}）"
    rclone copyto "$remote/$name" "$dest"
  fi
}

sm_remote_list() { # sm_remote_list <remote> <name-prefix>：stdout 逐行对象名（字典序）
  local remote=$1 prefix=$2
  local out name
  if [[ "$(sm_remote_kind "$remote")" == local ]]; then
    out=$(ls -1 "$remote" 2>/dev/null)
  else
    sm_require_cmd rclone "异地备份列出（BACKUP_REMOTE=${remote}）"
    out=$(rclone lsf --files-only "$remote" 2>/dev/null)
  fi
  [[ -z "$out" ]] && return 0
  printf '%s\n' "$out" | while IFS= read -r name; do
    [[ "$name" == "$prefix"* ]] && printf '%s\n' "$name"
  done
}

sm_remote_prune() { # sm_remote_prune <remote> <name-prefix> <retain-days>
  local remote=$1 prefix=$2 days=$3
  sm_info "异地保留清理：remote=$remote prefix=$prefix 保留 ${days} 天"
  if [[ "$(sm_remote_kind "$remote")" == local ]]; then
    find "$remote" -maxdepth 1 -type f -name "$prefix*" -mtime "+${days}" -delete 2>/dev/null || true
  else
    sm_require_cmd rclone "异地备份清理（BACKUP_REMOTE=${remote}）"
    rclone delete "$remote" --include "${prefix}*" --min-age "${days}d"
  fi
}

# ---------------------------------------------------------------------------
# age 加密流水线
# ---------------------------------------------------------------------------

sm_age_encrypt_stream() { # sm_age_encrypt_stream <recipient> <outfile>：stdin → .age 文件
  local recipient=$1 out=$2
  sm_require_cmd age "age 加密（公钥备份）"
  [[ "$recipient" == age1* ]] || sm_fatal 2 "BACKUP_AGE_RECIPIENT 必须为 age1 开头的公钥"
  age -r "$recipient" -o "$out"
}

sm_age_encrypt_file() { # sm_age_encrypt_file <recipient> <infile> <outfile>
  local recipient=$1 in=$2 out=$3
  sm_require_cmd age "age 加密（公钥备份）"
  [[ "$recipient" == age1* ]] || sm_fatal 2 "BACKUP_AGE_RECIPIENT 必须为 age1 开头的公钥"
  age -r "$recipient" -o "$out" "$in"
}

sm_age_decrypt_file() { # sm_age_decrypt_file <keyfile> <infile> <outfile>
  local keyfile=$1 in=$2 out=$3
  sm_require_cmd age "age 解密（恢复私钥）"
  [[ -r "$keyfile" ]] || sm_fatal 2 "恢复私钥不可读：$keyfile"
  age -d -i "$keyfile" -o "$out" "$in"
}
