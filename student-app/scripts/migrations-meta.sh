#!/usr/bin/env bash
# migrations-meta.sh — 迁移目录元数据的规范化计算工具。
#
# 输出两行（供 Makefile 与 CI 消费；空目录最高版本输出 0）：
#   <migrations_tree_sha256>
#   <highest_migration_version>
#
# 树哈希算法与 internal/migration.TreeSHA256 完全一致（Go 单测金样互锁）：
#   对目录内全部 *.up.sql 按文件名升序，逐行拼接
#     sha256(文件内容).hex + "  " + 文件名 + "\n"
#   再对拼接结果整体取 SHA256；空目录即 sha256("")。
#
# 用法: migrations-meta.sh [DIR]   （默认 ./migrations）
set -euo pipefail

dir="${1:-migrations}"
if [[ ! -d "$dir" ]]; then
  echo "migrations-meta.sh: directory not found: $dir" >&2
  exit 2
fi

# 1) 出现任何非 .up.sql 的 .sql 文件立即拒止（expand-only 铁律，与二进制校验一致）。
while IFS= read -r -d '' f; do
  if [[ "$f" == *.sql && "$f" != *.up.sql ]]; then
    echo "migrations-meta.sh: expand-only violation: $f" >&2
    exit 3
  fi
done < <(find "$dir" -maxdepth 1 -type f -name '*.sql' -print0)

# 2) 树哈希：文件名升序，每行 "sha256(内容)  文件名"，整体再 sha256。
tree="$(
  find "$dir" -maxdepth 1 -type f -name '*.up.sql' -print0 \
    | sort -z \
    | while IFS= read -r -d '' f; do
        h="$(sha256sum "$f" | awk '{print $1}')"
        base="$(basename "$f")"
        printf '%s  %s\n' "$h" "$base"
      done \
    | sha256sum | awk '{print $1}'
)"

# 3) 最高版本号（四数字段；空目录为 0）。
highest=0
while IFS= read -r -d '' f; do
  base="$(basename "$f")"
  v="${base:0:4}"
  if [[ "$v" =~ ^[0-9]{4}$ ]]; then
    v10=$((10#$v))
    (( v10 > highest )) && highest=$v10
  fi
done < <(find "$dir" -maxdepth 1 -type f -name '*.up.sql' -print0)

echo "$tree"
echo "$highest"
