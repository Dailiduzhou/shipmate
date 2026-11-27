#!/usr/bin/env bash
# dev-secrets-init.sh — 为本地 compose 栈生成"仅本地占位"秘密文件。
#
# 生产等价物由 scripts/bootstrap.sh 以 0700 root:root 目录 + 0400 10001:10001 文件
# 落盘；本地开发使用 trust 认证，文件内容只要非空合法即可。
# 生成值具备密码学随机性（不作为任何环境真实凭据），路径 secrets/ 已被 .gitignore 忽略。
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
dest="$root/secrets"
mkdir -p "$dest"
chmod 755 "$dest"

gen() { # 生成 44 字符 base64 随机串（>= 本工具 8 字节门槛）
  head -c 32 /dev/urandom | base64 | tr -d '\n'
}

ensure() {
  local file="$dest/$1"
  if [[ ! -s "$file" ]]; then
    printf 'local-dev-%s\n' "$(gen)" >"$file"
    echo "dev-secrets-init: generated $file"
  else
    echo "dev-secrets-init: keep existing $file"
  fi
  # 本地 compose 的 migrate/serve 均以 uid 10001 读取占位秘密。
  chmod 444 "$file"
}

ensure db_app_password
ensure db_migrator_password
