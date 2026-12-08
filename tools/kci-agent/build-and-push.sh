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

docker build --build-arg BRIDGE_URL="$BRIDGE_URL" --build-arg AGENT_TOKEN="$AGENT_TOKEN" -t "$PREFIX:$TAG" "$HERE"
docker push "$PREFIX:$TAG"
echo "已推送 $PREFIX:$TAG"
echo "下一步：控制台「沙箱模板 → 自定义工具」把镜像改成该 tag，记下模板 ID 填入 bridge.env 的 KCI_TEMPLATE_ID"
