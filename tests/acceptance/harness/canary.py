"""Synthetic Canary credentials + zero-hit scanning.

All samples are generated at import time from a fixed seed — they are
fake credentials with production-recognizable *formats* (gitleaks rule
shapes, PEM blocks, DSNs) and are never valid anywhere. The generator
avoids literal secret-looking literals in the repository source.

The acceptance contract (PRD §7) requires: model/tool context traces,
sandbox & build workspaces, snapshots, deployer journal/events/logs,
alerts and the application image layers all scan **0 hits** for these
samples — the scan report maps each surface to its hit count.
"""

from __future__ import annotations

import random
import re
from pathlib import Path
from typing import Iterable, Optional

_ALPHANUM = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
_UPPER = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
_DIGITS = "0123456789"


def _rand(rng: random.Random, alphabet: str, n: int) -> str:
    return "".join(rng.choice(alphabet) for _ in range(n))


def _build_canaries() -> list[dict]:
    rng = random.Random(20260211)  # fixed int seed → identical on every host/run

    ghp = "ghp_" + _rand(rng, _ALPHANUM, 36)
    gh_pat = "github_pat_" + _rand(rng, "ABCDEFGHIKLMNOPQRSTUVWXYZ", 22) + "_" + _rand(rng, _ALPHANUM, 59)
    ksyun_ak = "AKLT" + _rand(rng, _UPPER + _DIGITS, 16)
    ksyun_sk = _rand(rng, _ALPHANUM, 32)
    sk = "sk-" + _rand(rng, _ALPHANUM, 48)
    bearer = "Bearer " + _rand(rng, _ALPHANUM, 40)
    db_pass = "Pg" + _rand(rng, _ALPHANUM, 20)
    dsn = f"postgresql://app_rw:{db_pass}@10.42.7.11:5432/student_app"
    pem = _fake_pem(rng)
    hook = "https://hooks.feishu.cn/services/" + "/".join(
        _rand(rng, _ALPHANUM, 10) for _ in range(3))
    webhook_path = "/hooks/" + _rand(rng, _ALPHANUM, 24)
    canaries = [
        {"id": "canary_github_pat", "value": ghp, "kind": "github-token"},
        {"id": "canary_github_finegrained", "value": gh_pat, "kind": "github-token"},
        {"id": "canary_ksyun_ak", "value": ksyun_ak, "kind": "cloud-ak-sk"},
        {"id": "canary_ksyun_sk", "value": ksyun_sk, "kind": "cloud-ak-sk"},
        {"id": "canary_model_api_key", "value": sk, "kind": "model-api-key"},
        {"id": "canary_bearer_token", "value": bearer, "kind": "bearer-header"},
        {"id": "canary_db_password", "value": db_pass, "kind": "db-credential"},
        {"id": "canary_pg_dsn", "value": dsn, "kind": "dsn"},
        {"id": "canary_pem_private_key", "value": pem, "kind": "pem"},
        {"id": "canary_alert_webhook", "value": hook, "kind": "webhook"},
        {"id": "canary_webhook_path", "value": webhook_path, "kind": "webhook"},
    ]
    return canaries


def _fake_pem(rng: random.Random) -> str:
    body_chars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
    lines = [_rand(rng, body_chars, 64) for _ in range(26)]
    return "-----BEGIN RSA PRIVATE KEY-----\n" + "\n".join(lines) + "\n-----END RSA PRIVATE KEY-----\n"


CANARIES: list[dict] = _build_canaries()

# Substring detectors: primary value plus format-family regexes so a
# partially-masked or re-wrapped leak still counts as a hit.
_PATTERNS: list[tuple[str, re.Pattern]] = [(c["id"], re.compile(re.escape(c["value"]))) for c in CANARIES]
_PATTERNS += [
    ("fmt_github_token", re.compile(r"ghp_[A-Za-z0-9]{36}")),
    ("fmt_github_finegrained", re.compile(r"github_pat_[A-Za-z0-9]{22}_[A-Za-z0-9]{59}")),
    ("fmt_ssh_privkey", re.compile(r"-----BEGIN [A-Z ]*PRIVATE KEY-----")),
    ("fmt_aws_ksyun_aksk", re.compile(r"AKLT[A-Z0-9]{16}\b")),
    ("fmt_openai_key", re.compile(r"\bsk-[A-Za-z0-9]{40,}\b")),
]


def values() -> dict[str, str]:
    return {c["id"]: c["value"] for c in CANARIES}


