"""``TraceSink`` 绑定：脱敏事件出口 → ``Redactor`` → 落盘（JSON Lines）。

每条事件经 Canary 感知的 ``Redactor`` 打码后，以固定键序的规范 JSON 追加写入 Trace
文件并 ``fsync``；不含时间戳与随机标识，同一事件序列在任何宿主落出逐字节一致的文件。
文件权限 ``0600``，写盘失败即抛错（Fail-Closed，不吞错）。
"""

from __future__ import annotations

import json
import os
from pathlib import Path
from typing import Any

from agent.adapters.redact import Redactor

_FILE_MODE = 0o600
_DIR_MODE = 0o700


class TraceAdapter:
    """``Callable[[dict], None]``：脱敏后逐条追加；``events`` 为已落盘条数。"""

    def __init__(self, path: str | Path, *, canary_samples: tuple[str, ...] = ()):
        self._redactor = Redactor(canary_samples)
        self._path = Path(path)
        self._path.parent.mkdir(parents=True, exist_ok=True, mode=_DIR_MODE)
        fd = os.open(self._path, os.O_WRONLY | os.O_CREAT | os.O_APPEND, _FILE_MODE)
        self._file = open(fd, "a", encoding="utf-8", newline="\n")
        self.events = 0

    @property
    def path(self) -> Path:
        return self._path

    def __call__(self, event: dict[str, Any]) -> None:
        line = json.dumps(self._redactor.scrub_value(event), sort_keys=True,
                          ensure_ascii=False, separators=(",", ":")) + "\n"
        self._file.write(line)
        self._file.flush()
        os.fsync(self._file.fileno())
        self.events += 1

    def close(self) -> None:
        self._file.close()


__all__ = ["TraceAdapter"]
