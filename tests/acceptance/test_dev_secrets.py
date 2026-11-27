"""student-app 本地开发秘密文件权限的离线回归测试。"""

from __future__ import annotations

import shutil
import stat
import subprocess
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
SCRIPT = ROOT / "student-app" / "scripts" / "dev-secrets-init.sh"


class DevSecretsTest(unittest.TestCase):
    def test_non_root_containers_can_read_local_placeholders(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            scripts = root / "scripts"
            scripts.mkdir()
            shutil.copy2(SCRIPT, scripts / SCRIPT.name)
            subprocess.run(["bash", str(scripts / SCRIPT.name)], check=True)
            secrets = root / "secrets"
            self.assertEqual(stat.S_IMODE(secrets.stat().st_mode), 0o755)
            contents = {}
            for name in ("db_app_password", "db_migrator_password"):
                path = secrets / name
                contents[name] = path.read_text(encoding="utf-8")
                self.assertTrue(contents[name].strip())
                self.assertEqual(stat.S_IMODE(path.stat().st_mode), 0o444)

            secrets.chmod(0o700)
            for name in contents:
                (secrets / name).chmod(0o600)
            subprocess.run(["bash", str(scripts / SCRIPT.name)], check=True)
            self.assertEqual(stat.S_IMODE(secrets.stat().st_mode), 0o755)
            for name, content in contents.items():
                path = secrets / name
                self.assertEqual(path.read_text(encoding="utf-8"), content)
                self.assertEqual(stat.S_IMODE(path.stat().st_mode), 0o444)


if __name__ == "__main__":
    unittest.main()
