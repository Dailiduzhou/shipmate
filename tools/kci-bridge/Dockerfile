FROM python:3.12-slim
WORKDIR /app
COPY requirements.txt .
RUN pip install --no-cache-dir -i https://pypi.tuna.tsinghua.edu.cn/simple -r requirements.txt
COPY bridge.py .
ENV PORT=8000
EXPOSE 8000
CMD ["python", "bridge.py"]
