# Agent 运行时镜像：自托管（systemd 单元以容器运行）与星源云托管（AgentEngine Container
# 部署）共用同一份产物，后端只由环境变量选择（agent/adapters/runtime_host.py）。
# 构建上下文为仓库根目录：docker build -f tools/agent-runtime/Dockerfile .
ARG BASE=python:3.12-slim@sha256:5b5fe805d367f8f5a359ded6ab2652b7f9a206453ee6ee789c0045ba6ec15016

FROM ${BASE} AS build
ENV PIP_DISABLE_PIP_VERSION_CHECK=1 PIP_NO_CACHE_DIR=1
RUN python -m venv /opt/venv
COPY tools/agent-runtime/requirements.txt /tmp/requirements.txt
RUN /opt/venv/bin/pip install -i https://pypi.tuna.tsinghua.edu.cn/simple -r /tmp/requirements.txt

FROM ${BASE}
ENV PYTHONUNBUFFERED=1 PYTHONDONTWRITEBYTECODE=1 PATH=/opt/venv/bin:$PATH
COPY --from=build /opt/venv /opt/venv
WORKDIR /app
COPY agent ./agent
USER 10001:10001
CMD ["python", "-m", "agent.adapters.runtime_host"]
