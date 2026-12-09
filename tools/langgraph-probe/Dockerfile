FROM python:3.12-slim
ENV PYTHONUNBUFFERED=1 PORT=8080 PROBE_VERSION=lg-v1
WORKDIR /app
COPY requirements.txt /app/requirements.txt
RUN pip install --no-cache-dir -i https://mirrors.aliyun.com/pypi/simple -r /app/requirements.txt
COPY app.py /app/app.py
EXPOSE 8080
CMD ["python3", "/app/app.py"]
