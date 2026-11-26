"""上下文 / Trace 统一脱敏入口（复用 ``agent/adapters/redact.Redactor``）。

编排进程持有模型 API Key 与 Broker mTLS/session_token，但认证材料绝不进入
模型上下文、Trace 或 human-todo（SEC04–SEC07 零命中判据）。
"""

from __future__ import annotations

import json

from agent.adapters.redact import Redactor


_REDACTOR = Redactor()


def sanitize(value):
    """递归打码所有字符串后返回同构结构（同一输入 → 同一输出）。"""
    return _REDACTOR.scrub_value(value)


def scan_hits(value) -> list[str]:
    """对结构化值做确定性 JSON 序列化后扫描敏感形态，返回命中清单（空表 = 0 命中）。"""
    return _REDACTOR.scan_hits(_dumps(value))


def _dumps(value) -> str:
    if isinstance(value, (dict, list)):
        return json.dumps(value, sort_keys=True, ensure_ascii=False)
    return str(value)


__all__ = ["sanitize", "scan_hits"]
