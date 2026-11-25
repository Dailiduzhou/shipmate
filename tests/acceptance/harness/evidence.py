"""Evidence store: every run writes a self-contained directory with the
raw artifacts the acceptance matrix requires (sec/ raw request-response,
deploy-events.jsonl, timings.json, audit-chain-verify.json,
canary-scan-report.json, summary.json). Evidence pack generation
(``make evidence-pack``) aggregates the latest complete run per suite.
"""

from __future__ import annotations

import json
import os
import shutil
import time
from pathlib import Path
from typing import Any, Optional


class EvidenceStore:
    def __init__(self, root: Path, suite: str):
        self.root = root
        self.suite = suite
        stamp = time.strftime("%Y%m%dT%H%M%SZ", time.gmtime())
        self.run_dir = root / "runs" / f"{stamp}-{suite}"
        self.raw_dir = {"sec": "sec", "deploy": "deploy", "dr": "dr"}.get(suite, suite)
        self.surfaces: list[dict] = []       # canary scan surfaces
        self.timings: list[dict] = []        # timings.json entries
        self._scan_targets: list[tuple[str, str]] = []  # (surface, path) registered during cases

    # -- raw capture -----------------------------------------------------
    def case_dir(self, case_id: str) -> Path:
        d = self.run_dir / self.raw_dir / case_id
        d.mkdir(parents=True, exist_ok=True)
        return d

    def capture(self, case_id: str, name: str, payload: Any) -> Path:
        """Write a raw evidence artifact (JSON if serializable, text otherwise)."""
        d = self.case_dir(case_id)
        path = d / _safe_name(name)
        if isinstance(payload, (dict, list)):
            text = json.dumps(payload, ensure_ascii=False, indent=2, sort_keys=False)
        else:
            text = str(payload)
        path.write_text(text, encoding="utf-8")
        return path

    def capture_raw_wire(self, case_id: str, name: str, direction: str, peer: str,
                         payload: Any, status: str, meta: Optional[dict] = None) -> Path:
        """Archived original cross-trust-boundary request and response pair."""
        record = {
            "captured_at": _utc_now(),
            "case_id": case_id,
            "name": name,
            "peer": peer,
            "request_or_event": _deep_copy_safe(payload),
            "response": status,
            "meta": meta or {},
        }
        return self.capture(case_id, name, record)

    def copy_artifact(self, case_id: str, name: str, src: Path) -> Path:
        """Copy real system output (logs, state files) into the evidence dir verbatim."""
        if not src.exists():
            missing = self.case_dir(case_id) / f"_{name}.MISSING"
            missing.write_text(f"expected artifact not found: {src}\n", encoding="utf-8")
            return missing
        dst = self.case_dir(case_id) / _safe_name(src.name if name == src.name else name)
        if src.is_dir():
            if dst.exists():
                shutil.rmtree(dst)
            shutil.copytree(src, dst)
        else:
            shutil.copy2(src, dst)
        return dst

    def snapshot_text(self, case_id: str, name: str, text: str) -> Path:
        return self.capture(case_id, name, text)

    # -- timings ----------------------------------------------------------
    def record_timing(self, case_id: str, metric: str, value_ms: int,
                      limit_ms: Optional[int] = None, extra: Optional[dict] = None) -> dict:
        entry = {
            "case_id": case_id,
            "metric": metric,
            "value_ms": value_ms,
            "limit_ms": limit_ms,
            "ok": (limit_ms is None or value_ms <= limit_ms),
            "recorded_at": _utc_now(),
        }
        if extra:
            entry.update(extra)
        self.timings.append(entry)
        return entry

    # -- canary scan -------------------------------------------------------
    def register_surface(self, case_id: str, surface: str, path: Path) -> None:
        """A raw artifact that must scan 0 canary hits in the final report."""
        self.surfaces.append({"case_id": case_id, "surface": surface,
                              "kind": "path", "path": str(path)})

    def register_surface_result(self, case_id: str, surface: str,
                                hits: int, detail: list) -> None:
        """A canary verdict the case already computed locally (e.g. huge
        image-layer scans) — merged verbatim into the final report."""
        self.surfaces.append({"case_id": case_id, "surface": surface,
                              "kind": "computed", "hits": hits,
                              "detail": detail[:5]})

    # -- suite outputs ------------------------------------------------------
    def write_timings(self) -> Path:
        path = self.run_dir / "timings.json"
        path.write_text(json.dumps({
            "generated_at": _utc_now(),
            "suite": self.suite,
            "timings": self.timings,
        }, indent=2), encoding="utf-8")
        return path

    def write_summary(self, report_dict: dict) -> Path:
        path = self.run_dir / "summary.json"
        path.write_text(json.dumps(report_dict, indent=2, ensure_ascii=False), encoding="utf-8")
        return path

    def copy_system_outputs(self, events_file: Path, timings_file: Path,
                            journal: Path, state: Path) -> dict:
        out = {}
        for name, src in (
            ("deploy-events.jsonl", events_file),
            ("systimings.json", timings_file),
            ("journal.json", journal),
            ("state.json", state),
        ):
            dst = self.run_dir / name
            if src and Path(src).exists():
                shutil.copy2(src, dst)
                out[name] = str(dst)
            else:
                (self.run_dir / ("_" + name)).write_text(
                    f"missing: {src}\n", encoding="utf-8")
                out[name] = None
        return out


def _safe_name(name: str) -> str:
    keep = [c if (c.isalnum() or c in "-_.") else "_" for c in name]
    s = "".join(keep)
    if not (s and s[0].isalpha() or s and s[0] == "_"):
        s = "_" + s
    return s[:120]


def _utc_now() -> str:
    return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())


def _deep_copy_safe(value: Any) -> Any:
    try:
        json.dumps(value)
        return value
    except (TypeError, ValueError):
        return repr(value)
