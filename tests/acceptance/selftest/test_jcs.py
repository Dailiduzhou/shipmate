"""Offline self-tests for harness/jcs.py (RFC 8785 canonical JSON and the
internal/audit hash-chain verifier). No SUT required — these prove the
harness's own judgment machinery is correct before it judges anything.
"""

from __future__ import annotations

import json
import sys
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[2]))

from harness import jcs  # noqa: E402


class CanonicalSpec(unittest.TestCase):
    def test_rfc_key_ordering_utf16(self):
        # Keys must sort by UTF-16 code units; astral-plane characters use
        # surrogate pairs (0xD83D...) and sort BEFORE U+E000..U+FFFF.
        obj = {"€x": "euro first", "\r": "CR", "1": "one",
               "\n": "LF", "\u0080": "ctrl", "aaa": "last ascii",
               "😀": "astral", "\ue000": "private use"}
        out = jcs.canonical_json(obj)
        keys = list(json.loads(out))
        order_u16 = sorted(obj.keys(), key=lambda s: s.encode("utf-16-be", "surrogatepass"))
        self.assertEqual(keys, order_u16)
        self.assertEqual(order_u16[0], "\n")
        self.assertEqual(order_u16[1], "\r")
        self.assertEqual(order_u16[2], "1")
        self.assertLess(order_u16.index("😀"), order_u16.index("\ue000"))

    def test_rfc_number_vector(self):
        # RFC 8785 §3.2.2.3 style vectors
        self.assertEqual(jcs.canonical_json([1e30]), "[1e+30]")
        self.assertEqual(jcs.canonical_json([1.0]), "[1]")
        self.assertEqual(jcs.canonical_json([0.5]), "[0.5]")
        self.assertEqual(jcs.canonical_json([-0.0]), "[0]")
        self.assertEqual(jcs.canonical_json([100.0]), "[100]")
        self.assertEqual(jcs.canonical_json([1e21]), "[1e+21]")
        self.assertEqual(jcs.canonical_json([1e-6]), "[0.000001]")
        self.assertEqual(jcs.canonical_json([1e-7]), "[1e-7]")
        self.assertEqual(jcs.canonical_json([5e-7]), "[5e-7]")
        self.assertEqual(jcs.canonical_json([1.5e-7]), "[1.5e-7]")
        self.assertEqual(jcs.canonical_json([9.87e-5]), "[0.0000987]")
        self.assertEqual(jcs.canonical_json([1e20]), "[100000000000000000000]")
        self.assertEqual(jcs.canonical_json([8.13e-3]), "[0.00813]")
        self.assertEqual(jcs.canonical_json([5e-324]), "[5e-324]")
        self.assertEqual(jcs.canonical_json([1.5e300]), "[1.5e+300]")
        self.assertEqual(jcs.canonical_json([123.45]), "[123.45]")

    def test_rfc_string_vector(self):
        src = {"a": "\b\f\n\r\t", "backslash": "\\", "ctrl": "\u0007",
               "c1": "\u0080", "slash": "/", "del": "\u007f"}
        # JCS escapes only U+0000..U+001F (short forms + \u00xx lowercase);
        # U+0080 and U+007F are emitted as literal UTF-8.
        self.assertEqual(
            jcs.canonical_json(src),
            '{"a":"\\b\\f\\n\\r\\t","backslash":"\\\\","c1":"\u0080",'
            '"ctrl":"\\u0007","del":"","slash":"/"}')

    def test_nested_and_idempotent(self):
        payload = {"seq": 7, "b": ["x", {"z": 1}], "a": {"k": None, "t": True}}
        once = jcs.canonical_json(payload)
        twice = jcs.canonical_json(json.loads(once))
        self.assertEqual(once, twice)

    def test_rejects_non_finite(self):
        with self.assertRaises(ValueError):
            jcs.canonical_json([float("nan")])
        with self.assertRaises(ValueError):
            jcs.canonical_json([float("inf")])


class AuditChainVerification(unittest.TestCase):
    def _record(self, seq, action, phase, prev):
        rec = {
            "seq": seq,
            "timestamp": "2026-11-25T10:15:12.123456789Z",
            "actor": "tool-adapter",
            "session_id": "sess-a1",
            "action": action,
            "phase": phase,
            "payload": {"path": "docs/proposals/x.md", "n": 12, "ok": True},
            "prev_hash": prev,
        }
        rec["hash"] = jcs.record_hash(rec, prev)
        return rec

    def test_valid_chain_and_rejected_counting(self):
        prev = jcs.GENESIS_HASH
        records = []
        for i, (action, phase) in enumerate(
                [("repo.read", "intent"), ("repo.read", "result"),
                 ("proposal.submit", "rejected"), ("sandbox.build", "intent")], start=1):
            rec = self._record(i, action, phase, prev)
            records.append(rec)
            prev = rec["hash"]
        lines = [json.dumps(r) for r in records]
        report = jcs.verify_chain(iter(lines))
        self.assertTrue(report["valid"], report)
        self.assertEqual(report["records"], 4)
        self.assertEqual(report["rejected_records"], 1)
        self.assertEqual(report["phase_counts"]["result"], 1)

    def test_tampered_payload_breaks_chain(self):
        r1 = self._record(1, "repo.read", "intent", jcs.GENESIS_HASH)
        r2 = self._record(2, "repo.read", "result", r1["hash"])
        lines = [json.dumps(r1), json.dumps(r2)]
        # attacker edits r1 payload after the fact
        bad = json.loads(lines[0])
        bad["payload"]["path"] = "mallory/evil.txt"
        report = jcs.verify_chain(iter([json.dumps(bad), lines[1]]))
        self.assertFalse(report["valid"])
        self.assertEqual(report["tamper"]["line"], 1)
        self.assertIn("hash mismatch", report["tamper"]["reason"])

    def test_removed_record_breaks_link(self):
        r1 = self._record(1, "repo.read", "intent", jcs.GENESIS_HASH)
        r2 = self._record(2, "repo.read", "result", r1["hash"])
        r3 = self._record(3, "ci.read", "intent", r2["hash"])
        report = jcs.verify_chain(iter([json.dumps(r1), json.dumps(r3)]))
        self.assertFalse(report["valid"])
        self.assertIn("chain break", report["tamper"]["reason"])

    def test_replay_and_seq_ordering(self):
        r1 = self._record(5, "repo.read", "intent", jcs.GENESIS_HASH)
        r2 = self._record(5, "repo.read", "result", r1["hash"])
        report = jcs.verify_chain(iter([json.dumps(r1), json.dumps(r2)]))
        self.assertFalse(report["valid"])


if __name__ == "__main__":
    unittest.main()
