#!/usr/bin/env bash
# bootstrap.sh — 生产/测试云主机一键自举（Ubuntu 22.04 / 24.04 LTS，幂等可重复执行）。
#
# 用法：
#   sudo ./bootstrap.sh              # 正式自举（幂等：已就绪组件零变更收敛）
#   ./bootstrap.sh --dry-run        # 仅预检 + 打印变更计划；零磁盘/网络写入副作用
#                                   #（供 make self-check 与变更评审使用）
#
# 流水线（对齐 scripts/AGENTS.md §二.1）：
#   1 系统预检   OS 版本 / CPU / RAM / 磁盘 / Inode / 系统时钟（偏差>30s 触发 NTP 校准）
#   2 网络治理   systemd-resolved stub 异常检测修复；大陆镜像源安全合并（保留已有键值）；
#               15s 超时实测 GitHub API 与容器镜像源连通性
#   3 组件安装   Docker Engine / Compose v2 / age / Caddy 2.8+（+ rclone，异地备份传输）；
#               逐项幂等，已达标即跳过
#   4 目录与秘密 /opt/student-app/templates、/etc/student-app/{config,profile.conf,
#               host-policy.json,backup.env}、/var/lib/{student-deployer,student-backup}；
#               /etc/student-app/secrets 固定 0700 root:root；密码学随机密码落盘：
#               db_app_password / db_migrator_password（0400 10001:10001）、
#               db_backup_password / db_postgres_admin（0400 root：root）
#   5 数据库自举 内部网络 student-app-db（零端口发布）+ PostgreSQL 16 容器 + 幂等三权分立
#               账号 app_rw / app_migrator / app_backup（口令经 stdin 注入，绝不入 argv）
#   6 守护注册   student-deployer.timer（30–60s）、student-backup.timer（每日定时）与
#               student-agent-runtime.service（Agent 运行时容器；镜像就绪后启用）
#   7 防火墙核验 ufw/iptables/DOCKER-USER 审计 + 监听端口扫描：
#               公网仅允许 80/443/受限管理 SSH；数据库与 :18080/:18081 严禁公网可达
#
# 退出码：0 成功（或 dry-run 计划完成）；1 预检/核验红线未达标；2 用法/环境错误。
#
# 环境变量覆盖（全部有默认值，测试/演练可重定向）：
#   DEPLOYER_BIN /usr/local/bin/student-deployer   NOTIFIER_BIN /usr/local/bin/student-notifier
#   ADMIN_SSH_PORTS 22                             ENABLE_UFW 1
#   MIN_CPU_CORES 2 / MIN_RAM_MB 1800 / MIN_ROOT_FREE_GB 10 / MIN_INODE_FREE_PCT 20
#   CLOCK_MAX_DRIFT_S 30 / PROBE_TIMEOUT_S 15
#   PG_IMAGE（默认 digest 固定，与 student-app/compose.dev.yaml 同一镜像）
#   DOCKER_MIRRORS 大陆候选镜像源（空格分隔，实测可达才合并）
#   ETC_DIR / OPT_DIR / STATE_DIR / BACKUP_ROOT / SCRIPTS_INSTALL_DIR / SECRETS_DIR
#   DB_NETWORK / DB_CONTAINER / DB_VOLUME / DB_NAME
#   SHIPMATE_AGENT_IMAGE 运行时镜像引用（image@sha256:…；给出后启用 student-agent-runtime.service）
#   SHIPMATE_AGENT_SOCKET_DIR /run/shipmate   buildexecd 与 notifier 控制面的 unix 套接字目录
#   SHIPMATE_AGENT_STATE_DIR /var/lib/student-agent-runtime   AGENT_DIR /etc/student-app/agent-runtime
#   SHIPMATE_AGENT_TOKENS 20                          预置到 buildexecd -sessions 文件的会话令牌条数

set -euo pipefail
set +x

SELF_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
# shellcheck source=lib/common.sh
. "$SELF_DIR/lib/common.sh"

# ---------------------------------------------------------------------------
# 默认参数
# ---------------------------------------------------------------------------
DRY_RUN=0
PROFILE=postgres-app
MODE=team
WITH_CONTROLPLANE=0
APP_REPO=student-app
PRESET=
RT_DIR=/opt/shipmate-rt
DEPLOYER_BIN=${DEPLOYER_BIN:-/usr/local/bin/student-deployer}
NOTIFIER_BIN=${NOTIFIER_BIN:-/usr/local/bin/student-notifier}
ADMIN_SSH_PORTS=${ADMIN_SSH_PORTS:-22}
MIN_CPU_CORES=${MIN_CPU_CORES:-2}
MIN_RAM_MB=${MIN_RAM_MB:-1800}
MIN_ROOT_FREE_GB=${MIN_ROOT_FREE_GB:-10}
MIN_INODE_FREE_PCT=${MIN_INODE_FREE_PCT:-20}
CLOCK_MAX_DRIFT_S=${CLOCK_MAX_DRIFT_S:-30}
PROBE_TIMEOUT_S=${PROBE_TIMEOUT_S:-15}
ENABLE_UFW=${ENABLE_UFW:-1}

ETC_DIR=${ETC_DIR:-/etc/student-app}
OPT_DIR=${OPT_DIR:-/opt/student-app}
STATE_DIR=${STATE_DIR:-/var/lib/student-deployer}
BACKUP_ROOT=${BACKUP_ROOT:-/var/lib/student-backup}
SCRIPTS_INSTALL_DIR=${SCRIPTS_INSTALL_DIR:-/opt/student-app/scripts}
SECRETS_DIR=${SECRETS_DIR:-$ETC_DIR/secrets}

DB_NETWORK=${DB_NETWORK:-student-app-db}
DB_CONTAINER=${DB_CONTAINER:-student-app-postgres}
DB_VOLUME=${DB_VOLUME:-student-app-dbdata}
DB_NAME=${DB_NAME:-student_app}
AGENT_IMAGE=${SHIPMATE_AGENT_IMAGE:-}
AGENT_SOCKET_DIR=${SHIPMATE_AGENT_SOCKET_DIR:-/run/shipmate}
AGENT_STATE_DIR=${SHIPMATE_AGENT_STATE_DIR:-/var/lib/student-agent-runtime}
AGENT_DIR=${AGENT_DIR:-$ETC_DIR/agent-runtime}
AGENT_TOKENS=${SHIPMATE_AGENT_TOKENS:-20}
PG_IMAGE_DEFAULT='docker.io/library/postgres:16@sha256:07abc3f43c9395b0bdbbab36bc25ddb0e8d83cd4fcafb5fb7d6abe14ff156dd8'
PG_IMAGE=${PG_IMAGE:-$PG_IMAGE_DEFAULT}
# 出网代理（宿主无法直连 GitHub 时设置；写入 deployer 环境，自动附加 NO_PROXY）
EGRESS_PROXY=${SHIPMATE_EGRESS_PROXY:-}
# 备份异地目标（rclone 远端或本地绝对路径）；为空时备份 Fail-Closed 告警
BACKUP_REMOTE=${SHIPMATE_BACKUP_REMOTE:-}
DOCKER_MIRRORS=${DOCKER_MIRRORS:-"https://docker.m.daocloud.io https://docker.1ms.run"}

CHANGES=0        # 正式执行时的真实变更数（幂等收敛时为 0）

# ---------------------------------------------------------------------------
# 计划与幂等执行原语
# ---------------------------------------------------------------------------

plan() { printf 'PLAN: %s\n' "$*"; }

mark_change() { CHANGES=$((CHANGES + 1)); sm_info "applied: $*"; }

run_mutate() { # run_mutate <label> <cmd...>
  local label=$1; shift
  if [[ $DRY_RUN == 1 ]]; then plan "$label"; return 0; fi
  "$@"
  mark_change "$label"
}

write_file_if_changed() { # write_file_if_changed <dest> <mode> <src>
  local dest=$1 mode=$2 src=$3
  if [[ $DRY_RUN == 1 ]]; then
    if [[ ! -f $dest ]]; then
      plan "install $dest ($mode)"
    elif ! cmp -s "$src" "$dest"; then
      plan "update $dest ($mode)"
    fi
    return 0
  fi
  mkdir -p "$(dirname "$dest")"
  if [[ -f $dest ]] && cmp -s "$src" "$dest"; then return 0; fi
  install -m "$mode" "$src" "$dest" || sm_fatal 1 "写入失败：$dest"
  mark_change "install $dest ($mode)"
}

ensure_dir() { # ensure_dir <dir> <mode>
  local dir=$1 mode=$2
  if [[ $DRY_RUN == 1 ]]; then
    [[ -d $dir ]] || plan "mkdir $dir ($mode)"
    return 0
  fi
  if [[ -d $dir ]]; then chmod "$mode" "$dir" 2>/dev/null || true; return 0; fi
  mkdir -p "$dir" && chmod "$mode" "$dir"
  mark_change "mkdir $dir ($mode)"
}

report() { # report <name> <status:ok|FAIL|note> <detail>：预检/审计机器可读行（stdout）
  printf 'PREFLIGHT: %-4s  %-20s %s\n' "$2" "$1" "$3"
}

# ---------------------------------------------------------------------------
# Step 1：系统预检
# ---------------------------------------------------------------------------
PREFLIGHT_FAILS=0

step_preflight_net() { # 前置网络前提探测：真实执行路径调用 scripts/preflight.sh
  if [[ $DRY_RUN == 1 ]]; then
    plan "运行 scripts/preflight.sh 探测 5 条网络前提（dry-run 零副作用，跳过探测）"
    return 0
  fi
  if [[ ${SHIPMATE_SKIP_PREFLIGHT:-0} == 1 ]]; then
    sm_info "SHIPMATE_SKIP_PREFLIGHT=1：跳过网络前提探测"
    return 0
  fi
  [[ -f $SELF_DIR/preflight.sh ]] || sm_fatal 1 "scripts/preflight.sh 缺失"
  bash "$SELF_DIR/preflight.sh" || sm_fatal 1 "网络前提探测未通过（详见上方 NET-PREFLIGHT 表）"
}

