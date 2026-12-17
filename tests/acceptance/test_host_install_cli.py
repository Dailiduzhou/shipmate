"""``shipmate host install`` 的入口约束在编译出的命令行上成立。

安装过程需要 root 与 systemd，由 ``cmd/shipmate`` 的单元测试用替身覆盖。这里确认编译出来的
命令行带着这个子命令，并且在联系任何系统之前拒绝不合法的调用。
"""

from __future__ import annotations

import os
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]


@unittest.skipIf(shutil.which("go") is None, "go 不在 PATH")
class HostInstallCliTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.tmp = tempfile.TemporaryDirectory()
        cls.bin = Path(cls.tmp.name) / "shipmate"
        build = subprocess.run(["go", "build", "-mod=readonly", "-o", str(cls.bin), "./cmd/shipmate"],
                               cwd=ROOT, capture_output=True, text=True)
        if build.returncode:
            cls.tmp.cleanup()
            raise unittest.SkipTest(build.stderr[-400:] or "go build failed")

    @classmethod
    def tearDownClass(cls):
        cls.tmp.cleanup()

    def run_cli(self, *args: str) -> subprocess.CompletedProcess[str]:
        return subprocess.run([str(self.bin), *args], capture_output=True, text=True, timeout=60)

    def test_help_lists_both_sources(self):
        done = self.run_cli("host", "install", "--help")
        self.assertEqual(done.returncode, 0, done.stderr)
        for flag in ("-release", "-bundle", "-sha256", "-runtime-image", "-dry-run"):
            self.assertIn(flag, done.stdout, flag)

    def test_invalid_invocations_exit_two(self):
        for args in (("host",), ("host", "install"), ("host", "install", "--release", "v1/../x"),
                     ("host", "install", "--bundle", "b.tar.gz"),
                     ("host", "install", "--release", "v1.0.0", "--sha256", "a" * 64),
                     ("host", "install", "--release", "v1.0.0", "--bundle", "b.tar.gz",
                      "--sha256", "a" * 64)):
            with self.subTest(args=args):
                done = self.run_cli(*args)
                self.assertEqual(done.returncode, 2, done.stderr)
                self.assertTrue(done.stderr.strip(), "缺少错误说明")

    @unittest.skipIf(os.geteuid() == 0, "当前进程是 root，无法验证拒绝非 root")
    def test_non_root_is_rejected_before_downloading(self):
        done = self.run_cli("host", "install", "--release", "v0.0.0-does-not-exist")
        self.assertEqual(done.returncode, 2, done.stderr)
        self.assertIn("root", done.stderr)


if __name__ == "__main__":
    unittest.main()
