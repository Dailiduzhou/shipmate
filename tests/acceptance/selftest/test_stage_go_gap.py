"""go 缺失时必须走环境缺口（77）而不是抛异常变成 ERROR。"""
import sys, unittest
from pathlib import Path
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))


class GoGapTest(unittest.TestCase):
    def test_missing_go_reports_gap(self):
        from harness import stage as stage_mod
        from harness.config import Config
        from harness.evidence import EvidenceStore
        import tempfile

        with tempfile.TemporaryDirectory() as d:
            cfg = Config()
            cfg.stage_dir = Path(d)
            cfg.go_bin = "definitely-not-a-go-binary"
            st = stage_mod.Stage(cfg, EvidenceStore(Path(d) / "ev", "stage"))
            with mock.patch("harness.stage.shutil.which", return_value=None):
                reason = st._check_go()
            self.assertIsNotNone(reason)
            self.assertIn("go toolchain missing", reason)


if __name__ == "__main__":
    unittest.main()
