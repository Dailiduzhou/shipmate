FROM python:3.12-slim
ARG BRIDGE_URL=""
ARG AGENT_TOKEN=""
ARG AGENT_VERSION="dev"
# dev(1000) 是任务执行身份，也是探针断言的 uid；agent 本体以 root 起，
# 才能用 setpriv 降到 1000——0->1000 的转换由内核清空 cap，任务无法升回。
RUN apt-get update \
 && apt-get install -y --no-install-recommends util-linux \
 && rm -rf /var/lib/apt/lists/* \
 && groupadd -g 1000 dev && useradd -u 1000 -g 1000 -m -d /home/dev -s /bin/sh dev
WORKDIR /app
COPY requirements.txt .
RUN pip install --no-cache-dir -i https://pypi.tuna.tsinghua.edu.cn/simple -r requirements.txt
COPY agent.py .
ENV PYTHONDONTWRITEBYTECODE=1 \
    HOME=/home/dev \
    TASK_UID=1000 \
    TASK_GID=1000 \
    BRIDGE_URL=${BRIDGE_URL} \
    AGENT_TOKEN=${AGENT_TOKEN} \
    AGENT_VERSION=${AGENT_VERSION}
CMD ["python", "/app/agent.py"]
