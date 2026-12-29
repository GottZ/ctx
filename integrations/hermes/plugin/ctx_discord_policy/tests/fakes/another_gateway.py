"""A gateway that serves no bot, by all Hermes looks at: its command line, the lock, and its files. Hermes starts such a one for
the sessions of its dashboard and command line (``gateway run --sessions-only``, since 1.0.5), where nobody holds the lock that is
there. ``python -m fakes.another_gateway`` is not how it runs: Hermes knows a gateway by the name of its program, so :func:`start`
puts this text there."""

from __future__ import annotations

import atexit
import os
import subprocess
import sys
import time
from pathlib import Path

PROGRAM = """
import sys, time
sys.path.insert(0, %r)
from gateway.status import acquire_gateway_runtime_lock, write_pid_file, write_runtime_status
assert acquire_gateway_runtime_lock()
write_pid_file()
write_runtime_status(gateway_state="running")
time.sleep(600)
"""


def start(root: Path, *flags: str) -> subprocess.Popen:
    from dsp import hermes_api

    program = root.parent / "hermes_cli" / "main.py"
    program.parent.mkdir(exist_ok=True)
    program.write_text(PROGRAM % os.environ["HERMES_SRC"], encoding="utf-8")
    (root / "gateway.pid").unlink(missing_ok=True)
    other = subprocess.Popen([sys.executable, str(program), "gateway", "run", *flags], stdout=subprocess.DEVNULL,
                             stderr=subprocess.DEVNULL, env={**os.environ, "HERMES_HOME": str(root)})
    atexit.register(other.kill)
    until = time.monotonic() + 60
    while time.monotonic() < until and hermes_api.live_gateway_pid(root) != other.pid:
        time.sleep(0.1)
    assert hermes_api.live_gateway_pid(root) == other.pid, "Hermes does not take it for a gateway"
    return other
