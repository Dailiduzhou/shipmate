#!/usr/bin/env bash
set -euo pipefail

if [[ $# -ne 1 || ${1-} != --dry-run ]]; then
  printf '%s\n' '用法: bootstrap.sh --dry-run（正式宿主安装尚未实现）' >&2
  exit 2
fi

printf '%s\n' \
  '自举计划（未执行任何变更）' \
  '1. 检查 Ubuntu LTS 版本、资源余量与时钟同步。' \
  '2. 核验 DNS、镜像源与 GitHub API 连通性。' \
  '3. 安装 Docker Engine、Compose v2、age 与 Caddy。' \
  '4. 安装固定模板，配置秘密文件权限及 PostgreSQL 三类最小权限账号。' \
  '5. 配置部署和备份定时器，核验公网只开放 HTTP、HTTPS 与受限 SSH。'
