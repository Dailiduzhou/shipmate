# AgentKit 运行时探针镜像：验证平台契约（/invocations、PORT）与唤醒/上报语义。
# 观测配置由构建参数注入，仓库内不留明文密钥（2026-12-09 之前一版曾直接写死，
# 该对 key 视同已泄露，需在 Langfuse 侧删除重建）。
FROM python:3.12-slim

ARG PROBE_VERSION=v3
ARG LANGFUSE_HOST=""
ARG LANGFUSE_PUBLIC_KEY=""
ARG LANGFUSE_SECRET_KEY=""

ENV PYTHONUNBUFFERED=1 \
    PORT=8080 \
    PROBE_VERSION=$PROBE_VERSION \
    LANGFUSE_HOST=$LANGFUSE_HOST \
    LANGFUSE_PUBLIC_KEY=$LANGFUSE_PUBLIC_KEY \
    LANGFUSE_SECRET_KEY=$LANGFUSE_SECRET_KEY

WORKDIR /app
COPY app.py /app/app.py

EXPOSE 8080
CMD ["python3", "/app/app.py"]
