"""The gateway's side: start the broker, see whether it runs, end it. NOT CALLED by anything yet.

    broker = Broker(port=…, folder=…, settings=…, members=[…])
    broker.start()          # returns at once; again after it ended; harmless while it runs
    broker.running()        # asked before a member's message is let through
    broker.stop()           # members get no answers for now; a gateway that just ends needs no call
    broker.close()          # the same for good, the port included: when the plugin is unloaded

Hermes' proxy mode sends the member profile's key and the message to whatever listens on the port, and has no way to ask
who that is (it speaks HTTP over TCP and nothing else, so no socket in a closed folder either). So the port is never
anybody else's: **this process opens it and keeps it**, and hands the open socket to each broker it starts. No other
process can open it while this one lives, whether a broker runs or has just died. Where somebody else has it already,
:meth:`Broker.start` fails and :meth:`Broker.running` stays false.

Nothing here waits (but :meth:`Broker.stop` when told to): it is called on the gateway's event loop. A plain ``Popen``,
whose pipe is the only tie between the two: its closing, by whatever end of the gateway, ends the broker and all it
started. One thread holds the pipe, as writing to it may wait; another turns callers away while no broker runs.
"""

from __future__ import annotations

import importlib.util
import json
import logging
import os
import selectors
import socket
import subprocess
import sys
import threading
from dataclasses import asdict
from pathlib import Path
from typing import Any, Iterable, Mapping, Optional

from .keeper import regain
from .second_hermes import Member, _passed

logger = logging.getLogger("ctx_discord_policy")

MAIN = Path(__file__).resolve().with_name("main.py")


def hermes_code(root: Path) -> tuple[str, ...]:
    """Where this process imports Hermes from, for a second one: the folder of its code first, then what else is on the
    path. Folders of the Hermes root ``root`` count only where Hermes itself lies there."""
    spec = importlib.util.find_spec("hermes_cli")
    code = [os.path.dirname(p) for p in (spec.submodule_search_locations or [])] if spec else []
    top = os.path.realpath(root)
    trusted = [os.path.realpath(p) for p in (*code, sys.prefix, sys.base_prefix)]
    for path in sys.path:
        real = os.path.realpath(path or os.curdir)
        if path and os.path.exists(real) and (
                not _within(real, top) or any(_within(real, t) for t in trusted)):
            code.append(path)
    return tuple(dict.fromkeys(os.path.abspath(p) for p in code))


def _within(path: str, folder: str) -> bool:
    return path == folder or path.startswith(folder.rstrip(os.sep) + os.sep)


def _listen(port: int) -> socket.socket:
    """The port, for this process alone. Raises ``OSError`` where another one has it."""
    sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    try:
        if os.name == "posix":                          # connections of an earlier gateway may still be closing
            sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        else:                                           # there the same option would let another process take it
            sock.setsockopt(socket.SOL_SOCKET, socket.SO_EXCLUSIVEADDRUSE, 1)
        sock.bind(("127.0.0.1", port))
        sock.listen(socket.SOMAXCONN)
        sock.setblocking(False)                         # the broker's event loop needs it so, and shares the setting
    except OSError:
        sock.close()
        raise
    return sock


