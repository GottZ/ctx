"""git as the tests start it themselves, beside the plugin's own runner (``engine.gitops.Git``).

``git commit`` starts ``git maintenance run --auto --detach`` and does not wait for it. That process is still at work in
the repository after the command has returned: it holds ``.git/objects/maintenance.lock`` for a moment, and may repack.
A test that looks at the repository then sees a change that is neither its own nor the plugin's. So the automatic
maintenance is off here, as it is in the plugin's runner (``gitops.FORCED_OPTIONS``). That the tests start git in no
other way is checked in ``tests/unit/K0/test_plain_git.py``.
"""

from __future__ import annotations

import subprocess
from collections.abc import Sequence
from typing import Any


def run_git(args: Sequence[str], **kw: Any) -> subprocess.CompletedProcess:
    """``subprocess.run`` of ``git <args>`` without automatic maintenance; ``kw`` goes to ``subprocess.run``."""
    return subprocess.run(["git", "-c", "maintenance.auto=false", *args], **kw)  # noqa: S603, S607 - git from PATH
