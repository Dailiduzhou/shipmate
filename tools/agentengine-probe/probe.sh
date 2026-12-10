#!/bin/bash
# AgentEngine 控制面能力探测（只读）：把「平台有没有托管 checkpoint / 观测查询」这件事做成可复跑脚本，
# 避免结论只停留在文档文字。
#
# 用法：
#   KSYUN_ACCESS_KEY=... KSYUN_SECRET_KEY=... KSYUN_ACCOUNT_ID=... \
#   AGENT_ID=ar-xxxx ./probe.sh [--region cn-beijing-6]
#
# 依赖：python3 + ksadk（agentengine CLI 所在环境即可，脚本用它的 SDK 客户端签名）。
set -euo pipefail
REGION=${REGION:-cn-beijing-6}
AGENT_ID=${AGENT_ID:-}
PY=${PY:-python3}

if [ -z "${KSYUN_ACCESS_KEY:-}" ] || [ -z "${KSYUN_SECRET_KEY:-}" ]; then
  echo "需要 KSYUN_ACCESS_KEY / KSYUN_SECRET_KEY" >&2
  exit 2
fi

"$PY" - "$REGION" "$AGENT_ID" <<'PY'
import json
import os
import sys

from ksadk.api.client import AgentEngineClient

region, agent_id = sys.argv[1], sys.argv[2]
base_url = os.environ.get("AGENTENGINE_SERVER_URL", "https://aicp.api.ksyun.com")
cli = AgentEngineClient(
    base_url=base_url,
    region=region,
    access_key=os.environ["KSYUN_ACCESS_KEY"],
    secret_key=os.environ["KSYUN_SECRET_KEY"],
    allow_env_fallback=False,
)

ACTIONS = [
    "DescribeAgentCheckpoints", "ListCheckpoints", "DescribeCheckpoints",
    "ResumeAgent", "GetAgentCheckpoint",
    "GetAgentObservability", "DescribeAgentMetrics", "ListObservabilityProjects",
    "GetAgentTrace", "ListAgentTraces",
    # 会话侧接口（存在且可用，用于核对 checkpoint / 会话能力）
    "ListSessionCheckpoints", "ResumeRun", "ListSessionMessages", "GetSession",
]

results = {}
for action in ACTIONS:
    body = {"AgentId": agent_id} if agent_id else {}
    try:
        cli._request("POST", "/" + action, body)
        results[action] = "accepted"
    except Exception as exc:  # 记录返回码/文案，不做断言
        msg = str(exc).split("Server API Error")[-1].strip()
        results[action] = msg[:120]

print(json.dumps({"region": region, "base_url": base_url, "agent_id": agent_id,
                  "actions": results}, ensure_ascii=False, indent=1))
rejected = [a for a, v in results.items() if v != "accepted"]
print(f"\n# {len(rejected)}/{len(ACTIONS)} 个动作不可用（返回不合法/无权）", file=sys.stderr)
PY