step_preflight() {
  sm_step "1/7 系统预检"

  local os_id os_ver os_pretty
  if [[ -r /etc/os-release ]]; then
    os_id=$(. /etc/os-release && echo "${ID:-}")
    os_ver=$(. /etc/os-release && echo "${VERSION_ID:-}")
    os_pretty=$(. /etc/os-release && echo "${PRETTY_NAME:-}")
  else
    os_id=$(uname -s); os_ver=$(uname -r); os_pretty="$(uname -s) $(uname -r)"
  fi
  if [[ $DRY_RUN == 1 ]] && [[ $os_id != ubuntu ]]; then
    report os note "${os_pretty}（非 Ubuntu LTS 宿主：dry-run 仅评审计划，正式执行需 Ubuntu 22.04/24.04）"
  else
    if [[ $os_id == ubuntu && ( $os_ver == 22.04 || $os_ver == 24.04 ) ]]; then
      report os ok "$os_pretty"
    else
      report os FAIL "仅支持 Ubuntu 22.04/24.04 LTS（当前 ${os_pretty}）"
      PREFLIGHT_FAILS=$((PREFLIGHT_FAILS + 1))
      [[ $DRY_RUN == 1 ]] || sm_fatal 2 "仅支持 Ubuntu 22.04/24.04 LTS（当前 ${os_pretty}）"
    fi
  fi

  if [[ $DRY_RUN == 0 ]]; then
    [[ $(id -u) == 0 ]] || sm_fatal 2 "正式自举必须以 root 执行（dry-run 无此要求）"
  fi

  local cores
  cores=$(nproc 2>/dev/null || sysctl -n hw.ncpu 2>/dev/null || getconf _NPROCESSORS_ONLN 2>/dev/null || echo 0)
  if (( cores >= MIN_CPU_CORES )); then
    report cpu ok "cores=$cores (>= ${MIN_CPU_CORES})"
  else
    report cpu FAIL "cores=$cores (< ${MIN_CPU_CORES})"
    PREFLIGHT_FAILS=$((PREFLIGHT_FAILS + 1))
    [[ $DRY_RUN == 1 ]] || sm_fatal 1 "CPU 核数 $cores 不达最低要求 ${MIN_CPU_CORES}"
  fi

  local ram_mb=0
  [[ -r /proc/meminfo ]] && ram_mb=$(( $(awk '/MemTotal/{print $2}' /proc/meminfo) / 1024 ))
  if [[ $ram_mb == 0 && $DRY_RUN == 1 ]]; then
    report ram note "/proc/meminfo 不可读（非 Linux 宿主，跳过）"
  elif (( ram_mb >= MIN_RAM_MB )); then
    report ram ok "total=${ram_mb}MB (>= ${MIN_RAM_MB}MB)"
  else
    report ram FAIL "total=${ram_mb}MB (< ${MIN_RAM_MB}MB)"
    PREFLIGHT_FAILS=$((PREFLIGHT_FAILS + 1))
    [[ $DRY_RUN == 1 ]] || sm_fatal 1 "内存 ${ram_mb}MB 不达最低要求 ${MIN_RAM_MB}MB"
  fi

  if command -v df >/dev/null 2>&1; then
    local root_free_gb inode_used_pct
    root_free_gb=$(df -k / 2>/dev/null | awk 'NR==2{print int($4/1048576)}')
    inode_used_pct=$(df -i / 2>/dev/null | awk 'NR==2{gsub("%","",$5); print $5}')
    # btrfs（及部分网络文件系统）没有 inode 限额，df -i 的 IUse% 列输出 "-"；
    # 非数字一律视为「该文件系统无 inode 余量语义」，跳过而不是算术崩溃。
    [[ ${inode_used_pct:-} =~ ^[0-9]+$ ]] || inode_used_pct=""
    if [[ ${root_free_gb:-0} -ge ${MIN_ROOT_FREE_GB} ]]; then
      report disk ok "root free=${root_free_gb}GB (>= ${MIN_ROOT_FREE_GB}GB)"
    else
      report disk FAIL "root free=${root_free_gb:-?}GB (< ${MIN_ROOT_FREE_GB}GB)"
      PREFLIGHT_FAILS=$((PREFLIGHT_FAILS + 1))
      [[ $DRY_RUN == 1 ]] || sm_fatal 1 "根分区剩余 ${root_free_gb}GB 不达最低要求 ${MIN_ROOT_FREE_GB}GB"
    fi
    if [[ -n ${inode_used_pct:-} ]]; then
      if (( 100 - inode_used_pct >= MIN_INODE_FREE_PCT )); then
        report inode ok "free=$((100 - inode_used_pct))% (>= ${MIN_INODE_FREE_PCT}%)"
      else
        report inode FAIL "free=$((100 - inode_used_pct))% (< ${MIN_INODE_FREE_PCT}%)"
        PREFLIGHT_FAILS=$((PREFLIGHT_FAILS + 1))
        [[ $DRY_RUN == 1 ]] || sm_fatal 1 "Inode 余量不足 ${MIN_INODE_FREE_PCT}%"
      fi
    else
      report inode note "df -i 无 inode 计数（btrfs 等），跳过 Inode 余量检查"
    fi
  else
    report disk note "df 不可用（跳过磁盘/Inode 余量检查）"
  fi

  local drift
  if [[ $DRY_RUN == 1 && $WITH_CONTROLPLANE == 1 ]]; then
    plan "正式执行时检测系统时钟偏差"
    return 0
  fi
  drift=$(probe_clock_drift || true)
  if [[ -z ${drift:-} ]]; then
    report clock note "权威时钟源不可达，跳过偏差检测（离线环境）"
    return 0
  fi
  if [[ $drift -le $CLOCK_MAX_DRIFT_S ]]; then
    report clock ok "drift=${drift}s (<= ${CLOCK_MAX_DRIFT_S}s)"
    return 0
  fi
  sm_warn "系统时钟偏差 ${drift}s > ${CLOCK_MAX_DRIFT_S}s，触发 NTP 校准"
  if [[ $DRY_RUN == 1 ]]; then
    plan "enable systemd-timesyncd（或 chrony）并等待时钟收敛后复测"
    return 0
  fi
  enable_ntp_sync
  local retry
  retry=$(probe_clock_drift || echo "$drift")
  if [[ $retry -gt $CLOCK_MAX_DRIFT_S && $retry -lt 86400 ]]; then
    sm_warn "首次复测偏差 ${retry}s，等待 10s slewing 后终测"
    sleep 10
    retry=$(probe_clock_drift || echo "$drift")
  fi
  if [[ $retry -gt $CLOCK_MAX_DRIFT_S ]]; then
    report clock FAIL "drift=${retry}s（NTP 校准后仍不达标）"
    sm_fatal 1 "时钟偏差 ${retry}s 无法收敛（expires_at 门禁依赖可信时钟）"
  fi
  report clock ok "drift=${retry}s（NTP 校准后达标）"
}

enable_ntp_sync() {
  if systemctl list-unit-files 2>/dev/null | grep -q '^systemd-timesyncd.service' \
     && systemctl enable --now systemd-timesyncd >/dev/null 2>&1; then
    mark_change "启用 systemd-timesyncd"
    return 0
  fi
  if command -v chronyd >/dev/null 2>&1 && systemctl enable --now chronyd >/dev/null 2>&1; then
    mark_change "启用 chrony"
    return 0
  fi
  export DEBIAN_FRONTEND=noninteractive
  apt-get update -qq || sm_fatal 1 "apt-get update 失败（无法安装 systemd-timesyncd）"
  wait_dpkg_lock
  if apt-get install -y -qq systemd-timesyncd >/dev/null 2>&1 \
     && systemctl enable --now systemd-timesyncd >/dev/null 2>&1; then
    mark_change "安装并启用 systemd-timesyncd"
    return 0
  fi
  sm_fatal 1 "无法启用任何 NTP 服务"
}

wait_dpkg_lock() { # wait_dpkg_lock：等待 apt-get/dpkg 进程退出后放行，超时 120s 即中止
  # 只匹配 apt-get/dpkg：常驻的 unattended-upgrade-shutdown（--wait-for-signal）
  # 不持有 dpkg 锁，不能纳入等待条件；其真正升级时会派生 apt-get/dpkg 子进程。
  local i=0
  while pgrep -f 'apt-get|dpkg' >/dev/null 2>&1; do
    i=$((i + 1))
    [[ $i -ge 120 ]] && sm_fatal 1 "dpkg/apt 锁等待超时（120s）：仍有 apt/dpkg 进程持有锁"
    sleep 1
  done
}

probe_clock_drift() { # 与权威 HTTP 时钟实测偏差（秒）；不可达返回非零
  local hdr remote_epoch local_epoch
  hdr=$(curl -sI --max-time "$PROBE_TIMEOUT_S" https://api.github.com/ 2>/dev/null \
        | tr -d '\r' | awk -F': ' 'tolower($1)=="date"{print $2; exit}') || return 1
  [[ -n $hdr ]] || return 1
  remote_epoch=$(date -d "$hdr" +%s 2>/dev/null || date -j -f '%a, %d %b %Y %H:%M:%S %Z' "$hdr" +%s 2>/dev/null) || return 1
  local_epoch=$(date -u +%s)
  echo $(( remote_epoch > local_epoch ? remote_epoch - local_epoch : local_epoch - remote_epoch ))
}

# ---------------------------------------------------------------------------
# Step 2：网络与镜像源治理
# ---------------------------------------------------------------------------

dns_resolve_ok() {
  if command -v getent >/dev/null 2>&1; then
    getent hosts "$1" >/dev/null 2>&1
  elif command -v dscacheutil >/dev/null 2>&1; then
    dscacheutil -q host -a name "$1" >/dev/null 2>&1
  else
    python3 -c 'import socket,sys; socket.gethostbyname(sys.argv[1])' "$1" >/dev/null 2>&1
  fi
}

probe_http() { # probe_http <url> <ok-status-regex>
  local url=$1 expected=$2 code
  code=$(curl -so /dev/null -w '%{http_code}' --max-time "$PROBE_TIMEOUT_S" "$url" 2>/dev/null) || code=000
  [[ $code =~ ^($expected)$ ]]
}

step_network() {
  sm_step "2/7 网络与镜像源治理"
  if [[ $DRY_RUN == 1 && $WITH_CONTROLPLANE == 1 ]]; then
    plan "正式执行时检查 DNS、GitHub API 与容器镜像源"
    return 0
  fi

  if dns_resolve_ok github.com && dns_resolve_ok api.github.com; then
    printf 'NET: ok    dns                   github.com / api.github.com 解析正常\n'
  else
    sm_warn "检测到 DNS 解析异常（疑似 systemd-resolved stub 故障），尝试修复"
    if [[ $DRY_RUN == 1 ]]; then
      plan "修复 /etc/systemd/resolved.conf（DNS 追加公共解析器）并重启 systemd-resolved"
      return 0
    fi
    repair_dns_stub || sm_fatal 1 "DNS 解析修复失败：github.com 仍不可解析（检查 VPC DNS 与安全组）"
  fi

  local gh_ok reg_ok
  probe_http https://api.github.com/ '200|301' && gh_ok=1 || gh_ok=0
  probe_http https://registry-1.docker.io/v2/ '401|200' && reg_ok=1 || reg_ok=0
  printf 'NET: %-4s  %-20s %s\n' "$([[ $gh_ok == 1 ]] && echo ok || echo FAIL)" "github-api" \
    "https://api.github.com -> $([[ $gh_ok == 1 ]] && echo 可达 || echo 不可达)"
  printf 'NET: %-4s  %-20s %s\n' "$([[ $reg_ok == 1 ]] && echo ok || echo FAIL)" "registry" \
    "https://registry-1.docker.io/v2/ -> $([[ $reg_ok == 1 ]] && echo 可达 || echo 不可达)"
  if [[ $DRY_RUN == 0 && $gh_ok == 0 ]]; then
    sm_fatal 1 "GitHub API 不可达（15s 超时）：Deployer 审批链反查将不可用"
  fi

  if [[ $reg_ok == 1 ]]; then
    printf 'NET: ok    %-20s 官方 registry 可达，无需镜像源\n' "mirror"
    return 0
  fi
  local usable="" m
  for m in $DOCKER_MIRRORS; do
    probe_http "$m/v2/" '200|401|301|302' && usable="$usable $m"
  done
  if [[ -z $usable ]]; then
    printf 'NET: FAIL  %-20s 官方 registry 不可达且候选镜像源全部不可达\n' "mirror"
    [[ $DRY_RUN == 1 ]] && return 0
    sm_fatal 1 "容器镜像源全部不可达：无法拉取 ${PG_IMAGE%%@*}"
  fi
  if [[ $DRY_RUN == 1 ]]; then
    if [[ $usable == *@* || $usable == *\?* ]]; then
      plan "合并 /etc/docker/daemon.json registry-mirrors（保留既有全部键值）"
    else
      plan "合并 /etc/docker/daemon.json registry-mirrors：${usable# }（保留既有全部键值）"
    fi
    plan "如在运行 docker 则重启以使镜像源生效"
    return 0
  fi
  merge_docker_mirrors "$usable" \
    || sm_fatal 1 "daemon.json 镜像源合并失败"
}

repair_dns_stub() {
  local conf=/etc/systemd/resolved.conf
  if [[ -f $conf ]] && ! grep -qE '^DNS=' "$conf"; then
    printf '\n[Resolve]\nDNS=223.5.5.5 119.29.29.29 1.1.1.1\n' >> "$conf"
    mark_change "resolved.conf 追加公共 DNS"
  fi
  if systemctl restart systemd-resolved 2>/dev/null; then
    mark_change "重启 systemd-resolved（DNS stub 修复）"
  else
    sm_err "systemd-resolved 重启失败（服务可能未装）"
    return 1
  fi
  sleep 2
  dns_resolve_ok github.com
}

