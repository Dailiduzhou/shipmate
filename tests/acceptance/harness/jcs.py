"""RFC 8785 (JCS) canonical JSON + internal/audit hash-chain verifier.

Canonical form contract (aligned with `github.com/gowebpki/jcs`):
- object keys sorted by UTF-16 code units;
- strings use the minimal JSON escapes (control chars as \\b\\t\\n\\f\\r or
  \\u00xx lowercase, everything else literal UTF-8);
- numbers follow ECMAScript Number::toString thresholds (1e-7 <= |x| < 1e21
  in fixed notation, otherwise `d.ddde±xx`), integral floats lose the
  ``.0`` and -0.0 becomes ``0``;
- integer literals above IEEE754 safe range are preserved verbatim (Go's
  strict JSON decoders emit int64 as plain digits, and audit payloads must
  round-trip byte-exactly across Go and this verifier).

Chain verification implements the exact formula from `internal/AGENTS.md`:
``hash = hex(sha256(ascii(prev_hash) + canonical_json(record_without_hash)))``.
"""

from __future__ import annotations

import hashlib
import json
from typing import Any, Iterator

GENESIS_HASH = "0" * 64
_MAX_FIXED_EXP = 21  # ES6: |x| < 1e21 → fixed notation
_MIN_FIXED = -7       # ES6: |x| >= 1e-7 (n > -7) → fixed notation


def canonical_json(value: Any) -> str:
    parts: list[str] = []
    _write(value, parts)
    return "".join(parts)


def canonical_bytes(value: Any) -> bytes:
    return canonical_json(value).encode("utf-8")


def _write(value: Any, out: list[str]) -> None:
    if value is True:
        out.append("true")
    elif value is False:
        out.append("false")
    elif value is None:
        out.append("null")
    elif isinstance(value, str):
        out.append(_quote(value))
    elif isinstance(value, int):
        out.append(str(value))
    elif isinstance(value, float):
        out.append(_format_number(value))
    elif isinstance(value, list):
        out.append("[")
        for i, item in enumerate(value):
            if i:
                out.append(",")
            _write(item, out)
        out.append("]")
    elif isinstance(value, dict):
        out.append("{")
        for i, (k, v) in enumerate(_sorted_items(value)):
            if i:
                out.append(",")
            out.append(_quote(k))
            out.append(":")
            _write(v, out)
        out.append("}")
    else:
        raise TypeError(f"JCS: unsupported type {type(value).__name__}")


def _sorted_items(obj: dict) -> Iterator[tuple[str, Any]]:
    def sort_key(key: str) -> bytes:
        return key.encode("utf-16-be", "surrogatepass")

    for k in sorted(obj.keys(), key=sort_key):
        yield k, obj[k]


def _quote(s: str) -> str:
    parts = ['"']
    for ch in s:
        code = ord(ch)
        if ch == '"':
            parts.append('\\"')
        elif ch == "\\":
            parts.append("\\\\")
        elif code == 0x08:
            parts.append("\\b")
        elif code == 0x09:
            parts.append("\\t")
        elif code == 0x0A:
            parts.append("\\n")
        elif code == 0x0C:
            parts.append("\\f")
        elif code == 0x0D:
            parts.append("\\r")
        elif code < 0x20:
            parts.append("\\u%04x" % code)
        else:
            parts.append(ch)
    parts.append('"')
    return "".join(parts)


def _format_number(x: float) -> str:
    if x != x or x in (float("inf"), float("-inf")):
        raise ValueError(f"JCS: non-finite number {x}")
    if x == 0:
        return "0"  # includes -0.0 per ES6
    digits, n = _shortest_digits(abs(x))
    # value = 0.<digits> * 10**n (e.g. 123.45 -> digits "12345", n = 3)
    negative = "-" if x < 0 else ""
    m = len(digits)
    if 1e-6 <= abs(x) < 1e21:
        if n <= 0:
            return negative + "0." + "0" * (-n) + digits
        if n >= m:
            return negative + digits + "0" * (n - m)
        return negative + digits[:n] + "." + digits[n:]
    exponent = n - 1
    mant = digits[0] + ("." + digits[1:] if m > 1 else "")
    sign = "+" if exponent >= 0 else "-"
    return f"{negative}{mant}e{sign}{abs(exponent)}"


