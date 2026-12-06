"""Shipmate acceptance harness (tests/acceptance).

Black-box SEC/DEP/DATA/OPS acceptance suites: drives real processes,
containers and HTTP APIs only. No SUT mocking is performed anywhere in
this package; every case either observes the real system or fails.

``agent/`` is one of the systems under test (the ``agent_source`` need) and is
imported in-process from the repository root. ``harness/agent_standin.py`` and
``harness/fake_buildexecd.py`` are harness-owned stand-ins for dependencies that
DEP08 and the binding tests do not judge; each one says so in its own header.
"""

import sys as _sys
from pathlib import Path as _Path

# 追加而非前插：仓库目录不得遮蔽任何第三方包。
_ROOT = _Path(__file__).resolve().parents[3]
if str(_ROOT) not in _sys.path:
    _sys.path.append(str(_ROOT))

__version__ = "1.0.0"
