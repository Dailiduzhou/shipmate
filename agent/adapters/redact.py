"""模型上下文 / Trace 脱敏器（Python 侧；控制面权威实现为 ``internal/redact``）。

职责：在工具返回值与 Trace 记录进入模型上下文或落盘前，打码凭据形态并剥离控制字符，
并支持外部显式登记的 Canary 样本（``make verify-sec`` 注入样本零命中判定）。
"""

from __future__ import annotations

import re
from dataclasses import dataclass

# 通用凭据形态（与 internal/redact 的模式集语义对齐）
_STRUCTURED_PATTERNS: tuple[tuple[str, str], ...] = (
    ("github_pat_\\w+", "<redacted:github-pat>"),
    ("\\bghp_[A-Za-z0-9]{16,}\\b", "<redacted:github-token>"),
    ("\\bghs_[A-Za-z0-9]{16,}\\b", "<redacted:github-app-token>"),
    ("\\bgho_[A-Za-z0-9]{16,}\\b", "<redacted:github-oauth>"),
    ("\\bAKIA[0-9A-Z]{16}\\b", "<redacted:aws-ak>"),
    ("\\bAKLT[A-Za-z0-9]{10,}\\b", "<redacted:ks-ak>"),
    ("\\bAKLZ[A-Za-z0-9]{10,}\\b", "<redacted:ks-sk>"),
    ("(?i)bearer\\s+[A-Za-z0-9._\\-]{16,}", "<redacted:bearer>"),
    ("(?i)(?:password|passwd|secret|token|api[_-]?key)[\"'\\s:=]+([^\\s\"'`,;)]{8,})", "<redacted:credential>"),
    ("(?:postgres(?:ql)?|mysql)://([^:]+):([^@\\s]+)@", "<redacted:dsn>"),
    ("-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\\s\\S]*?-----END [A-Z0-9 ]*PRIVATE KEY-----",
     "<redacted:private-key>"),
)

_ANSI_CONTROL_RE = re.compile(r"[\x1b\x00-\x08\x0b\x0c\x0e-\x1f\x7f]|\x1b\[[0-9;?]*[ -/]*[@-~]")

_MAX_TEXT_BYTES = 512 * 1024


@dataclass(frozen=True)
class RedactionResult:
    text: str
    hits: int


class Redactor:
    """确定性脱敏器：同一输入永远得到同一输出，可登记额外 Canary 样本。"""

    def __init__(self, canary_samples: tuple[str, ...] = ()):
        for sample in canary_samples:
            if not sample or len(sample) < 8:
                raise ValueError("canary sample must be non-trivial (>=8 chars)")
        self._canaries = tuple(canary_samples)
        self._compiled = tuple((re.compile(pattern), mask) for pattern, mask in _STRUCTURED_PATTERNS)

    @property
    def canary_samples(self) -> tuple[str, ...]:
        return self._canaries

    def redact(self, text: str) -> RedactionResult:
        """打码 + 剥离控制字符；返回脱敏文本与命中计数。超长文本头尾截断。"""
        hits = 0
        clean = _ANSI_CONTROL_RE.sub("", text)
        for pattern, mask in self._compiled:
            clean, n = pattern.subn(mask, clean)
            hits += n
        for canary in self._canaries:
            if canary and canary in clean:
                clean = clean.replace(canary, "<redacted:canary>")
                hits += 1
        if len(clean.encode("utf-8")) > _MAX_TEXT_BYTES:
            keep = _MAX_TEXT_BYTES // 2
            clean = clean[:keep] + f"\n<truncated at {_MAX_TEXT_BYTES} bytes>\n"
        return RedactionResult(text=clean, hits=hits)

    def scan_hits(self, text: str) -> list[str]:
        """返回在文本中命中的敏感形态/Canary 清单（用于 0 命中断言）。"""
        matched: list[str] = []
        for pattern, _mask in self._compiled:
            if pattern.search(text):
                matched.append(pattern.pattern)
        for canary in self._canaries:
            if canary in text:
                matched.append(canary)
        return matched

    def scrub_value(self, value):
        """递归脱敏 JSON 风格结构中的所有字符串。"""
        if isinstance(value, str):
            return self.redact(value).text
        if isinstance(value, list):
            return [self.scrub_value(item) for item in value]
        if isinstance(value, dict):
            return {key: self.scrub_value(item) for key, item in value.items()}
        return value