class Broker:
    """``port`` 0: one the system picks, in :attr:`port` after the first start. ``shut``: ports of the gateway's own that no
    second Hermes may connect to, beside those the broker keeps them from by itself."""

    def __init__(self, *, port: int, folder: Path, settings: Mapping[str, Any], members: Iterable[Member],
                 shut: Iterable[int] = ()) -> None:
        self.port, self.folder = port, Path(folder).absolute()  # the broker works in a folder of its own
        self.status_file, self.log_file = self.folder / "broker.json", self.folder / "broker.log"
        self.change(settings=settings, members=members, shut=shut)
        self.process: Optional[subprocess.Popen] = None
        self._listener: Optional[socket.socket] = None
        self._latest: Optional[subprocess.Popen] = None         # the one started last, ended or not
        self._starting = threading.Lock()               # held while one is started, and while a caller is turned away
        self._let_go = threading.Event()
        self._ending: list[subprocess.Popen] = []

    def change(self, *, settings: Mapping[str, Any], members: Iterable[Member], shut: Iterable[int] = ()) -> None:
        """What the next broker serves: ``stop()`` and ``start()`` put it into effect, and the port stays ours."""
        self._orders = {"status_file": str(self.status_file), "log_file": str(self.log_file), "shut": sorted(shut),
                        "settings": dict(settings), "members": [dict(asdict(m), folder=str(Path(m.folder).absolute()))
                                                             for m in members]}

    def running(self) -> bool:
        """Whether a member's message may go to the port: it is this process' own, and a broker answers there."""
        return self._listener is not None and self.process is not None and self.process.poll() is None

    def status(self) -> dict[str, Any]:
        """What the broker this process started says about itself; empty while it has said nothing. The file of an
        earlier one says nothing about this one."""
        regain(os.path.realpath(self.folder))
        regain(str(self.status_file), folder=False)
        try:
            said = json.loads(self.status_file.read_text(encoding="utf-8"))
            return said if self.process is not None and said["pid"] == self.process.pid else {}
        except (OSError, ValueError, KeyError, TypeError):
            return {}

    def start(self) -> None:
        """Raises ``OSError`` where another process has the port or the broker cannot be started: nothing may go to the
        port then, and it can be called again. One that was told to end is no hindrance: the new one waits for its
        folders."""
        self._ending = [p for p in self._ending if p.poll() is None]
        if self.running():
            return
        if self._listener is None:
            self._listener = _listen(self.port)
            self.port = self._listener.getsockname()[1]
        self.folder.mkdir(parents=True, exist_ok=True, mode=0o700)
        regain(os.path.realpath(self.folder))
        if self.log_file.exists():
            os.replace(self.log_file, self.log_file.with_name("broker.log.1"))
        handed = {"pass_fds": [self._listener.fileno()], "start_new_session": True} if os.name == "posix" else {}
        log = os.open(self.log_file, os.O_WRONLY | os.O_CREAT | os.O_APPEND, 0o600)
        try:
            with self._starting:
                self.process = self._latest = subprocess.Popen(
                    [sys.executable, "-P", str(MAIN)], stdin=subprocess.PIPE, stdout=subprocess.DEVNULL, stderr=log,
                    env=_passed(os.environ), cwd=str(self.folder), **handed)
        except OSError:
            if self._latest is None:                    # nobody is there to turn callers away
                self._listener.close()
                self._listener = None
            raise
        finally:
            os.close(log)
        listener = self._listener.fileno() if handed else self._listener.share(self.process.pid).hex()
        line = json.dumps(dict(self._orders, listener=listener, gateway_pid=os.getpid())).encode() + b"\n"
        self._let_go.set()                              # of one that ended by itself
        self._let_go = threading.Event()
        threading.Thread(target=self._hold, args=(self.process, line, self._let_go), daemon=True).start()
        threading.Thread(target=self._turn_away, args=(self.process, self._listener), daemon=True).start()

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

    def _turn_away(self, process: subprocess.Popen, listener: socket.socket) -> None:
        """From the end of ``process`` to the start of the next one: whoever calls is hung up on, unheard. The port is
        still open, and Hermes would wait half an hour for an answer."""
        process.wait()
        with selectors.DefaultSelector() as calls:
            try:
                calls.register(listener, selectors.EVENT_READ)
            except (OSError, ValueError):               # closed in the meantime
                return
            while True:
                called = calls.select(1.0)
                with self._starting:                    # a caller the next broker is there for is left to that
                    if self._latest is not process or listener.fileno() < 0:
                        return
                    if called:
                        try:
                            listener.accept()[0].close()
                        except OSError:                 # hung up by itself
                            pass

    def stop(self, seconds: float = 0) -> None:
        """Tell it to end. With ``seconds``: wait that long for it, then end it. The port stays ours, and callers are
        turned away."""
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

    def close(self, seconds: float = 0) -> None:
        """:meth:`stop`, and give the port back. Nothing may be sent to it from then on."""
        self.stop(seconds)
        with self._starting:
            listener, self._listener = self._listener, None
            if listener is not None:
                listener.close()