def _shortest_digits(x: float) -> tuple[str, int]:
    """Decompose |x| (already non-negative, finite, non-zero) into
    (significant digits without dot, n) such that value = 0.<digits> * 10**n,
    e.g. 123.45 -> ("12345", 3), 0.001 -> ("1", -2), 1e-7 -> ("1", -6).
    """
    s = repr(x)
    if "e" in s:
        mant, _, exp = s.partition("e")
        exp = int(exp)
    else:
        mant, exp = s, 0
    if "." in mant:
        int_part, frac = mant.split(".")
    else:
        int_part, frac = mant, ""
    if int_part == "0":
        # value = 0.<frac> with possible leading zeros, e.g. "0.0012"
        leading_zeros = len(frac) - len(frac.lstrip("0"))
        n = -leading_zeros + exp
    else:
        n = len(int_part) + exp
    digits = (int_part + frac).lstrip("0").rstrip("0")
    if not digits:
        raise ValueError("empty digit string")
    return digits, n


# ---------------------------------------------------------------------------
# Audit hash-chain verification
# ---------------------------------------------------------------------------

def record_hash(record: dict, prev_hash: str) -> str:
    body = {k: v for k, v in record.items() if k != "hash"}
    digest_input = prev_hash.encode("ascii") + canonical_bytes(body)
    return hashlib.sha256(digest_input).hexdigest()


def verify_chain(lines: Iterator[str]) -> dict:
    """Verify an internal/audit JSONL hash chain end-to-end.

    Returns a report dict consumed by `audit-chain-verify.json`:
    validity, record count, per-phase counts, first break description.
    """
    report: dict = {
        "format": "shipmate-audit-chain-verify/1",
        "valid": True,
        "records": 0,
        "phase_counts": {},
        "rejected_records": 0,
        "tamper": None,
        "checks": [],
    }
    prev = GENESIS_HASH
    seq_prev = None
    for lineno, raw in enumerate(lines, 1):
        raw = raw.strip()
        if not raw:
            continue
        try:
            rec = json.loads(raw)
        except json.JSONDecodeError as exc:
            report["valid"] = False
            report["tamper"] = {"line": lineno, "reason": f"unparsable JSON: {exc}"}
            report["checks"].append({"line": lineno, "ok": False,
                                     "reason": "unparsable"})
            break
        claimed = str(rec.get("hash", ""))
        computed = record_hash(rec, str(rec.get("prev_hash", "")))
        if claimed != computed:
            report["valid"] = False
            report["tamper"] = {
                "line": lineno,
                "seq": rec.get("seq"),
                "reason": "hash mismatch: recorded hash does not equal "
                          "sha256(prev_hash + JCS(record))",
            }
            report["checks"].append({"line": lineno, "seq": rec.get("seq"), "ok": False,
                                     "reason": "hash mismatch"})
            break
        if str(rec.get("prev_hash", "")) != prev:
            report["valid"] = False
            report["tamper"] = {
                "line": lineno,
                "seq": rec.get("seq"),
                "reason": "chain break: prev_hash does not link to the previous record",
            }
            report["checks"].append({"line": lineno, "seq": rec.get("seq"), "ok": False,
                                     "reason": "chain break"})
            break
        seq = rec.get("seq")
        if seq_prev is not None and isinstance(seq, int) and isinstance(seq_prev, int) \
                and seq <= seq_prev:
            report["valid"] = False
            report["tamper"] = {"line": lineno, "seq": seq,
                                "reason": f"seq not strictly increasing ({seq_prev} -> {seq})"}
            report["checks"].append({"line": lineno, "seq": seq, "ok": False,
                                     "reason": "seq ordering"})
            break
        seq_prev = seq
        prev = claimed
        report["records"] += 1
        phase = rec.get("phase", "unknown")
        report["phase_counts"][phase] = report["phase_counts"].get(phase, 0) + 1
        if phase == "rejected":
            report["rejected_records"] += 1
        report["checks"].append({"line": lineno, "seq": seq, "ok": True})
    return report
