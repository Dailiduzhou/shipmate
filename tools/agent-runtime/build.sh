#!/usr/bin/env bash
# 构建 Agent 运行时镜像（自托管与云托管共用）。用法：build.sh <image:tag>
set -euo pipefail

IMAGE=${1:?用法: build.sh <image:tag>}
ROOT=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)

docker build -f "$ROOT/tools/agent-runtime/Dockerfile" -t "$IMAGE" "$ROOT"
echo "已构建 $IMAGE（image id: $(docker image inspect -f '{{.Id}}' "$IMAGE")）"
