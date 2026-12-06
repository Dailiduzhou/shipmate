"""Thread-hosted WSGI server for SUT entry applications that live in-process.

The agent runtime entry (``agent/adapters/resume_entry.ResumeEntry``) is a WSGI
application with no server of its own. This host serves it on a kernel-assigned
loopback port from a daemon thread so real processes — the ``notifier`` binary —
can reach it over HTTP while it stays in the same process as the ``GraphRuntime``
under test. Standard library ``wsgiref`` only: test hosting, not a production server.
"""

from __future__ import annotations

import threading
from wsgiref.simple_server import WSGIRequestHandler, WSGIServer, make_server


class _QuietHandler(WSGIRequestHandler):
    def log_message(self, *args) -> None:
        pass


class WsgiServer:
    """Serve one WSGI application; ``start`` returns its ``http://127.0.0.1:<port>`` base URL."""

    def __init__(self, app):
        self._app = app
        self._server: WSGIServer | None = None

    def start(self) -> str:
        if self._server is None:
            self._server = make_server("127.0.0.1", 0, self._app, handler_class=_QuietHandler)
            threading.Thread(
                target=self._server.serve_forever, kwargs={"poll_interval": 0.05}, daemon=True
            ).start()
        return f"http://127.0.0.1:{self._server.server_port}"

    def stop(self) -> None:
        if self._server is not None:
            self._server.shutdown()
            self._server.server_close()
            self._server = None

    def __enter__(self) -> str:
        return self.start()

    def __exit__(self, *exc) -> None:
        self.stop()
