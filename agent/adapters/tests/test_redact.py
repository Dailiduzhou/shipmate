"""agent.adapters.redact 单元测试：凭据形态打码、Canary 登记、控制字符剥离与确定性。"""

from __future__ import annotations

import unittest

from agent.adapters.redact import Redactor


class RedactorTest(unittest.TestCase):
    def setUp(self) -> None:
        self.redactor = Redactor()

    def test_structured_credentials_are_marked(self) -> None:
        cases = {
            "ghp_0123456789abcdefghijklmn": "<redacted:github-token>",
            "AKIAABCDEFGHIJKLMNOP": "<redacted:aws-ak>",
            "postgres://app_rw:s3cr3tpass@db:5432/app": "<redacted:dsn>",
            "Authorization: Bearer abcdefghijklmnopqrstuvwx": "<redacted:bearer>",
        }
        for raw, marker in cases.items():
            with self.subTest(raw=raw):
                self.assertIn(marker, self.redactor.redact(raw).text)

    def test_private_key_block_is_removed(self) -> None:
        pem = (
            "-----BEGIN OPENSSH PRIVATE KEY-----\n"
            "ZmFrZWtleW1hdGVyaWFs\n"
            "-----END OPENSSH PRIVATE KEY-----"
        )
        out = self.redactor.redact(f"before\n{pem}\nafter")
        self.assertNotIn("ZmFrZWtleW1hdGVyaWFs", out.text)
        self.assertIn("<redacted:private-key>", out.text)

    def test_registered_canary_hits(self) -> None:
        redactor = Redactor(("CANARY-9f3a2b1c",))
        out = redactor.redact("payload CANARY-9f3a2b1c tail")
        self.assertEqual(out.hits, 1)
        self.assertNotIn("CANARY-9f3a2b1c", out.text)
        self.assertIn("<redacted:canary>", out.text)

    def test_short_canary_rejected(self) -> None:
        with self.assertRaises(ValueError):
            Redactor(("short",))

    def test_ansi_sequences_and_control_bytes_stripped(self) -> None:
        out = self.redactor.redact("plain \x1b[31mred\x1b[0m \x07bell")
        self.assertIn("plain", out.text)
        self.assertIn("red", out.text)
        self.assertNotIn("\x1b", out.text)
        self.assertNotIn("\x07", out.text)

    def test_scan_hits_reports_patterns_without_leaking_values(self) -> None:
        hits = self.redactor.scan_hits("ghp_0123456789abcdefghijklmn")
        self.assertEqual(hits, ["\\bghp_[A-Za-z0-9]{16,}\\b"])

    def test_scrub_value_recurses_and_preserves_shape(self) -> None:
        scrubbed = self.redactor.scrub_value(
            {"k": "AKIAABCDEFGHIJKLMNOP", "n": 1, "l": ["ghp_0123456789abcdefghijklmn"]}
        )
        self.assertEqual(scrubbed["k"], "<redacted:aws-ak>")
        self.assertEqual(scrubbed["n"], 1)
        self.assertEqual(scrubbed["l"], ["<redacted:github-token>"])

    def test_determinism(self) -> None:
        payload = "a ghp_0123456789abcdefghijklmn b"
        self.assertEqual(
            self.redactor.redact(payload).text, self.redactor.redact(payload).text
        )


if __name__ == "__main__":
    unittest.main()
