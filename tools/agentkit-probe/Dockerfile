# AgentKit 运行时探针镜像：验证平台契约（/invocations、PORT）与唤醒/上报语义。
# 观测配置直接烘进镜像（探针镜像只进私有 KCR，用完即删），不依赖平台注入环境变量。
FROM python:3.12-slim

ENV PYTHONUNBUFFERED=1 \
    PORT=8080 \
    PROBE_VERSION=v3 \
    LANGFUSE_HOST=https://trace-online.agent.kspmas.ksyun.com \
    LANGFUSE_PUBLIC_KEY=<langfuse-public-key> \
    LANGFUSE_SECRET_KEY=<langfuse-secret-key>

WORKDIR /app
COPY app.py /app/app.py

EXPOSE 8080
CMD ["python3", "/app/app.py"]
