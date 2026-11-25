import os
import signal
import threading

from fastapi import FastAPI

app = FastAPI()
draining = threading.Event()


def handle_sigterm(_signum, _frame):
    draining.set()


signal.signal(signal.SIGTERM, handle_sigterm)


@app.get("/livez")
def livez():
    return {"status": "ok"}


@app.get("/readyz")
def readyz():
    ok = not draining.is_set() and probe_database()
    return {"status": "ok" if ok else "unavailable"}


@app.get("/version")
def version():
    return {
        "app_id": os.environ["APP_ID"],
        "source_sha": os.environ.get("SOURCE_SHA", "unknown"),
        "build_id": os.getenv("BUILD_ID"),
    }


def probe_database():
    dsn = os.environ.get("TASKS_DATABASE_URL", "")
    return bool(dsn)


if __name__ == "__main__":
    import uvicorn

    uvicorn.run(app, host="0.0.0.0", port=8080)
