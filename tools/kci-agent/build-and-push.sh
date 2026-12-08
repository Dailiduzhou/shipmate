#!/usr/bin/env bash
# 构建并推送沙箱反向 agent 镜像。
# 用法：build-and-push.sh [tag] [registry_prefix]
# 依赖：本机已 docker login <registry>。
set -euo pipefail

TAG=${1:?用法: build-and-push.sh <tag> [registry_prefix]}
PREFIX=${2:-hub.kce.ksyun.com/shipmate/kci-agent}
BRIDGE_URL=${BRIDGE_URL:?请先设置 BRIDGE_URL}
AGENT_TOKEN=${AGENT_TOKEN:?请先设置 AGENT_TOKEN}
HERE=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)

docker build \
  --build-arg BRIDGE_URL="$BRIDGE_URL" \
  --build-arg AGENT_TOKEN="$AGENT_TOKEN" \
  --build-arg AGENT_VERSION="$TAG" \
  -t "$PREFIX:$TAG" "$HERE"
docker push "$PREFIX:$TAG"
echo "已推送 $PREFIX:$TAG"
echo "模板固定 kci-agent:latest 时无需改控制台；用独立 tag 才需要把模板指向它"
