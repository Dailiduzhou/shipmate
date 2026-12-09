#!/bin/bash
# 构建并推送 AgentKit 运行时探针镜像。
# 依赖：已 docker login hub.kce.ksyun.com；观测配置从环境变量读取，不进仓库。
#
#   export LANGFUSE_HOST=https://trace-online.agent.kspmas.ksyun.com
#   export LANGFUSE_PUBLIC_KEY=pk-lf-...
#   export LANGFUSE_SECRET_KEY=sk-lf-...
#   ./build-and-push.sh v4
set -euo pipefail
cd "$(dirname "$0")"
TAG=${1:?用法: build-and-push.sh <tag>}
PREFIX=${2:-hub.kce.ksyun.com/shipmate/agentkit-probe}

: "${LANGFUSE_HOST:?需要 LANGFUSE_HOST}"
: "${LANGFUSE_PUBLIC_KEY:?需要 LANGFUSE_PUBLIC_KEY}"
: "${LANGFUSE_SECRET_KEY:?需要 LANGFUSE_SECRET_KEY}"

docker build --platform linux/amd64 -t "$PREFIX:$TAG" \
  --build-arg PROBE_VERSION="$TAG" \
  --build-arg LANGFUSE_HOST="$LANGFUSE_HOST" \
  --build-arg LANGFUSE_PUBLIC_KEY="$LANGFUSE_PUBLIC_KEY" \
  --build-arg LANGFUSE_SECRET_KEY="$LANGFUSE_SECRET_KEY" .
docker push "$PREFIX:$TAG"
echo "pushed $PREFIX:$TAG"
