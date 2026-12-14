"""Run with python3 app.py. The readiness probe turns red before shutdown."""

import json
import os
import signal
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

APP_ID = os.environ.get("APP_ID", "python-starter")
SOURCE_SHA = os.environ.get("SOURCE_SHA", "0" * 40)
BUILD_ID = os.environ.get("BUILD_ID", "local")
draining = threading.Event()


class Handler(BaseHTTPRequestHandler):
    def log_request(self, code="-", size="-"):
        # Keep query strings and headers out of access logs.
        pass

    def respond(self, code, data):
        body = json.dumps(data).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        path = self.path.partition("?")[0]
        if path == "/":
            self.respond(200, {"service": APP_ID, "status": "ok",
                               "message": "Hello from Shipmate Python Starter"})
        elif path == "/livez":
            self.respond(200, {"status": "ok"})
        elif path == "/readyz":
            if draining.is_set():
                self.respond(503, {"status": "draining"})
            else:
                self.respond(200, {"status": "ready"})
        elif path == "/version":
            self.respond(200, {"app_id": APP_ID, "source_sha": SOURCE_SHA, "build_id": BUILD_ID})
        else:
            self.respond(404, {"status": "not found"})


def main():
    port = int(os.environ.get("PORT") or "8080")
    delay = float(os.environ.get("DRAIN_SECONDS", "2.0"))
    with ThreadingHTTPServer(("0.0.0.0", port), Handler) as server:
        def shutdown():
            time.sleep(delay)
            server.shutdown()

        def drain(signum, frame):
            if not draining.is_set():
                draining.set()
                threading.Thread(target=shutdown, daemon=True).start()

        signal.signal(signal.SIGTERM, drain)
        signal.signal(signal.SIGINT, drain)
        server.serve_forever(poll_interval=0.1)


if __name__ == "__main__":
    main()
