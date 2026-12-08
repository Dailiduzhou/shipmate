FROM python:3.12-slim
ARG BRIDGE_URL=""
ARG AGENT_TOKEN=""
RUN apt-get update && apt-get install -y --no-install-recommends util-linux \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd -g 1000 dev && useradd -u 1000 -g 1000 -m -d /home/dev -s /bin/sh dev \
    && groupadd -g 1001 agent && useradd -u 1001 -g 1001 -m -d /home/agent -s /bin/sh agent
WORKDIR /app
COPY requirements.txt .
RUN pip install --no-cache-dir -i https://pypi.tuna.tsinghua.edu.cn/simple -r requirements.txt
COPY agent.py .
RUN chown -R agent:agent /app
ENV PYTHONDONTWRITEBYTECODE=1 \
    HOME=/home/dev \
    BRIDGE_URL=${BRIDGE_URL} \
    AGENT_TOKEN=${AGENT_TOKEN}
CMD ["setpriv", "--reuid=1001", "--regid=1001", "--clear-groups", "--inh-caps", "+setuid,+setgid", "--ambient-caps", "+setuid,+setgid", "python", "/app/agent.py"]
