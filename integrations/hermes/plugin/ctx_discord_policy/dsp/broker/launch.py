"""The gateway's side: start the broker, see whether it runs, end it. NOT CALLED by anything yet.

    broker = Broker(port=…, folder=…, settings=…, members=[…])
    broker.start()          # returns at once; again after it ended; harmless while it runs
    broker.running()        # asked before a member's message is let through
    broker.stop()           # when the plugin is unloaded; a gateway that just ends needs no call

Nothing here waits (but :meth:`Broker.stop` when told to): it is called on the gateway's event loop. A plain ``Popen``,
whose pipe is the only tie between the two: its closing, by whatever end of the gateway, ends the broker and all it
started. One thread holds the pipe, as writing to it may wait.
"""

from __future__ import annotations

import importlib.util
import json
import logging
import os
import subprocess
import sys
import threading
from dataclasses import asdict
from pathlib import Path
from typing import Any, Iterable, Mapping, Optional

from .second_hermes import Member, _passed

logger = logging.getLogger("ctx_discord_policy")

MAIN = Path(__file__).resolve().with_name("main.py")


def hermes_code(root: Path) -> tuple[str, ...]:
    """Where this process imports Hermes from, for a second one: the folder of its code first, then what else is on the
    path. Folders of the Hermes root ``root`` count only where Hermes itself lies there."""
    spec = importlib.util.find_spec("hermes_cli")
    code = [os.path.dirname(p) for p in (spec.submodule_search_locations or [])] if spec else []
    inside = os.path.realpath(root) + os.sep
    trusted = [os.path.realpath(p) for p in (*code, sys.prefix, sys.base_prefix)]
    for path in sys.path:
        real = os.path.realpath(path or os.curdir)
        if path and os.path.exists(real) and (
                not real.startswith(inside) or any(real == t or real.startswith(t + os.sep) for t in trusted)):
            code.append(path)
    return tuple(dict.fromkeys(code))


class Broker:
    def __init__(self, *, port: int, folder: Path, settings: Mapping[str, Any], members: Iterable[Member]) -> None:
        self.folder = Path(folder)
        self.status_file, self.log_file = self.folder / "broker.json", self.folder / "broker.log"
        self._orders = {"port": port, "status_file": str(self.status_file), "log_file": str(self.log_file),
                        "settings": dict(settings), "members": [dict(asdict(m), folder=str(m.folder)) for m in members]}
        self.process: Optional[subprocess.Popen] = None
        self._let_go = threading.Event()
        self._ending: list[subprocess.Popen] = []

    def running(self) -> bool:
        return self.process is not None and self.process.poll() is None

    def start(self) -> None:
        """Raises ``OSError`` where the process cannot be started. One that was told to end is no hindrance: the new one
        waits for its port and its folders."""
        self._ending = [p for p in self._ending if p.poll() is None]
        if self.running():
            return
        self.folder.mkdir(parents=True, exist_ok=True, mode=0o700)
        if self.log_file.exists():
            os.replace(self.log_file, self.log_file.with_name("broker.log.1"))
        with open(self.log_file, "ab") as log:
            self.process = subprocess.Popen(
                [sys.executable, "-P", str(MAIN)], stdin=subprocess.PIPE, stdout=subprocess.DEVNULL, stderr=log,
                env=_passed(os.environ), cwd=str(self.folder), start_new_session=os.name == "posix")
        line = json.dumps(dict(self._orders, gateway_pid=os.getpid())).encode() + b"\n"
        self._let_go.set()                              # of one that ended by itself
        self._let_go = threading.Event()
        threading.Thread(target=self._hold, args=(self.process, line, self._let_go), daemon=True).start()

    @staticmethod
    def _hold(process: subprocess.Popen, line: bytes, let_go: threading.Event) -> None:
        """Hand the orders over, then keep the pipe open until told otherwise."""
        try:
            process.stdin.write(line)
            process.stdin.flush()
            let_go.wait()
        except OSError:
            logger.warning("ctx_discord_policy: the broker ended before it was told what to do; its log: broker.log")
        try:
            process.stdin.close()
        except OSError:
            pass

    def stop(self, seconds: float = 0) -> None:
        """Tell it to end. With ``seconds``: wait that long for it, then end it."""
        process, self.process = self.process, None
        if process is None:
            return
        self._let_go.set()
        self._ending.append(process)
        if seconds:
            try:
                process.wait(seconds)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait()
