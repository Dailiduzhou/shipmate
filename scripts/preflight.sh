#!/usr/bin/env bash
# preflight.sh — bootstrap 前置网络前提探测（由 scripts/bootstrap.sh 在真实执行路径调用）。
#
# 探测五条网络前提：go.dev / github.com / proxy.golang.org /
# registry-1.docker.io / api.github.com。直连不通时自动试镜像并复测，
# 结果逐项打印为表（一行一项：名称 / 结果 / 走的路径）。
# 任一关键项"直连与降级均不通"即 exit 1（bootstrap 会 sm_fatal 中止）。
#
# 用法：
#   scripts/preflight.sh                # 完整探测（bootstrap 真实执行路径）
# 显式跳过由 bootstrap 处理：SHIPMATE_SKIP_PREFLIGHT=1 时不调用本脚本。
#
# 约束：单项探测超时 <=8s（PROBE_TIMEOUT_S 可覆盖）；总耗时上限 60s；
#       零写入副作用（仅 curl 探测，不产生任何文件）。

set -euo pipefail

PROBE_TIMEOUT_S=${PROBE_TIMEOUT_S:-8}
BUDGET_S=60
START_TS=$(date +%s)
# 与 bootstrap.sh 的 DOCKER_MIRRORS 默认值保持一致
DOCKER_MIRRORS=${DOCKER_MIRRORS:-"https://docker.m.daocloud.io https://docker.1ms.run"}

probe() { # probe <url> <ok-status-regex>：单项探测，剩余预算递减，返回 0 可达
  local url=$1 ok=$2 code now elapsed remaining
  now=$(date +%s); elapsed=$((now - START_TS)); remaining=$((BUDGET_S - elapsed))
  (( remaining > PROBE_TIMEOUT_S )) && remaining=$PROBE_TIMEOUT_S
  (( remaining > 0 )) || return 1
  code=$(curl -so /dev/null -w '%{http_code}' --max-time "$remaining" "$url" 2>/dev/null) || code=000
  [[ $code =~ ^($ok)$ ]]
}

probe_mirror() { # probe_mirror <name> <url> <ok-regex> [mirror-url...]：直连不通时逐个试镜像
  local name=$1 url=$2 ok=$3 m
  if probe "$url" "$ok"; then
    printf 'NET-PREFLIGHT: %-18s OK    direct\n' "$name"
    return 0
  fi
  shift 3
  for m in "$@"; do
    if probe "$m" '200|301|302|401|403|404'; then
      printf 'NET-PREFLIGHT: %-18s OK    mirror=%s\n' "$name" "$m"
      return 0
    fi
  done
  printf 'NET-PREFLIGHT: %-18s FAIL  direct+mirror\n' "$name"
  return 1
}

fail=0
probe_mirror "go.dev"            "https://go.dev/"                    '200|301|302' \
  "https://mirrors.aliyun.com/golang/" || fail=1
probe_mirror "github.com"        "https://github.com/"                '200|301|302' \
  "https://ghfast.top/" || fail=1
probe_mirror "proxy.golang.org"  "https://proxy.golang.org/"          '200|301|302' \
  "https://goproxy.cn/" || fail=1
# registry-1.docker.io 降级为 Docker 镜像站（bootstrap 同款候选，逐个试）
probe_mirror "registry-1.docker.io" "https://registry-1.docker.io/v2/" '200|401' \
  $DOCKER_MIRRORS || fail=1
# api.github.com 无标准镜像（Deployer 审批链反查依赖），直连不通即失败
probe_mirror "api.github.com"    "https://api.github.com/"            '200|301|302' || fail=1

if [[ $fail == 0 ]]; then
  printf 'NET-PREFLIGHT: summary OK\n'
  exit 0
fi
printf 'NET-PREFLIGHT: summary FAIL（见上表；bootstrap 将中止）\n'
exit 1
