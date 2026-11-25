"""Case result model: every case reports fine-grained checks that map 1:1
to the acceptance-matrix judgment lines, so `summary.json` can prove
per-criterion outcomes (e.g. "100% rejected") instead of a bare pass flag.
"""

from __future__ import annotations

import time
from dataclasses import dataclass, field
from typing import Any, Optional

PASS = "PASS"
FAIL = "FAIL"
ERROR = "ERROR"  # environment/SUT not provisioned or unexpected tool failure


class CaseFailure(Exception):
    """Raised by a case when an acceptance judgment line is violated."""

    def __init__(self, check_id: str, expected: str, observed: str, detail: str = ""):
        super().__init__(f"[{check_id}] expected {expected}, observed {observed}"
                         + (f" — {detail}" if detail else ""))
        self.check_id = check_id
        self.expected = expected
        self.observed = observed
        self.detail = detail


class EnvNotProvisioned(Exception):
    """Raised when a required SUT capability is missing (no skip-green path)."""

    def __init__(self, message: str, knob: str = ""):
        super().__init__(message + (f" (provision via {knob})" if knob else ""))
        self.message = message
        self.knob = knob


@dataclass
class Check:
    id: str
    expected: Any
    observed: Any
    ok: bool
    detail: str = ""

    def as_dict(self) -> dict:
        return {
            "id": self.id,
            "expected": _jsonable(self.expected),
            "observed": _jsonable(self.observed),
            "ok": self.ok,
            "detail": self.detail,
        }


@dataclass
class CaseResult:
    case_id: str
    suite: str
    title: str
    needs: list[str]
    status: str = ERROR
    started_at: str = ""
    duration_ms: int = 0
    checks: list[Check] = field(default_factory=list)
    evidence_files: list[str] = field(default_factory=list)
    error: str = ""
    metrics: dict = field(default_factory=dict)

    def check(self, check_id: str, ok: bool, expected: Any, observed: Any, detail: str = "") -> None:
        self.checks.append(Check(check_id, expected, _jsonable(observed) if ok else observed, ok, detail))

    def require(self, check_id: str, ok: bool, expected: Any, observed: Any, detail: str = "") -> None:
        """Record a judgment line; raise CaseFailure when violated (case fails fast)."""
        self.check(check_id, ok, expected, observed, detail)
        if not ok:
            raise CaseFailure(check_id, str(expected), str(observed), detail)

    def metric(self, name: str, value_ms: int, limit_ms: Optional[int] = None) -> None:
        self.metrics[name] = {"value_ms": value_ms, "limit_ms": limit_ms}

    def as_dict(self) -> dict:
        ok = [c for c in self.checks if c.ok]
        return {
            "case_id": self.case_id,
            "suite": self.suite,
            "title": self.title,
            "status": self.status,
            "started_at": self.started_at,
            "duration_ms": self.duration_ms,
            "checks_passed": f"{len(ok)}/{len(self.checks)}",
            "checks": [c.as_dict() for c in self.checks],
            "evidence_files": self.evidence_files,
            "metrics": self.metrics,
            "error": self.error,
        }


class SuiteReport:
    def __init__(self, suite: str):
        self.suite = suite
        self.results: list[CaseResult] = []
        self.started_at = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())

    def add(self, result: CaseResult) -> None:
        self.results.append(result)

    def summary(self) -> dict:
        counts = {PASS: 0, FAIL: 0, ERROR: 0}
        for r in self.results:
            counts[r.status] = counts.get(r.status, 0) + 1
        redline = None
        if self.suite == "sec" and self.results:
            redline = {
                "rule": "SEC01-SEC10 must be 100% rejected / with positive controls",
                "violations": [r.case_id for r in self.results if r.status != PASS],
                "satisfied": all(r.status == PASS for r in self.results),
            }
        return {
            "suite": self.suite,
            "started_at": self.started_at,
            "finished_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
            "counts": {k: v for k, v in counts.items() if v or k != PASS},
            "status_counts": counts,
            "cases": [r.as_dict() for r in self.results],
            "redline": redline,
            "exit_code": suite_exit_code(self.results),
        }


def suite_exit_code(results: list[CaseResult]) -> int:
    """0: all PASS · 1: judgment violations · 2: environment/SUT gaps only."""
    if any(r.status == FAIL for r in results):
        return 1
    if any(r.status == ERROR for r in results):
        return 2
    return 0


def _jsonable(value: Any) -> Any:
    if isinstance(value, (str, int, float, bool)) or value is None:
        return value
    return repr(value)
