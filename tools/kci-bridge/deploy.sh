#!/usr/bin/env bash
# 部署 KCI 桥：Docker 宿主（ks / 任意有 docker 的机器）一键起停。
# 用法：deploy.sh {docker|native} [start|stop|restart|status]
#   docker  容器方式，需 DOCKER_IMAGE（默认 hub.kce.ksyun.com/shipmate/kci-bridge:v12）
#   native  venv 直跑（mac 无 docker 时用），需 python3.10+ 与已装依赖
set -euo pipefail

MODE=${1:-docker}
ACTION=${2:-start}
HERE=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
ENV_FILE=${ENV_FILE:-/etc/kci-bridge/bridge.env}
IMAGE=${DOCKER_IMAGE:-hub.kce.ksyun.com/shipmate/kci-bridge:latest}
PORT=${BRIDGE_PORT:-8080}
NAME=kci-bridge

need_env() {
  if [ -f "$ENV_FILE" ]; then
    echo "使用配置文件 $ENV_FILE"
  else
    echo "缺少 $ENV_FILE（需 BRIDGE_TOKEN / KCI_TEMPLATE_ID / KCI_API_KEY，权限 600）" >&2
    exit 1
  fi
}

case "$MODE" in
  docker)
    command -v docker >/dev/null || { echo "未找到 docker" >&2; exit 1; }
    case "$ACTION" in
      start)
        need_env
        docker rm -f "$NAME" >/dev/null 2>&1 || true
        docker run -d --name "$NAME" --restart unless-stopped \
          -p "${PORT}:8000" --env-file "$ENV_FILE" "$IMAGE"
        ;;
      stop) docker rm -f "$NAME" >/dev/null 2>&1 || true ;;
      restart)
        "$0" docker stop
        "$0" docker start
        ;;
      status) docker ps --filter "name=$NAME" --format '{{.Status}}' ;;
      *) echo "未知动作 $ACTION" >&2; exit 1 ;;
    esac
    ;;
  native)
    case "$ACTION" in
      start)
        need_env
        set -a
        # shellcheck disable=SC1090
        . "$ENV_FILE"
        set +a
        VENV=${VENV:-$HERE/.venv}
        [ -d "$VENV" ] || python3 -m venv "$VENV"
        "$VENV/bin/pip" install -q -r "$HERE/requirements.txt"
        PORT="$PORT" nohup "$VENV/bin/python" "$HERE/bridge.py" >"${LOG:-$HERE/bridge.log}" 2>&1 &
        echo "已启动 pid=$!"
        ;;
      stop) pkill -f "python .*bridge.py" || true ;;
      restart) "$0" native stop; sleep 1; "$0" native start ;;
      status) pgrep -af "python .*bridge.py" || echo "未运行" ;;
      *) echo "未知动作 $ACTION" >&2; exit 1 ;;
    esac
    ;;
  *) echo "用法：$0 {docker|native} {start|stop|restart|status}" >&2; exit 1 ;;
esac