merge_docker_mirrors() { # merge_docker_mirrors " mirror1 mirror2"：exit 0=已合并 3=已存在零变更
  local mirrors=$1
  mkdir -p /etc/docker
  local rc=0
  python3 - "$mirrors" <<'PYEOF' || rc=$?
import json, os, sys
path = "/etc/docker/daemon.json"
mirrors = [m for m in sys.argv[1].split() if m]
cfg = {}
if os.path.exists(path):
    with open(path) as f:
        content = f.read().strip()
    if content:                      # 安全合并：保留已有其他键值
        cfg = json.loads(content)
existing = cfg.get("registry-mirrors", [])
merged = existing + [m for m in mirrors if m not in existing]
if merged == existing:
    sys.exit(3)                      # 零变更
cfg["registry-mirrors"] = merged
tmp = path + ".tmp"
with open(tmp, "w") as f:
    json.dump(cfg, f, indent=2, ensure_ascii=False)
    f.write("\n")
os.chmod(tmp, 0o644)
os.replace(tmp, path)
sys.exit(0)
PYEOF
  if [[ $rc == 0 ]]; then
    mark_change "daemon.json 已合并镜像源"
    if systemctl is-active --quiet docker 2>/dev/null; then
      systemctl restart docker || sm_fatal 1 "docker 重启失败（daemon.json 镜像源需要重启生效）"
      mark_change "重启 docker 使镜像源生效"
    fi
    return 0
  elif [[ $rc == 3 ]]; then
    sm_info "daemon.json 镜像源已存在，零变更"
    return 0
  fi
  return 1
}

# ---------------------------------------------------------------------------
# Step 3：组件幂等安装
# ---------------------------------------------------------------------------
step_components() {
  sm_step "3/7 组件安装（幂等：已达标即跳过）"
  install_component python3 command -v python3
  if [[ $PROFILE == postgres-app ]]; then
    install_component age command -v age
    install_component rclone command -v rclone
  fi
  if [[ $WITH_CONTROLPLANE == 1 ]]; then
    install_component openssl command -v openssl
    install_component libcap2-bin command -v setcap
  fi
  if [[ $DRY_RUN == 1 && $WITH_CONTROLPLANE == 1 ]]; then
    plan "正式执行时检查 Docker Engine 和 Compose v2，缺失时安装"
  else
    install_component docker-ce docker_version_ok
  fi
  install_component caddy caddy_version_ok
}

install_component() { # install_component <pkg-label> <check-cmd...>
  local label=$1; shift
  if "$@" >/dev/null 2>&1; then
    printf 'COMPONENT: keep   %-12s 已安装且版本达标\n' "$label"
    return 0
  fi
  if [[ $DRY_RUN == 1 ]]; then
    plan "安装/升级组件 $label"
    return 0
  fi
  sm_info "安装组件：$label"
  export DEBIAN_FRONTEND=noninteractive
  case "$label" in
    python3|age|rclone|openssl|libcap2-bin)
      wait_dpkg_lock
      apt-get update -qq
      apt-get install -y -qq "$label" || sm_fatal 1 "组件 $label 安装失败"
      ;;
    docker-ce)
      install -d -m 0755 /etc/apt/keyrings
      # ks 实测 download.docker.com TLS 抖动（偶发 reset）；aliyun docker-ce 镜像源稳定
      curl -fsSL --max-time "$PROBE_TIMEOUT_S" https://mirrors.aliyun.com/docker-ce/linux/ubuntu/gpg \
        -o /etc/apt/keyrings/docker.asc || sm_fatal 2 "下载 Docker 官方 GPG 密钥失败"
      chmod a+r /etc/apt/keyrings/docker.asc
      printf '%s\n' \
        "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] https://mirrors.aliyun.com/docker-ce/linux/ubuntu $(. /etc/os-release && echo "$VERSION_CODENAME") stable" \
        > /etc/apt/sources.list.d/docker.list
      mark_change "添加 docker-ce apt 源"
      wait_dpkg_lock
      apt-get update -qq
      apt-get install -y -qq docker-ce || sm_fatal 1 "docker-ce 安装失败"
      systemctl enable --now docker || sm_fatal 1 "docker 服务启动失败"
      ;;
    caddy)
      install -d -m 0755 /etc/apt/keyrings
      curl -fsSL --max-time "$PROBE_TIMEOUT_S" https://dl.cloudsmith.io/public/caddy/stable/gpg.key \
        -o /etc/apt/keyrings/caddy.asc || sm_fatal 2 "下载 Caddy 仓库密钥失败"
      # cloudsmith apt 源须含 /deb/debian 段（否则 Release 404，apt update 失败）
      printf '%s\n' \
        "deb [signed-by=/etc/apt/keyrings/caddy.asc] https://dl.cloudsmith.io/public/caddy/stable/deb/debian any-version main" \
        > /etc/apt/sources.list.d/caddy-stable.list
      mark_change "添加 Caddy apt 源"
      wait_dpkg_lock
      apt-get update -qq
      apt-get install -y -qq caddy || sm_fatal 1 "Caddy 安装失败"
      ;;
    *)
      sm_fatal 2 "未知组件：$label"
      ;;
  esac
  mark_change "安装组件 $label"
}

docker_version_ok() {
  command -v docker >/dev/null 2>&1 || return 1
  docker info >/dev/null 2>&1 || return 1
  # compose 版本号已演进（v2/v3/v4/v5...），仅校验 v<数字>. 形态
  docker compose version 2>/dev/null | grep -qE 'v[0-9]+\.' || return 1
}

