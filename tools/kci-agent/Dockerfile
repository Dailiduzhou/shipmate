FROM python:3.12-slim
# 沙箱内以非特权用户运行：与 KCI 平台默认的 1000 身份一致，便于探针断言
RUN useradd -u 1000 -m -d /home/dev -s /bin/sh dev
WORKDIR /app
COPY requirements.txt .
RUN pip install --no-cache-dir -i https://pypi.tuna.tsinghua.edu.cn/simple -r requirements.txt
COPY agent.py .
RUN chown -R dev:dev /app
ENV PYTHONDONTWRITEBYTECODE=1 \
    HOME=/home/dev \
    BRIDGE_URL=http://<bridge-host>:8080
USER dev
CMD ["python", "/app/agent.py"]