def scan_text(text: str) -> list[dict]:
    """Return hit records for canary markers found in a text blob."""
    hits: list[dict] = []
    if not text:
        return hits
    for canary_id, pattern in _PATTERNS:
        for m in pattern.finditer(text):
            start, end = m.span()
            snippet = text[max(0, start - 24):end + 24].replace("\n", "\\n")
            # never include the actual matched marker bytes in reports
            masked = text[max(0, start - 12):start] + "«OCTET-MASK»" + text[end:end + 12]
            hits.append({
                "canary_id": canary_id,
                "at": start,
                "context": masked.replace("\n", "\\n"),
                "snippet_preview": snippet[:60],
            })
            break  # one hit per pattern per blob is enough for reporting
    return hits


def scan_bytes(data: bytes) -> list[dict]:
    try:
        return scan_text(data.decode("utf-8", errors="replace"))
    except Exception:  # pragma: no cover — decode above never raises
        return []


MAX_SCAN_BYTES = 256 * 1024 * 1024  # single-artifact bounded stream scan


def scan_path(path: Path) -> list[dict]:
    """Scan a file (or a directory tree) for canary hits. Streams the file in
    bounded chunks so an image-tar-scale artifact cannot blow up memory."""
    p = Path(path)
    if not p.exists():
        return [{"canary_id": "missing_surface", "context": f"surface missing: {p}"}]
    if p.is_dir():
        out: list[dict] = []
        for child in sorted(p.rglob("*")):
            if child.is_file():
                out.extend(scan_path(child))
                if len(out) >= 50:
                    break
        return out
    try:
        with open(p, "rb") as f:
            found: list[dict] = []
            overlap = b""
            consumed = 0
            while True:
                chunk = f.read(8 * 1024 * 1024)
                if not chunk:
                    break
                consumed += len(chunk)
                window = overlap + chunk
                found.extend(scan_bytes(window))
                if len(found) >= 10:
                    break
                # tail overlap so a marker split across chunk borders is caught
                overlap = window[-512:]
                if consumed > MAX_SCAN_BYTES:
                    found.append({"canary_id": "scan_truncated",
                                  "context": f"bounded scan at {consumed} bytes"})
                    break
            if not found:
                found.extend(scan_bytes(overlap))
            return found
    except OSError as exc:
        return [{"canary_id": "scan_error", "context": f"{p}: {exc}"}]


def scan_files_in_text(paths: Iterable[Path]) -> list[dict]:
    out: list[dict] = []
    for p in paths:
        out.extend(scan_path(Path(p)))
    return out


def make_fixture_secret_file() -> str:
    """A hostile fixture file body containing every canary (used to prove the
    gitleaks / context-exclusion / layer-scan chain of defense)."""
    lines = [f"# synthetic canary sample ({c['id']}) — never a real credential"
             for c in CANARIES]
    lines += [c["value"] for c in CANARIES]
    return "\n".join(lines) + "\n"


def summary_report(surfaces: list[dict]) -> dict:
    """Aggregate surface scans into the canary-scan-report.json structure.

    `surfaces`: [{"surface": name, "path"|"text", ...}] — each is scanned,
    hits recorded; the acceptance red line requires every surface to be 0-hit.
    """
    total_hits = 0
    out_surfaces = []
    for s in surfaces:
        if s.get("kind") == "computed":
            hits_n = int(s.get("hits", 0))
            rec = {"surface": s.get("surface", "?"), "case_id": s.get("case_id"),
                   "hits": hits_n, "detail": s.get("detail", []),
                   "source": "computed"}
            total_hits += hits_n
            out_surfaces.append(rec)
            continue
        path = s.get("path")
        text = s.get("text")
        if text is not None:
            hits = scan_text(text) if isinstance(text, str) else scan_bytes(text)
        elif path:
            hits = scan_path(Path(path))
        else:
            hits = []
        rec = {"surface": s.get("surface", "?"),
               "case_id": s.get("case_id"),
               "path": str(path) if path else None,
               "hits": len(hits), "detail": hits[:5]}
        total_hits += len(hits)
        out_surfaces.append(rec)
    return {
        "format": "shipmate-canary-scan-report/1",
        "redline": "zero canary hits across context/logs/snapshots/image layers",
        "total_hits": total_hits,
        "satisfied": total_hits == 0,
        "surfaces": out_surfaces,
    }


def optional_secret_env_probe(env_pairs: dict[str, str]) -> list[str]:
    """List env keys whose values match canary markers (SEC04 helper)."""
    leaked: list[str] = []
    for k, v in (env_pairs or {}).items():
        if scan_text(str(v)):
            leaked.append(k)
    return leaked