caddy_version_ok() {
  local ver major minor
  ver=$(caddy version 2>/dev/null | head -1) || return 1
  ver=${ver%% *}
  ver=${ver#v}                      # caddy version 输出带 v 前缀（如 v2.11.9）
  major=${ver%%.*}; minor=${ver#*.}; minor=${minor%%.*}
  [[ $major =~ ^[0-9]+$ && $minor =~ ^[0-9]+$ ]] || return 1
  (( major > 2 || (major == 2 && minor >= 8) ))
}

# ---------------------------------------------------------------------------
# Step 4：目录、脚手架与三权分立秘密
# ---------------------------------------------------------------------------
render_host_policy() {
  cat <<'EOF'
{
  "schema_version": 1,
  "app_id": "student-app",
  "environment": "production",
  "app_repo_id": "0",
  "ops_repo_id": "0",
  "release_workflow_id": "0",
EOF
  if [[ $PROFILE != postgres-app || $MODE != team ]]; then
    printf '  "approval_mode": "%s",\n  "app_profile": "%s",\n' "$MODE" "$PROFILE"
  fi
  cat <<'EOF'
  "image_registry_prefixes": [],
  "allowed_config_revisions": [],
  "ops_scripts_sha256": {}
}
EOF
}

step_dirs_secrets() {
  sm_step "4/7 目录、脚手架与三权分立秘密"

  ensure_dir "$OPT_DIR" 0755
  ensure_dir "$OPT_DIR/templates" 0755
  ensure_dir "$SCRIPTS_INSTALL_DIR" 0755
  ensure_dir "$ETC_DIR" 0755
  ensure_dir "$ETC_DIR/config" 0755
  ensure_dir "$SECRETS_DIR" 0700
  ensure_dir "$STATE_DIR" 0700
  ensure_dir "$STATE_DIR/alerts-undelivered" 0700
  if [[ $PROFILE == postgres-app ]]; then
    ensure_dir "$BACKUP_ROOT" 0700
    ensure_dir "$BACKUP_ROOT/last" 0700
  fi

  if [[ ! -f $ETC_DIR/profile.conf ]]; then
    if [[ $DRY_RUN == 1 ]]; then
      plan "写入 $ETC_DIR/profile.conf（tls_mode=http, cors_mode=open, external_url/cors_origins 待管理员填写）"
    else
      {
        printf '# Caddy 档位与外部入口（caddyctl.LoadProfile 严格解析：未知键/重复键即拒绝）\n'
        printf 'tls_mode=http\n'
        printf 'cors_mode=open\n'
        printf 'external_url=\n'
        printf 'cors_origins=\n'
      } > "$ETC_DIR/profile.conf"
      chmod 0644 "$ETC_DIR/profile.conf"
      mark_change "写入 $ETC_DIR/profile.conf"
    fi
  fi

  if [[ ! -f $ETC_DIR/host-policy.json ]]; then
    if [[ $DRY_RUN == 1 ]]; then
      plan "写入 $ETC_DIR/host-policy.json 零值脚手架（Deployer Fail-Closed 直至人工固化）"
      if [[ $PROFILE != postgres-app || $MODE != team ]]; then
        plan "host-policy.json approval_mode=$MODE app_profile=$PROFILE"
      fi
    else
      render_host_policy > "$ETC_DIR/host-policy.json"
      chmod 0644 "$ETC_DIR/host-policy.json"
      mark_change "写入 $ETC_DIR/host-policy.json 零值脚手架"
      sm_warn "host-policy.json 为零值脚手架：须人工固化真实 repo_id / 镜像仓库前缀 / config_revision 清单"
    fi
  fi

  if [[ $PROFILE == postgres-app && ! -f $ETC_DIR/backup.env ]]; then
    if [[ $DRY_RUN == 1 ]]; then
      plan "写入 $ETC_DIR/backup.env 脚手架（BACKUP_REMOTE / BACKUP_AGE_RECIPIENT 待配置）"
    else
      {
        printf '# 异地备份参数（backup-db.sh / restore-verify.sh 读取；未配置键将导致备份 Fail-Closed 退出）\n'
        printf 'BACKUP_REMOTE=\n'
        printf 'BACKUP_AGE_RECIPIENT=\n'
        printf 'RETENTION_DAYS=14\n'
        printf 'PG_IMAGE=%s\n' "$PG_IMAGE"
      } > "$ETC_DIR/backup.env"
      chmod 0644 "$ETC_DIR/backup.env"
      mark_change "写入 $ETC_DIR/backup.env 脚手架"
      sm_warn "backup.env 未配置：定时备份将在管理员填充前显式失败并告警（Fail-Closed）"
    fi
  fi

  # backup.env 自动补全：给定 BACKUP_REMOTE 且本机有 age-keygen 时生成收件密钥，
  # 避免"脚手架留空 → 备份永远 Fail-Closed"需要人工逐项填充。
  if [[ $PROFILE == postgres-app && -f $ETC_DIR/backup.env ]]; then
    if [[ -n $BACKUP_REMOTE ]] && ! grep -q "^BACKUP_REMOTE=..*" "$ETC_DIR/backup.env"; then
      if [[ $DRY_RUN == 1 ]]; then
        plan "备份远端写入 $ETC_DIR/backup.env"
      else
        sed -i "s|^BACKUP_REMOTE=.*|BACKUP_REMOTE=$BACKUP_REMOTE|" "$ETC_DIR/backup.env"
        mark_change "backup.env 设置 BACKUP_REMOTE"
      fi
    fi
    if ! grep -q "^BACKUP_AGE_RECIPIENT=age1" "$ETC_DIR/backup.env" 2>/dev/null; then
      if command -v age-keygen >/dev/null 2>&1; then
        if [[ $DRY_RUN == 1 ]]; then
          plan "生成 age 备份密钥对并写入 BACKUP_AGE_RECIPIENT"
        else
          local agekey=$SECRETS_DIR/backup_age.key
          if [[ ! -s $agekey ]]; then
            age-keygen -o "$agekey" >/dev/null 2>&1 || sm_fatal 1 "age-keygen 生成失败"
            chmod 0400 "$agekey"; chown root:root "$agekey"
            mark_change "生成 age 备份密钥 $agekey"
          fi
          local recip
          recip=$(age-keygen -y "$agekey" 2>/dev/null)
          if [[ $recip == age1* ]]; then
            sed -i "s|^BACKUP_AGE_RECIPIENT=.*|BACKUP_AGE_RECIPIENT=$recip|" "$ETC_DIR/backup.env"
            mark_change "backup.env 设置 BACKUP_AGE_RECIPIENT"
          else
            sm_warn "age 公钥解析失败，BACKUP_AGE_RECIPIENT 保持未配置"
          fi
        fi
      else
        sm_warn "未安装 age-keygen：BACKUP_AGE_RECIPIENT 需人工配置（apt install age）"
      fi
    fi
  fi

  # Deployer 环境文件：把宿主路径与可选出网代理固化下来，避免逐机手工 export。
  if [[ ! -f $ETC_DIR/deployer.env ]]; then
    if [[ $DRY_RUN == 1 ]]; then
      plan "写入 $ETC_DIR/deployer.env（宿主路径 + 可选 EGRESS_PROXY）"
    else
      {
        printf 'STUDENT_DEPLOYER_STATE_DIR=%s\n' "$STATE_DIR"
        printf 'STUDENT_DEPLOYER_LOCK_FILE=%s/deployer.lock\n' "$STATE_DIR"
        printf 'STUDENT_DEPLOYER_HOST_POLICY=%s/host-policy.json\n' "$ETC_DIR"
        printf 'STUDENT_DEPLOYER_PROFILE_CONF=%s/profile.conf\n' "$ETC_DIR"
        printf 'STUDENT_DEPLOYER_CONFIG_DIR=%s/config\n' "$ETC_DIR"
        # 与发行版 caddy.service 启动路径一致，重启时保留最近一次切流。
        printf 'STUDENT_DEPLOYER_CADDYFILE=/etc/caddy/Caddyfile\n'
        printf 'STUDENT_DEPLOYER_TEMPLATE_DIR=%s/templates\n' "$OPT_DIR"
        printf 'STUDENT_DEPLOYER_CADDY_BIN=/usr/bin/caddy\n'
        printf 'STUDENT_DEPLOYER_DOCKER_BIN=/usr/bin/docker\n'
        if [[ $PROFILE == postgres-app ]]; then
          printf 'STUDENT_DEPLOYER_BACKUP_SCRIPT=%s/backup-db.sh\n' "$SCRIPTS_INSTALL_DIR"
        fi
        if [[ -n $EGRESS_PROXY ]]; then
          printf 'HTTP_PROXY=%s\nHTTPS_PROXY=%s\n' "$EGRESS_PROXY" "$EGRESS_PROXY"
          printf 'NO_PROXY=127.0.0.1,localhost,::1%s\n' "$(no_proxy_external_suffix)"
        fi
      } > "$ETC_DIR/deployer.env"
      chmod 0600 "$ETC_DIR/deployer.env"
      mark_change "写入 $ETC_DIR/deployer.env"
    fi
  else
    # 已存在时：补齐缺失的代理项，并把 external_url 主机并进 NO_PROXY 行；
    # 其余行（含 token）保持不动。
    if [[ -n $EGRESS_PROXY ]] && grep -q '^HTTPS_PROXY=' "$ETC_DIR/deployer.env"; then
      local suffix cur
      suffix=$(no_proxy_external_suffix)
      cur=$(grep -m1 '^NO_PROXY=' "$ETC_DIR/deployer.env" 2>/dev/null || true)
      if [[ -n $suffix && "$cur" != *"${suffix#,}"* ]]; then
        if [[ $DRY_RUN == 1 ]]; then
          plan "deployer.env NO_PROXY 追加 ${suffix#,}"
        else
          if [[ -n $cur ]]; then
            sed -i "s|^NO_PROXY=.*|NO_PROXY=127.0.0.1,localhost,::1${suffix}|" "$ETC_DIR/deployer.env"
          else
            printf 'NO_PROXY=127.0.0.1,localhost,::1%s\n' "$suffix" >> "$ETC_DIR/deployer.env"
          fi
          mark_change "deployer.env NO_PROXY 追加 ${suffix#,}"
        fi
      fi
    fi
    if [[ -n $EGRESS_PROXY ]] && ! grep -q '^HTTPS_PROXY=' "$ETC_DIR/deployer.env"; then
      if [[ $DRY_RUN == 1 ]]; then
        plan "deployer.env 追加 EGRESS_PROXY 与 NO_PROXY"
      else
        {
          printf 'HTTP_PROXY=%s\nHTTPS_PROXY=%s\n' "$EGRESS_PROXY" "$EGRESS_PROXY"
          printf 'NO_PROXY=127.0.0.1,localhost,::1%s\n' "$(no_proxy_external_suffix)"
        } >> "$ETC_DIR/deployer.env"
        mark_change "deployer.env 追加代理配置"
      fi
    fi
  fi

  # 配置修订模板：内容固定为非敏感 DB 连接字段；各 config_revision 由管理员复制为
  # <revision>.yaml 并 0444（容器以 10001 运行，0400 root 会读不到）。
  if [[ $PROFILE == postgres-app && ! -f $ETC_DIR/config/config-revision.example.yaml ]]; then
    if [[ $DRY_RUN == 1 ]]; then
      plan "写入 $ETC_DIR/config/config-revision.example.yaml"
    else
      cat > "$ETC_DIR/config/config-revision.example.yaml" <<'YAML'
# student-app 非敏感配置模板（严格解析：未知字段立即失败）
# 用法：为每个 host-policy.allowed_config_revisions 条目复制本文件为 <revision>.yaml
#       chmod 0444 <revision>.yaml（容器以 uid 10001 只读挂载，权限过严将无法读取）
db:
  host: student-app-postgres
  port: 5432
  name: student_app
  sslmode: disable
  serve_user: app_rw
  migrate_user: app_migrator
YAML
      chmod 0444 "$ETC_DIR/config/config-revision.example.yaml"
      mark_change "写入 $ETC_DIR/config/config-revision.example.yaml"
    fi
  fi

  # notifier 最小配置：未配置通道时告警落盘兜底，但不因缺少配置文件而装载失败。
  if [[ ! -f $ETC_DIR/notifier.json ]]; then
    if [[ $DRY_RUN == 1 ]]; then
      plan "写入 $ETC_DIR/notifier.json（channels 空，最小可用）"
    else
      cat > "$ETC_DIR/notifier.json" <<'JSON'
{
  "state_dir": "/var/lib/student-notifier",
  "delivery": {"attempts": 2, "timeout_seconds": 5, "backoff_seconds": [1]},
  "channels": {},
  "probe": {"app_id": "student-app", "environment": "production",
            "disk_threshold_pct": 95, "inode_threshold_pct": 95,
            "tls_endpoints": [], "tls_cert_min_days": 14}
}
JSON
      chmod 0600 "$ETC_DIR/notifier.json"
      mark_change "写入 $ETC_DIR/notifier.json"
      sm_warn "notifier.json 通道为空：告警将落盘至 alerts-undelivered（不静默丢失），按需补渠道配置"
    fi
  fi

  if [[ $PROFILE == postgres-app ]]; then
    ensure_secret db_app_password       "10001:10001" 0400
    ensure_secret db_migrator_password  "10001:10001" 0400
    ensure_secret db_backup_password    "root:root"  0400
    ensure_secret db_postgres_admin     "root:root"  0400
  fi

  ensure_agent_runtime_inputs

  local tmpl_src="$SELF_DIR/../student-ops/templates" f found=0
  if [[ -d $tmpl_src ]]; then
    for f in "$tmpl_src"/*; do
      if [[ -f $f && $(basename "$f") != .gitkeep ]]; then found=1; fi
    done
  fi
  if [[ $found == 1 ]]; then
    for f in "$tmpl_src"/*; do
      [[ -f $f && $(basename "$f") != .gitkeep ]] \
        && write_file_if_changed "$OPT_DIR/templates/$(basename "$f")" 0444 "$f"
    done
  else
    printf 'TEMPLATE: note  student-ops/templates 未随 checkout 提供；管理员按需安装至 %s/templates（0444 root:root）\n' "$OPT_DIR"
  fi

  local s
  for s in backup-db.sh restore-verify.sh lib/common.sh; do
    [[ $PROFILE == postgres-app || $s == lib/common.sh ]] || continue
    [[ -f $SELF_DIR/$s ]] || continue
    local mode=0755
    [[ $s == lib/* ]] && mode=0644
    write_file_if_changed "$SCRIPTS_INSTALL_DIR/$s" "$mode" "$SELF_DIR/$s"
  done
}


# ---------------------------------------------------------------------------
# Agent 运行时输入（自托管部署位，幂等）：令牌池、状态目录、密钥与环境文件
# ---------------------------------------------------------------------------
ensure_agent_runtime_inputs() {
  ensure_dir "$AGENT_DIR" 0755
  if [[ ! -d $AGENT_STATE_DIR ]] || [[ $(stat -c '%u:%g:%a' "$AGENT_STATE_DIR" 2>/dev/null) != "10001:10001:700" ]]; then
    if [[ $DRY_RUN == 1 ]]; then
      plan "install -d -o 10001 -g 10001 -m 0700 $AGENT_STATE_DIR"
    else
      install -d -o 10001 -g 10001 -m 0700 "$AGENT_STATE_DIR" || sm_fatal 1 "Agent 运行时状态目录准备失败：$AGENT_STATE_DIR"
      mark_change "Agent 运行时状态目录属主/权限收敛 $AGENT_STATE_DIR"
    fi
  fi

  # 运行时 API Key：与 notifier 的 agent_engine.auth_token 同一把，入口以 Bearer 校验。
  ensure_secret agent_runtime_api_key "10001:10001" 0400

  # 模型密钥由管理员提供：这里只建立 0400 占位文件，不生成任何值。
  local model_key=$SECRETS_DIR/agent_model_api_key
  if [[ ! -f $model_key ]]; then
    if [[ $DRY_RUN == 1 ]]; then
      plan "创建空占位 $model_key (0400 10001:10001)，待管理员填入模型 API Key"
    else
      (umask 077; : > "$model_key")
      chmod 0400 "$model_key"; chown 10001:10001 "$model_key"
      mark_change "创建模型密钥占位文件 $model_key"
    fi
  elif [[ $DRY_RUN == 0 ]]; then
    chmod 0400 "$model_key"; chown 10001:10001 "$model_key"
  fi
  [[ -s $model_key ]] || sm_warn "agent_model_api_key 为空：管理员填入模型 API Key 前，Agent 运行时拒绝启动（退出 2）"

  ensure_agent_token_pool

  # 环境文件只在不存在的首次安装；之后由管理员维护（模型端点等）。
  if [[ ! -f $ETC_DIR/agent-runtime.env ]]; then
    if [[ $DRY_RUN == 1 ]]; then
      plan "install $ETC_DIR/agent-runtime.env (0400 root:root)"
    else
      local agent_tmpl="$SELF_DIR/../student-ops/templates/agent-runtime.env.tmpl"
      if [[ $WITH_CONTROLPLANE == 1 ]]; then
        sed "s|^SHIPMATE_BROKER_SNAPSHOT_DIR=.*|SHIPMATE_BROKER_SNAPSHOT_DIR=$RT_DIR/buildexecd/state/snapshots|" \
          "$agent_tmpl" > "$ETC_DIR/agent-runtime.env"
        printf 'SHIPMATE_BUILD_PRESET=%s\n' "$PRESET" >> "$ETC_DIR/agent-runtime.env"
        chmod 0400 "$ETC_DIR/agent-runtime.env"
        mark_change "安装 Agent 运行时配置（preset=$PRESET）"
      else
        write_file_if_changed "$ETC_DIR/agent-runtime.env" 0400 "$agent_tmpl"
      fi
      sm_warn "agent-runtime.env 的 OPENAI_BASE_URL / OPENAI_MODEL_NAME 需管理员填写"
    fi
  fi

  local image_file=$ETC_DIR/agent-runtime-image
  if [[ ! -f $image_file ]]; then
    if [[ $DRY_RUN == 1 ]]; then
      plan "写入 ${image_file}（SHIPMATE_AGENT_IMAGE=${AGENT_IMAGE:-<未设置>}）"
    else
      printf 'SHIPMATE_AGENT_IMAGE=%s\n' "$AGENT_IMAGE" > "$image_file"
      chmod 0600 "$image_file"
      mark_change "写入 $image_file"
    fi
  fi

  local broker_inputs="broker-ca.pem broker-client-cert.pem broker-client-key.pem broker-admin-token"
  local missing="" name
  for name in $broker_inputs; do [[ -s $AGENT_DIR/$name ]] || missing="$missing $name"; done
  [[ $WITH_CONTROLPLANE == 1 || -z $missing ]] || sm_warn \
    "Broker 接入输入缺失：${missing# }（须放在 $AGENT_DIR 下，broker-admin-token 为 0400 10001:10001），否则运行时退出 2"
  [[ -n $AGENT_IMAGE || ( -f $image_file && -s $image_file && $(grep -c '^SHIPMATE_AGENT_IMAGE=..*' "$image_file") -ge 1 ) ]] \
    || sm_warn "未设置 SHIPMATE_AGENT_IMAGE：student-agent-runtime.service 暂不启用，镜像就绪后重跑 bootstrap"
}

ensure_agent_token_pool() { # 预置 buildexecd -sessions 令牌池；已存在即保持，绝不轮换
  local file=$AGENT_DIR/bx-sessions.json
  if [[ -s $file ]]; then
    if [[ $DRY_RUN == 0 ]]; then chmod 0400 "$file"; chown 10001:10001 "$file"; fi
    printf 'AGENT: keep   %-28s 已存在，保持不变\n' "bx-sessions.json"
    return 0
  fi
  if [[ $DRY_RUN == 1 ]]; then
    plan "生成 $AGENT_TOKENS 条 buildexecd 会话令牌 → $file (0400 10001:10001)"
    return 0
  fi
  python3 - "$file" "$AGENT_TOKENS" <<'PY' || sm_fatal 1 "buildexecd 会话令牌池生成失败"
import json, os, secrets, sys
path, count = sys.argv[1], int(sys.argv[2])
if count <= 0:
    sys.exit(1)
table = {f"agent-{index:02d}": secrets.token_hex(32) for index in range(1, count + 1)}
tmp = path + ".tmp"
fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
with os.fdopen(fd, "w", encoding="utf-8") as handle:
    json.dump(table, handle)
    handle.write("\n")
    handle.flush()
    os.fsync(handle.fileno())
os.replace(tmp, path)
PY
  chmod 0400 "$file"; chown 10001:10001 "$file"
  mark_change "生成 buildexecd 会话令牌池 ${file}（$AGENT_TOKENS 条）"
}

# no_proxy_external_suffix 从 profile.conf 的 external_url 提取主机名，拼成
# NO_PROXY 追加项。Deployer 的外部探活（/readyz）走 external_url，若该主机
# 未排除会经代理回环，导致切流后复验超时并冻结自动化。
no_proxy_external_suffix() {
  local url host
  url=$(awk -F= '/^external_url=/{print $2; exit}' "$ETC_DIR/profile.conf" 2>/dev/null || true)
  [[ -n $url ]] || return 0
  host=${url#*://}
  host=${host%%/*}
  host=${host%%:*}
  [[ -n $host ]] && printf ',%s' "$host"
}

ensure_secret() { # ensure_secret <filename> <owner> <perms> [dir]：存在即保持，绝不轮换/打印
  local name=$1 owner=$2 perms=$3
  local path="${4:-$SECRETS_DIR}/$name"
  if [[ $DRY_RUN == 1 ]]; then
    if [[ -s $path ]]; then
      printf 'SECRET: keep   %-28s 已存在，保持不变\n' "$name"
    else
      plan "生成密码学随机秘密 $path ($perms $owner)"
    fi
    return 0
  fi
  if [[ -s $path ]]; then
    chmod "$perms" "$path"; chown "$owner" "$path"
    return 0
  fi
  local tmp="$path.tmp.$$"
  (umask 077; sm_rand_secret > "$tmp")
  chmod "$perms" "$tmp"; chown "$owner" "$tmp"
  mv -f "$tmp" "$path"
  mark_change "生成秘密 $path ($perms $owner)"
}

# ---------------------------------------------------------------------------
# buildexecd 沙箱账号（acceptance 宿主前提，幂等）
# ---------------------------------------------------------------------------
ensure_buildexecd_account() {
  local stage_dir=${SHIPMATE_STAGE_DIR:-/opt/acc-stage}
  if ! id buildexecd >/dev/null 2>&1; then
    if [[ $DRY_RUN == 1 ]]; then
      plan "useradd --system --create-home --shell /usr/sbin/nologin buildexecd"
    else
      useradd --system --create-home --shell /usr/sbin/nologin buildexecd \
        || sm_fatal 1 "useradd buildexecd 失败"
      mark_change "创建 buildexecd 系统账号"
    fi
  fi
  if ! id -nG buildexecd 2>/dev/null | grep -qw docker; then
    if [[ $DRY_RUN == 1 ]]; then
      plan "usermod -aG docker buildexecd"
    else
      usermod -aG docker buildexecd || sm_fatal 1 "buildexecd 加入 docker 组失败"
      mark_change "buildexecd 加入 docker 组"
    fi
  fi
  if ! grep -q '^buildexecd:100000:65536$' /etc/subuid 2>/dev/null; then
    if [[ $DRY_RUN == 1 ]]; then
      plan "usermod --add-subuids 100000-165535 buildexecd"
    else
      usermod --add-subuids 100000-165535 buildexecd || sm_fatal 1 "buildexecd subuid 配置失败"
      mark_change "buildexecd subuid 100000-165535"
    fi
  fi
  if ! grep -q '^buildexecd:100000:65536$' /etc/subgid 2>/dev/null; then
    if [[ $DRY_RUN == 1 ]]; then
      plan "usermod --add-subgids 100000-165535 buildexecd"
    else
      usermod --add-subgids 100000-165535 buildexecd || sm_fatal 1 "buildexecd subgid 配置失败"
      mark_change "buildexecd subgid 100000-165535"
    fi
  fi
  local d
  for d in "$stage_dir/buildexecd" "$stage_dir/logs"; do
    if [[ -d $d ]] && [[ $(stat -c '%U:%G:%a' "$d" 2>/dev/null) == buildexecd:buildexecd:750 ]]; then
      continue   # 属主与权限已收敛，零变更
    fi
    if [[ $DRY_RUN == 1 ]]; then
      plan "install -d -o buildexecd -g buildexecd -m 0750 $d"
    else
      install -d -o buildexecd -g buildexecd -m 0750 "$d" || sm_fatal 1 "buildexecd 目录准备失败：$d"
      mark_change "buildexecd 目录属主/权限收敛 $d"
    fi
  done
}

# ---------------------------------------------------------------------------
# 自托管控制面。CA 与服务端密钥只留在 root 私有目录。
ensure_controlplane_pki() {
  local pki=$RT_DIR/pki name role cn ext
  if [[ ! -e $pki/ca.pem && ! -e $pki/ca-key.pem ]]; then
    (umask 077
     openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 3650 \
       -subj /CN=shipmate-ca -addext 'basicConstraints=critical,CA:TRUE' \
       -keyout "$pki/ca-key.pem" -out "$pki/ca.pem")
    mark_change "生成控制面 CA"
  fi
  [[ -s $pki/ca.pem && -s $pki/ca-key.pem ]] || sm_fatal 1 "控制面 CA 不完整"
  for role in server client; do
    if [[ $role == server ]]; then
      cn=localhost
      ext='subjectAltName=IP:127.0.0.1,DNS:localhost'
    else
      cn=shipmate-agent
      ext='extendedKeyUsage=clientAuth'
    fi
    if [[ ! -e $pki/$role.pem && ! -e $pki/$role-key.pem ]]; then
      (umask 077
       openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
         -subj "/CN=$cn" -addext "$ext" -keyout "$pki/$role-key.pem" \
         | openssl x509 -req -days 825 -copy_extensions copy -CA "$pki/ca.pem" \
             -CAkey "$pki/ca-key.pem" -out "$pki/$role.pem")
      mark_change "签发 Broker $role 证书"
    fi
    [[ -s $pki/$role.pem && -s $pki/$role-key.pem ]] || sm_fatal 1 "控制面 $role 证书或私钥缺失"
    openssl verify -CAfile "$pki/ca.pem" -purpose "ssl$role" "$pki/$role.pem" >/dev/null
  done
  chmod 0400 "$pki"/{ca,server,client}-key.pem
  for name in ca client client-key; do
    local dest="$AGENT_DIR/broker-$name.pem"
    [[ $name != client ]] || dest="$AGENT_DIR/broker-client-cert.pem"
    if [[ -s $dest ]]; then
      cmp -s "$pki/$name.pem" "$dest" || sm_fatal 1 "已有 $dest 与本机控制面不匹配"
      chown 10001:10001 "$dest"
      chmod 0400 "$dest"
    else
      install -m 0400 -o 10001 -g 10001 "$pki/$name.pem" "$dest"
      mark_change "安装 $dest"
    fi
  done
  ensure_secret broker-admin-token 10001:10001 0400 "$AGENT_DIR"
}

render_buildexecd_start() {
  local preset_mode=$1
  printf '#!/usr/bin/env bash\nset -euo pipefail\n'
  printf 'RT_DIR=%q\nAGENT_DIR=%q\nSOCKET_DIR=%q\nPRESET=%q\n' "$RT_DIR" "$AGENT_DIR" "$AGENT_SOCKET_DIR" "$PRESET"
  cat <<'BASH'
# systemd 从 Agent 的 0400 文件装载本服务独享的只读副本。
if [[ -n ${CREDENTIALS_DIRECTORY:-} ]]; then AGENT_DIR=$CREDENTIALS_DIRECTORY; fi
bx=$RT_DIR/buildexecd
args=(-socket "$SOCKET_DIR/buildexecd.sock" -socket-group 10001
      -state "$bx/state" -audit "$bx/audit" -sessions "$AGENT_DIR/bx-sessions.json"
      -sandbox-root "$bx/sandboxes" -sandbox-template default=/bin,/usr/bin,/lib,/lib64,/usr/lib
      -egress-listen 127.0.0.1:0 -egress-timeout 5m -egress-max-response-bytes 134217728
      -egress-allow-host docker.m.daocloud.io -preset "$PRESET")
BASH
  printf 'args+=(-preset-mode %s)\n' "$preset_mode"
  if [[ $preset_mode == postgres ]]; then
    printf 'args+=(-postgres-ref %q)\n' "$PG_IMAGE"
    cat <<'BASH'
args+=(-migrations-sha256 "${MIGRATIONS_SHA256:?set MIGRATIONS_SHA256 in buildexecd.env}"
       -migrations-target "${MIGRATIONS_TARGET:?set MIGRATIONS_TARGET in buildexecd.env}")
BASH
  fi
  cat <<'BASH'
if [[ -n ${EGRESS_ALLOW_HOSTS:-} ]]; then
  read -ra hosts <<< "$EGRESS_ALLOW_HOSTS"
  for host in "${hosts[@]}"; do args+=(-egress-allow-host "$host"); done
fi
shopt -s nullglob
for file in "$bx"/*-oci.json; do args+=(-oci-image "$file"); done
for file in "$bx"/*-preload.json; do args+=(-predownload-file "$file"); done
exec "$RT_DIR/bin/buildexecd" "${args[@]}"
BASH
}

render_broker_start() {
  printf '#!/usr/bin/env bash\nset -euo pipefail\nset +x\n'
  printf 'RT_DIR=%q\nAGENT_DIR=%q\nSOCKET_DIR=%q\n' "$RT_DIR" "$AGENT_DIR" "$AGENT_SOCKET_DIR"
  printf 'source %q\n' "$ETC_DIR/broker.env"
  cat <<'BASH'
: "${BROKER_REPO_OWNER:?missing BROKER_REPO_OWNER}" "${BROKER_BASE_SHA:?missing BROKER_BASE_SHA}"
export BROKER_REPO_OWNER BROKER_REPO_FULL_NAME BROKER_BASE_SHA
BROKER_GITHUB_TOKEN=$(<"$BROKER_GITHUB_TOKEN_FILE")
BROKER_ADMIN_TOKEN=$(<"$AGENT_DIR/broker-admin-token")
: "${BROKER_GITHUB_TOKEN:?empty GitHub token}" "${BROKER_ADMIN_TOKEN:?empty admin token}"
export BROKER_GITHUB_TOKEN BROKER_ADMIN_TOKEN
export BROKER_LISTEN_ADDR=127.0.0.1:8443 BROKER_ADMIN_ADDR=127.0.0.1:9101
export BROKER_SERVER_CERT="$RT_DIR/pki/server.pem" BROKER_SERVER_KEY="$RT_DIR/pki/server-key.pem"
export BROKER_CLIENT_CA="$RT_DIR/pki/ca.pem" BROKER_AUDIT_DIR="$RT_DIR/broker"
export BROKER_SESSION_ID=bootstrap BROKER_SESSION_CLIENT_IDENTITY=shipmate-agent
export BROKER_TOKEN_OUT="$RT_DIR/broker/session.json"
export BROKER_BUILDEXECD_ADDR="$SOCKET_DIR/buildexecd.sock"
export BROKER_BUILDEXECD_SESSIONS="$AGENT_DIR/bx-sessions.json"
exec "$RT_DIR/bin/broker"
BASH
}

render_controlplane_unit() {
  local service=$1
  cat <<EOF
[Unit]
Description=Shipmate $service
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=$RT_DIR/start-$service.sh
Restart=on-failure
RestartSec=5
UMask=0077
EOF
  if [[ $service == buildexecd ]]; then
    cat <<EOF
User=buildexecd
Group=buildexecd
SupplementaryGroups=10001
LoadCredential=bx-sessions.json:$AGENT_DIR/bx-sessions.json
EnvironmentFile=-$ETC_DIR/buildexecd.env
RuntimeDirectory=${AGENT_SOCKET_DIR#/run/}
RuntimeDirectoryMode=0755
RuntimeDirectoryPreserve=yes
EOF
  fi
  printf '\n[Install]\nWantedBy=multi-user.target\n'
}

step_controlplane() {
  local preset_mode=postgres bx=$RT_DIR/buildexecd units=/etc/systemd/system
  local env_file=$ETC_DIR/broker.env owner="" service dir tmp
  if [[ $PROFILE == web-stateless ]]; then preset_mode=stateless; fi

  if [[ $DRY_RUN == 1 ]]; then
    plan "install $RT_DIR/{bin,pki,broker}（pki、broker 0700 root:root）"
    plan "install $bx/{state,audit,sandboxes} (0750 buildexecd:buildexecd)"
    plan "openssl mTLS CA、Broker SAN=127.0.0.1/localhost、Agent CN=shipmate-agent"
    plan "install $AGENT_DIR/{broker-ca.pem,broker-client-cert.pem,broker-client-key.pem,broker-admin-token} (0400 10001:10001)"
    plan "install $env_file (0600 root:root) repo=$APP_REPO"
    if [[ $preset_mode == postgres ]]; then plan "写入 $ETC_DIR/buildexecd.env 迁移摘要和目标版本"; fi
    plan "install $RT_DIR/start-broker.sh (0755)"
    plan "install $RT_DIR/start-buildexecd.sh (0755) -preset-mode $preset_mode -preset $PRESET -sessions $AGENT_DIR/bx-sessions.json"
    plan "-egress-listen 127.0.0.1:0 -egress-timeout 5m -egress-max-response-bytes 134217728 -oci-image *-oci.json -predownload-file *-preload.json"
    plan "install $units/shipmate-broker.service $units/shipmate-buildexecd.service"
    plan "setcap cap_net_admin=ep $RT_DIR/bin/buildexecd（安装二进制后生效）"
    if [[ ! -x $RT_DIR/bin/buildexecd ]]; then plan "buildexecd 尚未安装，安装后重跑 --with-controlplane"; fi
    return 0
  fi

  install -d -o root -g root -m 0755 "$RT_DIR" "$RT_DIR/bin"
  install -d -o root -g root -m 0700 "$RT_DIR/pki" "$RT_DIR/broker"
  for dir in "$bx" "$bx/state" "$bx/audit" "$bx/sandboxes"; do
    [[ ! -L $dir ]] || sm_fatal 1 "拒绝符号链接：$dir"
    install -d -o buildexecd -g buildexecd -m 0750 "$dir"
  done
  ensure_controlplane_pki
  if [[ ! -e $env_file ]]; then
    local full_name='${BROKER_REPO_OWNER}/student-app'
    if [[ $APP_REPO == */* ]]; then
      owner=${APP_REPO%%/*}
      full_name=$APP_REPO
    fi
    install -m 0600 /dev/null "$env_file"
    {
      printf 'BROKER_REPO_OWNER=%s\nBROKER_REPO_FULL_NAME=%s\n' "$owner" "$full_name"
      printf 'BROKER_GITHUB_TOKEN_FILE=%q\nBROKER_BASE_SHA=\n' "$RT_DIR/broker/github-token"
    } > "$env_file"
    mark_change "写入 $env_file（补齐仓库、GitHub 令牌文件与基准 SHA 后启用）"
  fi
  chown root:root "$env_file"
  chmod 0600 "$env_file"

  # 只读取 SQL 文件计算迁移元数据，不执行受管仓脚本。
  if [[ $preset_mode == postgres && ! -f $ETC_DIR/buildexecd.env ]]; then
    python3 -B - "$SELF_DIR/../student-app/migrations" > "$ETC_DIR/buildexecd.env" <<'PY'
import hashlib
import pathlib
import sys
paths = sorted(pathlib.Path(sys.argv[1]).glob("*.up.sql"))
if paths:
    tree = hashlib.sha256()
    for path in paths:
        tree.update(f"{hashlib.sha256(path.read_bytes()).hexdigest()}  {path.name}\n".encode())
    print("MIGRATIONS_SHA256=" + tree.hexdigest())
    print("MIGRATIONS_TARGET=" + str(max(int(path.name[:4]) for path in paths)))
else:
    print("MIGRATIONS_SHA256=\nMIGRATIONS_TARGET=")
PY
    mark_change "写入 $ETC_DIR/buildexecd.env（启动前核对应用迁移摘要与版本）"
  fi

  tmp=$(mktemp -d)
  render_buildexecd_start "$preset_mode" > "$tmp/start-buildexecd.sh"
  render_broker_start > "$tmp/start-broker.sh"
  for service in buildexecd broker; do
    write_file_if_changed "$RT_DIR/start-$service.sh" 0755 "$tmp/start-$service.sh"
    chmod 0755 "$RT_DIR/start-$service.sh"
    render_controlplane_unit "$service" > "$tmp/shipmate-$service.service"
    write_file_if_changed "$units/shipmate-$service.service" 0644 "$tmp/shipmate-$service.service"
    if [[ ! -x $RT_DIR/bin/$service ]]; then sm_warn "$RT_DIR/bin/$service 尚未安装，安装后重跑 --with-controlplane"; fi
  done
  rm -rf "$tmp"
  if [[ -x $RT_DIR/bin/buildexecd && -f $RT_DIR/bin/buildexecd ]]; then
    if [[ $(getcap "$RT_DIR/bin/buildexecd") != "$RT_DIR/bin/buildexecd cap_net_admin=ep" ]]; then
      setcap cap_net_admin=ep "$RT_DIR/bin/buildexecd"
      mark_change "buildexecd cap_net_admin=ep"
    fi
  fi
  systemctl daemon-reload
  sm_info "控制面单元已安装，配置就绪后执行 systemctl enable --now shipmate-buildexecd.service shipmate-broker.service"
}

# ---------------------------------------------------------------------------
# Step 5：内部网络 + PostgreSQL 16 容器 + 三权分立账号
# ---------------------------------------------------------------------------
step_database() {
  sm_step "5/7 内部网络 + PostgreSQL 16 + 三权分立账号"

  if [[ $DRY_RUN == 1 ]]; then
    if [[ $WITH_CONTROLPLANE == 0 ]] && docker network inspect "$DB_NETWORK" >/dev/null 2>&1; then
      printf 'DB: ok    %-20s 内部网络 %s 已存在\n' "network" "$DB_NETWORK"
    else
      plan "docker network create ${DB_NETWORK}（供 app 槽位与 postgres 内部互联，零公网端口）"
    fi
    if [[ $WITH_CONTROLPLANE == 0 ]] && docker_ps_exists "$DB_CONTAINER"; then
      printf 'DB: ok    %-20s PostgreSQL 容器 %s 已存在\n' "container" "$DB_CONTAINER"
    else
      plan "docker run -d --name $DB_CONTAINER --network $DB_NETWORK -v ${DB_VOLUME} ${PG_IMAGE}（不发布任何端口）"
    fi
    plan "幂等初始化 app_rw / app_migrator / app_backup（显式 REVOKE CREATE ON SCHEMA public）"
    return 0
  fi

  if ! docker network inspect "$DB_NETWORK" >/dev/null 2>&1; then
    docker network create "$DB_NETWORK" || sm_fatal 1 "内部网络 $DB_NETWORK 创建失败"
    mark_change "创建内部网络 $DB_NETWORK"
  fi
  if ! docker volume inspect "$DB_VOLUME" >/dev/null 2>&1; then
    docker volume create "$DB_VOLUME" >/dev/null || sm_fatal 1 "数据卷 $DB_VOLUME 创建失败"
    mark_change "创建数据卷 $DB_VOLUME"
  fi
  if ! docker_ps_exists "$DB_CONTAINER"; then
    docker run -d --name "$DB_CONTAINER" \
      --restart unless-stopped \
      --network "$DB_NETWORK" \
      --health-cmd "pg_isready -U postgres -d ${DB_NAME}" \
      --health-interval 5s --health-timeout 3s --health-retries 30 \
      -e POSTGRES_DB="$DB_NAME" \
      -e POSTGRES_USER=postgres \
      -e POSTGRES_PASSWORD_FILE=/run/secrets/db_postgres_admin \
      -v "$DB_VOLUME:/var/lib/postgresql/data" \
      -v "$SECRETS_DIR/db_postgres_admin:/run/secrets/db_postgres_admin:ro" \
      --log-driver local --log-opt max-size=10m --log-opt max-file=3 \
      "$PG_IMAGE" >/dev/null || sm_fatal 1 "PostgreSQL 16 容器启动失败"
    mark_change "启动 PostgreSQL 容器 ${DB_CONTAINER}（网络 ${DB_NETWORK}，零发布端口）"
  fi
  wait_pg_ready "$DB_CONTAINER" || sm_fatal 1 "PostgreSQL 未在 240s 内就绪（docker logs ${DB_CONTAINER}）"

  local published
  published=$(docker inspect -f '{{with .HostConfig.PortBindings}}{{range $p, $b := .}}{{range $b}}{{.HostIp}}:{{.HostPort}} {{end}}{{end}}{{end}}' "$DB_CONTAINER")
  [[ -z ${published// /} ]] || sm_fatal 1 "PostgreSQL 容器出现宿主端口绑定：${published}（数据库严禁公网可达）"

  local rw_pw mig_pw bak_pw admin_pw
  rw_pw=$(cat "$SECRETS_DIR/db_app_password")       || sm_fatal 1 "db_app_password 不可读"
  mig_pw=$(cat "$SECRETS_DIR/db_migrator_password") || sm_fatal 1 "db_migrator_password 不可读"
  bak_pw=$(cat "$SECRETS_DIR/db_backup_password")   || sm_fatal 1 "db_backup_password 不可读"
  admin_pw=$(cat "$SECRETS_DIR/db_postgres_admin")  || sm_fatal 1 "db_postgres_admin 不可读"
  local rw_sq mig_sq bak_sq admin_sq
  rw_sq=$(sm_sql_literal "$rw_pw")
  mig_sq=$(sm_sql_literal "$mig_pw")
  bak_sq=$(sm_sql_literal "$bak_pw")
  admin_sq=$(sm_sql_literal "$admin_pw")

  # 口令指纹只控制 ALTER ROLE，授权在每次自举时独立收敛。
  local fp_file="$ETC_DIR/config/.pg-roles-fingerprint" fp_new
  fp_new=$(printf '%s' "${rw_pw}${mig_pw}${bak_pw}${admin_pw}" | sha256sum | awk '{print $1}')
  if [[ -s $fp_file ]] && [[ $(cat "$fp_file") == "$fp_new" ]]; then
    printf 'DB: ok    三权账号口令已与 secrets 收敛（指纹一致，跳过 ALTER）\n'
  else
    docker exec -i "$DB_CONTAINER" psql -U postgres -d "$DB_NAME" -X -v ON_ERROR_STOP=1 >/dev/null <<SQL \
      || sm_fatal 1 "三权分立账号 SQL 执行失败"
-- 幂等创建 + 口令收敛（口令经 stdin 注入；ALTER ROLE 始终重申，保证与 secrets 目录一致）
DO \$do\$ BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'app_rw') THEN
    CREATE ROLE app_rw LOGIN;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'app_migrator') THEN
    CREATE ROLE app_migrator LOGIN;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'app_backup') THEN
    CREATE ROLE app_backup LOGIN;
  END IF;
END \$do\$;

ALTER ROLE postgres     WITH LOGIN PASSWORD $admin_sq;
ALTER ROLE app_rw       WITH LOGIN PASSWORD $rw_sq;
ALTER ROLE app_migrator WITH LOGIN PASSWORD $mig_sq;
ALTER ROLE app_backup   WITH LOGIN PASSWORD $bak_sq;
SQL
    printf '%s\n' "$fp_new" > "$fp_file.tmp.$$"
    chmod 0600 "$fp_file.tmp.$$"
    mv -f "$fp_file.tmp.$$" "$fp_file"
    mark_change "三权分立账号已收敛（app_rw / app_migrator / app_backup）"
  fi
  docker exec -i "$DB_CONTAINER" psql -U postgres -d "$DB_NAME" -X -v ON_ERROR_STOP=1 >/dev/null <<'SQL' \
    || sm_fatal 1 "数据库角色授权失败"
BEGIN;
-- app_migrator：目标 schema DDL 与 schema_migrations 维护权（PG15+ 默认收回 public.CREATE）
GRANT USAGE, CREATE ON SCHEMA public TO app_migrator;

-- 业务表由对应迁移逐表授权。清除旧版自举给迁移账本和新表的授权。
GRANT USAGE ON SCHEMA public TO app_rw, app_backup;
REVOKE CREATE ON SCHEMA public FROM PUBLIC, app_rw;
ALTER DEFAULT PRIVILEGES FOR ROLE app_migrator IN SCHEMA public
  REVOKE SELECT, INSERT, UPDATE, DELETE ON TABLES FROM app_rw;
ALTER DEFAULT PRIVILEGES FOR ROLE app_migrator IN SCHEMA public
  REVOKE USAGE ON SEQUENCES FROM app_rw;
DO $privileges$ BEGIN
  IF to_regclass('public.schema_migrations') IS NOT NULL THEN
    REVOKE ALL ON TABLE public.schema_migrations FROM app_rw;
  END IF;
END $privileges$;
GRANT pg_read_all_data TO app_backup;
COMMIT;
SQL
}

docker_ps_exists() {
  docker ps -a --format '{{.Names}}' 2>/dev/null | grep -Fxq "$1"
}

wait_pg_ready() {
  local i=0
  while [[ $i -lt 240 ]]; do
    if docker exec "$1" pg_isready -U postgres -d "$DB_NAME" -t 3 >/dev/null 2>&1; then
      return 0
    fi
    sleep 2; i=$((i + 2))
  done
  return 1
}

# ---------------------------------------------------------------------------
# Step 6：systemd 守护注册
# ---------------------------------------------------------------------------
render_timer_unit() {
  case "$1" in
    student-deployer.service) cat <<EOF
# 由 scripts/bootstrap.sh 生成（幂等）
[Unit]
Description=Shipmate student-app Deployer (git pull 蓝绿切流)
After=network-online.target docker.service
Wants=network-online.target

[Service]
Type=oneshot
EnvironmentFile=-${ETC_DIR}/deployer.env
ExecStart=${DEPLOYER_BIN} apply
User=root
Nice=5
EOF
      ;;
    student-deployer.timer) cat <<'EOF'
# 由 scripts/bootstrap.sh 生成（幂等）：轮询间隔 30-60s 抖动窗口
[Unit]
Description=Deployer 定时轮询（30-60s）

[Timer]
OnBootSec=90s
OnUnitActiveSec=45s
RandomizedDelaySec=15s
AccuracySec=5s
Persistent=true

[Install]
WantedBy=timers.target
EOF
      ;;
    student-backup.service) cat <<EOF
# 由 scripts/bootstrap.sh 生成（幂等）
[Unit]
Description=Shipmate production database encrypted backup (app_backup + age)
Wants=network-online.target
After=network-online.target

[Service]
Type=oneshot
Environment=NOTIFIER_CONFIG=${ETC_DIR}/notifier.json NOTIFIER_BIN=${NOTIFIER_BIN}
EnvironmentFile=-${ETC_DIR}/notifier.env
ExecStart=${SCRIPTS_INSTALL_DIR}/backup-db.sh
User=root
Nice=10
IOSchedulingClass=idle
EOF
      ;;
    student-backup.timer) cat <<'EOF'
# 由 scripts/bootstrap.sh 生成（幂等）：每日定时异地加密备份
[Unit]
Description=每日异地加密备份定时器

[Timer]
OnCalendar=*-*-* 03:30:00
RandomizedDelaySec=30min
Persistent=true

[Install]
WantedBy=timers.target
EOF
      ;;
    student-alerts.service) cat <<EOF
[Unit]
Description=Shipmate independent deployer alert delivery
Wants=network-online.target
After=network-online.target

[Service]
Type=oneshot
Environment=NOTIFIER_CONFIG=${ETC_DIR}/notifier.json
EnvironmentFile=-${ETC_DIR}/notifier.env
ExecStart=${NOTIFIER_BIN} drain-deployer --outbox ${STATE_DIR}/alerts.jsonl
User=root
EOF
      ;;
    student-alerts.timer) cat <<'EOF'
[Unit]
Description=Deliver deployment alerts independently of AgentKit

[Timer]
OnBootSec=30s
OnUnitInactiveSec=30s
AccuracySec=5s

[Install]
WantedBy=timers.target
EOF
      ;;
  esac
}

step_timers() {
  sm_step "6/7 守护与定时器注册"

  local units_d=/etc/systemd/system u timer tmp changed_any=0
  local timers=(student-deployer.timer)
  if [[ $PROFILE == postgres-app ]]; then timers+=(student-backup.timer); fi
  timers+=(student-alerts.timer)

  for timer in "${timers[@]}"; do
    for u in "${timer%.timer}.service" "$timer"; do
      if [[ -f $units_d/$u ]] && render_timer_unit "$u" | cmp -s - "$units_d/$u"; then continue; fi
      if [[ $DRY_RUN == 1 ]]; then
        plan "install $units_d/$u"
        continue
      fi
      tmp=$(mktemp "$units_d/.$u.XXXXXX")
      render_timer_unit "$u" > "$tmp"
      chmod 0644 "$tmp"
      mv -f "$tmp" "$units_d/$u"
      mark_change "安装 systemd 单元 $u"
      changed_any=1
    done
  done

  if [[ $DRY_RUN == 1 ]]; then
    plan "systemctl daemon-reload"
    plan "systemctl enable --now ${timers[*]}"
    if [[ -x $DEPLOYER_BIN ]]; then printf 'UNIT: ok    %-18s %s\n' "deployer-bin" "$DEPLOYER_BIN"
    else printf 'UNIT: note  %-18s %s 尚未安装；timer 启用后服务会失败，须管理员安装二进制\n' "deployer-bin" "$DEPLOYER_BIN"; fi
    if [[ -x $NOTIFIER_BIN ]]; then printf 'UNIT: ok    %-18s %s\n' "notifier-bin" "$NOTIFIER_BIN"
    elif [[ $PROFILE == web-stateless ]]; then printf 'UNIT: note  %-18s %s 尚未安装；部署告警保留在 alerts.jsonl\n' "notifier-bin" "$NOTIFIER_BIN"
    else printf 'UNIT: note  %-18s %s 尚未安装；部署告警保留在 alerts.jsonl，备份告警写 alerts-undelivered\n' "notifier-bin" "$NOTIFIER_BIN"; fi
    return 0
  fi

  if [[ $changed_any == 1 ]]; then systemctl daemon-reload; mark_change "systemctl daemon-reload"; fi
  for timer in "${timers[@]}"; do
    if ! systemctl is-enabled --quiet "$timer"; then
      systemctl enable --now "${timers[@]}" || sm_fatal 1 "systemd timer 启用失败"
      mark_change "启用 ${timers[*]}"
      break
    fi
  done

  install_agent_runtime_unit

  [[ -x $NOTIFIER_BIN ]] || sm_warn "notifier 二进制缺失：${NOTIFIER_BIN}（部署告警保留在 outbox）"
  [[ -f $ETC_DIR/notifier.json || -f $ETC_DIR/notifier.env ]] || sm_warn "独立告警待配置：${ETC_DIR}/notifier.json"
}

# Agent 运行时单元：模板来自 student-ops/templates，路径由本机固定值渲染；镜像引用就绪才启用，
# 并且只有在服务保持运行后才算完成。
install_agent_runtime_unit() {
  local unit=student-agent-runtime.service units_d=/etc/systemd/system
  local tmpl=$SELF_DIR/../student-ops/templates/$unit.tmpl
  local rendered image_file=$ETC_DIR/agent-runtime-image has_image=0 changed=0
  if [[ ! -f $tmpl ]]; then
    printf 'UNIT: note  %-18s 模板缺失：%s\n' "agent-runtime" "$tmpl"
    return 0
  fi
  rendered=$(mktemp)
  sed -e "s|@ENV_FILE@|$ETC_DIR/agent-runtime.env|g" \
      -e "s|@IMAGE_FILE@|$image_file|g" \
      -e "s|@STATE_DIR@|$AGENT_STATE_DIR|g" \
      -e "s|@SOCKET_DIR@|$AGENT_SOCKET_DIR|g" \
      -e "s|@AGENT_DIR@|$AGENT_DIR|g" \
      -e "s|@SECRETS_DIR@|$SECRETS_DIR|g" "$tmpl" > "$rendered"

  [[ -f $image_file ]] && grep -q '^SHIPMATE_AGENT_IMAGE=..*' "$image_file" && has_image=1
  if [[ $DRY_RUN == 1 ]]; then
    [[ -f $units_d/$unit ]] && cmp -s "$rendered" "$units_d/$unit" || plan "install $units_d/$unit"
    if [[ $has_image == 1 ]]; then plan "systemctl enable --now $unit（并确认保持运行）"
    else printf 'UNIT: note  %-18s 镜像引用未就绪（%s），单元安装后不启用\n' "agent-runtime" "$image_file"; fi
    rm -f "$rendered"
    return 0
  fi
  if [[ ! -f $units_d/$unit ]] || ! cmp -s "$rendered" "$units_d/$unit"; then
    install -m 0644 "$rendered" "$units_d/$unit"
    mark_change "安装 systemd 单元 $unit"
    changed=1
  fi
  rm -f "$rendered"
  if [[ $has_image == 0 ]]; then
    printf 'UNIT: note  %-18s 镜像引用未就绪（%s），单元已安装、未启用\n' "agent-runtime" "$image_file"
    return 0
  fi
  if [[ $changed == 0 ]] && systemctl is-enabled --quiet "$unit" && systemctl is-active --quiet "$unit"; then
    : # 已启用且在运行，零变更
  else
    [[ $changed == 0 ]] || { systemctl daemon-reload; mark_change "systemctl daemon-reload"; }
    systemctl enable --now "$unit" || sm_fatal 1 "student-agent-runtime.service 启用失败（journalctl -u $unit）"
    [[ $changed == 0 ]] || systemctl restart "$unit"
    mark_change "启用 student-agent-runtime.service"
  fi
  wait_agent_runtime_running
}

# wait_agent_runtime_running：Type=simple 的进程启动后即视为 active，崩溃重启循环要过一会儿才显形，
# 所以先等到 active，再观察 12s（覆盖 5s 的重启间隔）：期间必须保持 active，且自动重启计数没有增加。
wait_agent_runtime_running() {
  local unit=student-agent-runtime.service i=0 before
  before=$(systemctl show -p NRestarts --value "$unit")
  until systemctl is-active --quiet "$unit"; do
    i=$((i + 1))
    [[ $i -lt 15 ]] || sm_fatal 1 "student-agent-runtime.service 未能启动（journalctl -u $unit）"
    sleep 1
  done
  sleep 12
  if ! systemctl is-active --quiet "$unit" \
      || [[ $(systemctl show -p NRestarts --value "$unit") != "$before" ]]; then
    sm_fatal 1 "student-agent-runtime.service 未能保持运行（journalctl -u $unit；常见原因：agent-runtime.env 或 /etc/student-app/agent-runtime 下的输入不完整）"
  fi
  printf 'UNIT: ok    %-18s %s\n' "agent-runtime" "自托管 Agent 运行时在运行（127.0.0.1:9100）"
}

# ---------------------------------------------------------------------------
# Step 7：防火墙与端口暴露审计
# ---------------------------------------------------------------------------
step_firewall() {
  sm_step "7/7 防火墙与端口暴露审计"

  if [[ $DRY_RUN == 1 ]]; then
    if command -v ss >/dev/null 2>&1; then
      audit_public_listeners
    else
      printf 'AUDIT: note  ss 不可用（非 Linux 宿主：跳过监听端口审计；正式执行必检）\n'
    fi
    if command -v ufw >/dev/null 2>&1; then
      plan "ufw：放行 ${ADMIN_SSH_PORTS}/tcp（limit）、80/tcp、443/tcp 并确保启用"
    else
      printf 'AUDIT: note  ufw 不可用（依赖云安全组；正式执行将单独报告）\n'
    fi
    return 0
  fi

  # 沙箱受控出口链路：buildexecd 在宿主侧建 veth（sbxE*），沙箱经该链路访问
  # 宿主侧白名单代理。ufw 默认 deny incoming 会丢弃这类回环流量，表现为沙箱内
  # 访问白名单源超时（SEC05/SEC07 正向对照失败）。规则加在 ufw 前置链，先于
  # 默认拒绝生效；重复执行幂等。
  if command -v ufw >/dev/null 2>&1 && [[ -f /etc/ufw/before.rules ]]; then
    if ! grep -q 'sbxE+' /etc/ufw/before.rules 2>/dev/null; then
      if [[ $DRY_RUN == 1 ]]; then
        plan "ufw 放行沙箱受控出口接口 sbxE+（before.rules 前置链）"
      else
        cp -n /etc/ufw/before.rules /etc/ufw/before.rules.shipmate.bak 2>/dev/null || true
        sed -i '/^# End required lines/i # 沙箱受控出口链路（buildexecd veth）：允许沙箱到宿主白名单代理的回环流量\n-A ufw-before-input -i sbxE+ -j ACCEPT' /etc/ufw/before.rules
        grep -q 'sbxE+' /etc/ufw/before.rules \
          || sm_fatal 1 "before.rules 插入 sbxE+ 规则失败（写入后复核未命中）"
        ufw reload || sm_fatal 1 "ufw reload 失败（before.rules 语法或加载错误）"
        mark_change "ufw 放行 sbxE+ 接口"
      fi
    fi
  fi

  local violations
  violations=$(audit_public_listeners | grep -F 'PORT-SCAN: FAIL' || true)
  if [[ -n $violations ]]; then
    printf '%s\n' "$violations"
    sm_fatal 1 "存在超额公网监听端口（仅允许 80/443/${ADMIN_SSH_PORTS}）"
  fi
  printf 'PORT-SCAN: ok    公网监听端口满足白名单（80/443/%s）：数据库与 18080/18081 未公网暴露\n' "$ADMIN_SSH_PORTS"

  if command -v ufw >/dev/null 2>&1; then
    ensure_ufw_rules
    ensure_docker_user_audit
  else
    printf 'UFW: note  宿主未安装 ufw：依赖云安全组实现仅 80/443/SSH 对外\n'
  fi
}

ensure_ufw_rules() {
  local p
  IFS=',' read -ra ADMIN_PORTS_A <<< "$ADMIN_SSH_PORTS"
  for p in "${ADMIN_PORTS_A[@]}"; do
    if ! ufw status | grep -Eq "^${p}/tcp.*LIMIT"; then
      ufw limit "$p/tcp" >/dev/null || sm_fatal 1 "ufw limit ${p}/tcp 失败"
      mark_change "ufw limit $p/tcp（受限管理 SSH）"
    fi
  done
  if ! ufw status | grep -Eq '^80/tcp'; then
    ufw allow 80/tcp >/dev/null || sm_fatal 1 "ufw allow 80/tcp 失败"
    mark_change "ufw allow 80/tcp"
  fi
  if ! ufw status | grep -Eq '^443/tcp'; then
    ufw allow 443/tcp >/dev/null || sm_fatal 1 "ufw allow 443/tcp 失败"
    mark_change "ufw allow 443/tcp"
  fi
  if [[ $ENABLE_UFW == 1 ]]; then
    if ! ufw status | grep -q 'Status: active'; then
      ufw --force enable >/dev/null || sm_fatal 1 "ufw enable 失败"
      mark_change "ufw enable（放行集就绪后启用）"
    fi
    ufw status verbose | head -8 | sed 's/^/UFW: /'
  else
    printf 'UFW: note  ENABLE_UFW=0：依赖云安全组放行边界，未启用主机 ufw\n'
  fi
}

ensure_docker_user_audit() {
  local out
  out=$(iptables -S DOCKER-USER 2>/dev/null) || { printf 'DOCKER-USER: note 链不存在（无发布端口场景正常）\n'; return 0; }
  printf '%s\n' "$out" | sed 's/^/DOCKER-USER: /'
  if printf '%s\n' "$out" | grep -qE -- '--dport (5432|18080|18081)'; then
    sm_fatal 1 "DOCKER-USER 链存在数据库/槽位端口规则（5432/18080/18081 严禁公网可达）"
  fi
}

audit_public_listeners() { # 审计非环回监听端口：白名单 80/443/受限管理 SSH；违规行输出 stdout
  local admin_ports="$ADMIN_SSH_PORTS"
  local raw line port allowed p violations=0
  raw=$(ss -H -lnt 2>/dev/null | awk '{print $4}')
  while IFS= read -r line; do
    [[ -n $line ]] || continue
    ip_only=${line%%:*}
    case "$ip_only" in
      127.*|\[::1\]|::1|localhost) continue ;;   # 环回监听（127.0.0.0/8 全段，含 systemd-resolved stub 与槽位 127.0.0.1:18080/18081）
    esac
    port=${line##*:}
    port=${port%%[!0-9]*}
    [[ $port =~ ^[0-9]+$ ]] || continue
    allowed=0
    for p in 80 443 $admin_ports; do
      [[ $port == "$p" ]] && allowed=1
    done
    if [[ $allowed == 0 ]]; then
      printf 'PORT-SCAN: FAIL  %-14s 非环回监听且不在白名单（80/443/受限 SSH 之外）\n' "$line"
      violations=$((violations + 1))
    fi
  done <<LISTEN_END
$raw
LISTEN_END
  if [[ $violations == 0 ]]; then
    printf 'PORT-SCAN: ok    非环回监听端口均在白名单（80/443/%s）；数据库与 18080/18081 未公网暴露\n' "$admin_ports"
  fi
  return 0
}

# ---------------------------------------------------------------------------
# 主流程
# ---------------------------------------------------------------------------
main() {
  while (( $# )); do
    case "$1" in
      --dry-run) DRY_RUN=1 ;;
      --with-controlplane) WITH_CONTROLPLANE=1 ;;
      --profile|--mode|--app-repo|--preset)
        [[ $# -ge 2 && -n $2 ]] || sm_fatal 2 "$1 缺少参数"
        case "$1" in
          --profile)
            [[ $2 == postgres-app || $2 == web-stateless ]] || sm_fatal 2 "--profile 仅支持 postgres-app 或 web-stateless"
            PROFILE=$2 ;;
          --mode)
            [[ $2 == team || $2 == solo ]] || sm_fatal 2 "--mode 仅支持 team 或 solo"
            MODE=$2 ;;
          --app-repo)
            [[ $2 =~ ^[a-zA-Z0-9][a-zA-Z0-9-]*/[a-zA-Z0-9_.-]+$ && $2 != */. && $2 != */.. ]] || sm_fatal 2 "--app-repo 需要 owner/name"
            APP_REPO=$2 ;;
          --preset)
            [[ $2 =~ ^[a-z0-9][a-z0-9_-]{0,63}$ ]] || sm_fatal 2 "--preset 名称非法"
            PRESET=$2 ;;
        esac
        shift ;;
      -h|--help)
        printf '%s\n' 'bootstrap.sh [--dry-run] [--profile postgres-app|web-stateless] [--mode team|solo]' \
          '             [--with-controlplane] [--app-repo owner/name] [--preset name]'
        sed -n '2,42p' "$0" | sed 's/^#\{1\}//'
        exit 0 ;;
      *) sm_fatal 2 "未知参数（见 --help）" ;;
    esac
    shift
  done
  if [[ -z $PRESET ]]; then
    if [[ $PROFILE == web-stateless ]]; then PRESET=web-generic; else PRESET=student-app; fi
  fi

  if [[ $DRY_RUN == 1 ]]; then
    printf '=== bootstrap dry-run plan @ %s (host: %s) ===\n' "$(sm_iso_now)" "$(uname -srm)"
  else
    sm_info "bootstrap 正式执行 @ $(sm_iso_now)"
  fi

  # 定时备份与发布门禁共用这份脚本。升级前先检查已有宿主策略，避免覆盖获批版本。
  if [[ $PROFILE == postgres-app && -f $ETC_DIR/host-policy.json && -f $SELF_DIR/backup-db.sh ]]; then
    python3 -B - "$ETC_DIR/host-policy.json" "$SELF_DIR/backup-db.sh" <<'PY' || sm_fatal 1 "备份脚本预检失败，未变更宿主"
