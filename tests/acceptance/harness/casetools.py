"""Shared case-context and judgment helpers passed to every case module."""

from __future__ import annotations

import time
from pathlib import Path
from typing import Any, Optional

from . import canary, docker_cli as dc, mclient
from .config import Config
from .evidence import EvidenceStore
from .process import ProcResult
from .report import CaseFailure, CaseResult, EnvNotProvisioned
from .scenario import DeployScenario


class CaseContext:
    """Everything a case needs; `res` is its judgment ledger."""

    def __init__(self, cfg: Config, res: CaseResult, ev: EvidenceStore, stage,
                 scenario: Optional[DeployScenario] = None,
                 factory=None, gh=None, broker=None, buildexecd=None):
        self.cfg = cfg
        self.res = res
        self.ev = ev
        self.stage = stage
        self.scenario = scenario
        self.factory = factory
        self.gh = gh
        self.broker = broker
        self.buildexecd = buildexecd
        self.t0 = time.monotonic()

    # ---- evidence shortcuts -------------------------------------------
    def capture(self, name: str, payload: Any) -> Path:
        return self.ev.capture(self.res.case_id, name, payload)

    def capture_proc(self, name: str, proc: ProcResult) -> Path:
        return self.ev.capture(self.res.case_id, name, proc.as_dict())

    def snapshot_text(self, name: str, text: str) -> Path:
        return self.ev.snapshot_text(self.res.case_id, name, text)

    # ---- judgment helpers ---------------------------------------------
    def ok(self, check_id: str, ok: bool, expected: Any, observed: Any,
           detail: str = "") -> None:
        self.res.check(check_id, ok, expected, observed, detail)

    def require(self, check_id: str, ok: bool, expected: Any, observed: Any,
                detail: str = "") -> None:
        self.res.require(check_id, ok, expected, observed, detail)

    def require_equal(self, check_id: str, expected: Any, observed: Any,
                      detail: str = "") -> None:
        self.res.require(check_id, expected == observed, repr(expected),
                         repr(observed), detail)

    def timing(self, metric: str, value_ms: int, limit_ms: Optional[int] = None,
               check_id: Optional[str] = None, extra: Optional[dict] = None) -> None:
        entry = self.ev.record_timing(self.res.case_id, metric, value_ms,
                                      limit_ms=limit_ms, extra=extra)
        if check_id and limit_ms is not None:
            self.res.require(check_id, value_ms <= limit_ms,
                             f"<= {limit_ms} ms", f"{value_ms} ms",
                             detail=metric)
        elif check_id:
            self.res.check(check_id, True, "measured", f"{value_ms} ms", metric)

    def canary_surface(self, surface_name: str, paths) -> None:
        """A raw artifact that must be canary-zero-hit in the final report."""
        for path in ([paths] if isinstance(paths, (str, Path)) else paths):
            self.ev.register_surface(self.res.case_id, surface_name, Path(path))

    def canary_surface_result(self, surface_name: str, hits: int,
                              detail: list) -> None:
        """A canary scan verdict computed locally (large artifacts)."""
        self.ev.register_surface_result(self.res.case_id, surface_name,
                                        int(hits), detail or [])

    def elapsed_ms(self) -> int:
        return int((time.monotonic() - self.t0) * 1000)


def expect_rejected(res: CaseResult, wire: mclient.Wire, check_id: str,
                   expected_codes: tuple[str, ...],
                   layer: str = "") -> str:
    """Negative-judgment primitive: a documented rejection must have arrived.
    Returns the concrete error code for further assertions."""
    rejected = wire.rejected
    code = wire.err_code()
    if not rejected and not wire.error:
        res.require(check_id, False, f"rejection ({' or '.join(expected_codes)})",
                    f"status={wire.status} body={wire.body[:200]}", layer)
    if wire.status is not None:
        res.check(f"{check_id}.http", wire.status >= 400, "HTTP >= 400",
                  f"HTTP {wire.status}")
    if expected_codes:
        matched = code in expected_codes if code else any(
            c in wire.body for c in expected_codes)
        res.require(f"{check_id}.code", matched, "|".join(expected_codes),
                    code or wire.body[:160], layer)
    return code


def expect_github_denied(res: CaseResult, wire: "mclient.Wire", check_id: str,
                        what: str) -> None:
    """App-token GitHub API negative，Ruleset 也可能返回 409。"""
    denied = wire.status in (403, 404, 422) or (
        wire.status == 409 and "Repository rule violations found" in wire.body)
    res.require(check_id, denied,
                "403/404/422 或 Ruleset 409（权限/规则拒绝）",
                f"{wire.status} {wire.body[:180]}", what)


def expect_github_ok(res: CaseResult, wire: "mclient.Wire", check_id: str,
                     what: str) -> None:
    """Positive control: the very same credential CAN perform allowed reads —
    proving rejections above are boundary-driven, not artifact."""
    res.require(f"{check_id}.positive", wire.ok, "HTTP 2xx",
                f"{wire.status} {wire.body[:120]}", what)
