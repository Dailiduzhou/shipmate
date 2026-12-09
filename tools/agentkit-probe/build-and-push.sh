#!/bin/bash
# 构建并推送 AgentKit 运行时探针镜像。
# 依赖：本机已 docker login hub.kce.ksyun.com（ks 上已登录）。
set -euo pipefail
cd "$(dirname "$0")"
TAG=${1:?用法: build-and-push.sh <tag>}
PREFIX=${2:-hub.kce.ksyun.com/shipmate/agentkit-probe}
docker build --platform linux/amd64 -t "$PREFIX:$TAG" --build-arg PROBE_VERSION="$TAG" .
docker push "$PREFIX:$TAG"
echo "pushed $PREFIX:$TAG"
