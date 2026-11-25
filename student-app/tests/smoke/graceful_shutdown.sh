#!/usr/bin/env bash
# graceful_shutdown.sh — SIGTERM 优雅退出契约验收（make smoke 的第二步）。
#
# 契约（student-app/AGENTS.md 二.1）：
#   收到 SIGTERM -> 立即 draining=true（/readyz 瞬变 503）
#   -> 等待 3s 反向代理摘流窗口
#   -> http.Server.Shutdown(22s) 排空在途请求
#   -> 关闭 pgxpool 正常退出（容器退出码 0）。
#
# 用法: graceful_shutdown.sh [APP_PORT]   （默认 18080；compose 项目名 student-app-dev）
set -euo pipefail

port="${1:-18080}"
base="http://127.0.0.1:${port}"
compose="docker compose -f compose.dev.yaml"

echo "== pre-assert /readyz is 200 =="
i=0
while ! curl -fsS --max-time 2 "${base}/readyz" >/dev/null 2>&1; do
  i=$((i+1))
  if [ "$i" -ge 15 ]; then
    echo "FATAL: app not ready before shutdown test" >&2
    exit 1
  fi
  sleep 1
done

# 后台发起 docker compose stop（向 init(tini) -> app 进程投递 SIGTERM；40s 超时 > 3+22s 契约窗口）。
stop_tmp="$(mktemp)"
${compose} stop -t 40 app >"${stop_tmp}" 2>&1 &
stop_pid=$!

echo "== drain window: /readyz must flip to 503 within 3s =="
saw_503=0
deadline=$((SECONDS + 8))
while [ "$SECONDS" -lt "$deadline" ]; do
  code="$(curl -s -o /dev/null -w '%{http_code}' --max-time 1 "${base}/readyz" || true)"
  if [ "$code" = "503" ]; then
    saw_503=1
    echo "readyz=503 observed (draining flag active)"
    break
  fi
  # 连接被拒 = 已完成退出（3s 窗口未捕获则视为失败，因为契约要求瞬变 503）。
  if [ "$code" = "000" ]; then
    break
  fi
  sleep 0.1
done

wait "${stop_pid}" || { cat "${stop_tmp}" >&2; exit 1; }
rm -f "${stop_tmp}"

if [ "${saw_503}" -ne 1 ]; then
  echo "FATAL: /readyz never returned 503 during the 3s drain window" >&2
  exit 1
fi

echo "== assert container exit code 0 =="
ctr="$(${compose} ps -aq app | head -n1)"
exit_code="$(docker inspect -f '{{.State.ExitCode}}' "${ctr}")"
if [ "${exit_code}" != "0" ]; then
  echo "FATAL: container exit code = ${exit_code}, want 0 (graceful)" >&2
  docker logs "${ctr}" | tail -20 >&2 || true
  exit 1
fi

echo "== assert shutdown log sequence =="
logs="$(docker logs "${ctr}" 2>&1 || true)"
# draining 事件在 SIGTERM 之后立即出现；shutdown_complete 为最后一步。
echo "${logs}" | grep -q '"draining set"' || { echo "FATAL: 'draining set' event missing" >&2; exit 1; }
echo "${logs}" | grep -q 'shutdown_complete' || { echo "FATAL: 'shutdown_complete' event missing" >&2; exit 1; }
if echo "${logs}" | grep -q '"password"'; then
  echo "FATAL: password-shaped leak in logs" >&2
  exit 1
fi

echo "graceful_shutdown: PASS (503 seen, exit 0, drain + shutdown events logged)"