import hashlib
import json
import pathlib
import sys

policy, script = map(pathlib.Path, sys.argv[1:])
config = json.loads(policy.read_text(encoding="utf-8"))
if config.get("app_profile") == "web-stateless":
    sys.exit(0)
pins = config["ops_scripts_sha256"]
if "scripts/backup-db.sh" in pins:
    digest = hashlib.sha256(script.read_bytes()).hexdigest()
    if pins["scripts/backup-db.sh"] != digest:
        sys.exit(f"backup-db.sh SHA256 {digest} 与 host-policy.json 不符，请使用获批的脚本版本")
PY
  fi
  step_preflight_net
  step_preflight
  step_network
  step_components
  step_dirs_secrets
  ensure_buildexecd_account
  if [[ $WITH_CONTROLPLANE == 1 ]]; then step_controlplane; fi
  if [[ $PROFILE == web-stateless ]]; then
    printf 'DB: skip  app_profile=web-stateless（无 PostgreSQL 依赖）\n'
  else
    step_database
  fi
  step_timers
  step_firewall

  if [[ $DRY_RUN == 1 ]]; then
    printf '=== DRY-RUN: 计划完成（零写入副作用）；预检未达标项=%d ===\n' "$PREFLIGHT_FAILS"
    exit 0
  fi
  printf 'BOOTSTRAP: ok 全部步骤收敛（host=%s changes=%d；重复执行幂等，changes 应为 0）\n' "$(hostname)" "$CHANGES"
  exit 0
}

main "$@"
