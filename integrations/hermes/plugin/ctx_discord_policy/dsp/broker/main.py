"""The broker process: ``python -P main.py``, started by the gateway (``launch.py``) and ended by its end.

Standard input: one line of JSON, what to serve (:func:`parse`), keys included: that way none is on a command line or
in a file. After it nothing more comes, and the end of the input means that the gateway is gone, however it went. The
port it answers on is the gateway's: it gets the open socket from there and opens none itself (``launch.py`` says why).
Its log is standard error, a file the gateway's side opens; what it is doing stands in the status file.
"""

from __future__ import annotations

import asyncio
import json
import logging
import os
import socket
import sys
import threading
import time
from pathlib import Path
from typing import Any

if __package__ in (None, ""):                           # run as a file: the plugin's folder makes it a package again
    sys.path.insert(0, str(Path(__file__).resolve().parents[2]))
    __package__ = "dsp.broker"

from dsp.broker.confine import no_core_dump  # noqa: E402
from dsp.broker.keeper import Log, adopt_orphans, open_enough, regain  # noqa: E402
from dsp.broker.second_hermes import Member, Reserve, SecondHermes, _when, confined  # noqa: E402
from dsp.broker.settings import Settings, read  # noqa: E402

logger = logging.getLogger("ctx_discord_policy.broker")

UPKEEP = 5.0            # seconds between two looks at what is idle, at the gateway and at who may open the files


def parse(line: str) -> tuple[Any, int, Path, Path, Settings, list[Member], list[int], list[str]]:
    """``(the socket as it was handed over, gateway's process, status file, log, settings, members, ports of the gateway's no
    second Hermes may connect to, what was wrong with the settings)``."""
    raw = json.loads(line)
    settings, wrong = read(raw.get("settings") or {})
    members = [Member(name=m["name"], folder=Path(m["folder"]), key=m["key"], env=m.get("env") or {},
                      files=m.get("files") or {}, code=tuple(m.get("code") or ()),
                      keep_out=tuple(m.get("keep_out") or ()), **{k: m[k] for k in ("module", "path") if k in m},
                      **({"argv": tuple(m["argv"])} if "argv" in m else {})) for m in raw["members"]]
    if len({m.key for m in members}) != len(members) or not all(m.key for m in members):
        raise ValueError("each member profile needs a key of its own")
    return (raw["listener"], int(raw["gateway_pid"]), Path(raw["status_file"]), Path(raw["log_file"]), settings,
            members, [int(number) for number in raw.get("shut") or ()], wrong)


class Broker:
    def __init__(self, listener: socket.socket, gateway: int, status: Path, log: Path, settings: Settings,
                 members: list[Member], shut: list[int]) -> None:
        from dsp.broker.server import Server
        from dsp.broker.turns import Turns

        self.listener, self.port = listener, int(listener.getsockname()[1])
        self.gateway, self.status, self.log, self.settings, self.shut = gateway, status, log, settings, shut
        self.over = asyncio.Event()
        self.open_to_us()
        self._written: dict[str, Any] = {}
        self.reserve = Reserve(log.parent, settings.disk_free())
        self.helpers = {m.name: SecondHermes(m, settings, self._write_status, self._up(m.name), len(members), log.parent,
                                             self.reserve, self._ports, which) for which, m in enumerate(members)}
        self.turns = Turns(self.helpers)
        self.server = Server({m.name: m for m in members}, self.turns)

    def _up(self, name: str) -> Any:
        async def settle(life: Any) -> None:
            await self.turns.settle(self.helpers[name], life)
        return settle

    def _ports(self) -> list[int]:
        """Where no second Hermes has anything to look for, but at its own: the gateway's, this process' and those of the
        second Hermes. These are kept from the start on, and so is the one each of them has next, if another program takes
        its own."""
        return [*self.shut, self.port, *(number for second in self.helpers.values() for number in second.port.all())]

    def open_to_us(self) -> None:
        """Before anything here is opened, and now and then: a second Hermes that could close these files to this user
        would hold up every member profile, and those of the next gateway (``keeper.regain``). What belongs to one
        profile: ``SecondHermes.open_to_us``."""
        regain(os.path.realpath(self.log.parent))
        for file in (self.status, self.log, self.log.with_name(self.log.name + ".1")):
            regain(str(file), folder=False)

    async def serve(self) -> None:
        # Kept open to the very end, also by a broker whose gateway was killed: the port is nobody else's before the last
        # second Hermes is gone, which could take it and be sent what the next gateway has for the next broker.
        held = self.listener.dup()
        await self.server.listen(self.listener)
        logger.info("listening on 127.0.0.1:%d", self.port)
        for second in self.helpers.values():
            second.start_now()
        try:
            while not self.over.is_set():
                try:
                    await asyncio.wait_for(self.over.wait(), UPKEEP)
                except asyncio.TimeoutError:
                    pass
                if os.name == "posix" and os.getppid() != self.gateway:
                    self.over.set()                     # its pipe may be held open by a process it forked
                self.open_to_us()
                for second in self.helpers.values():
                    second.open_to_us()
                    second.rest()
                self.reserve.give_back()
                self._bound_log()
                self._write_status()
        finally:
            await asyncio.gather(self.server.close(), *(second.close() for second in self.helpers.values()),
                                 return_exceptions=True)
            self.reserve.give_back(now=True)
            self._write_status()
            held.close()

    def _bound_log(self) -> None:
        """This process' own log is its standard error. A full one is put aside and a new one begun; nothing is copied, as
        every member profile's answers wait here meanwhile. Where no file can be opened any more, which is when most is
        written into it, the full one is emptied: else it would fill the disk."""
        try:
            if os.fstat(2).st_size <= self.settings.member_log_mb * (1 << 20) / 2:
                return
            try:
                Log(str(self.log), 0)
            except OSError as exc:
                os.ftruncate(2, 0)
                logger.warning("%s cannot be begun anew, and was emptied: %s", self.log, exc)
        except OSError:
            logger.warning("%s cannot be bounded", self.log, exc_info=True)

    def _write_status(self) -> None:
        """What ``status`` and ``/policy`` can show without asking this process. No key, no message. A profile that is
        held and every folder that was laid aside stand here for as long as that is so, with the reason, the time and
        the place: it is the operator who has to do something about them, and the log forgets."""
        members = {}
        for name, second in self.helpers.items():
            life = second.life
            members[name] = {
                "state": second.state, "why": second.why, "since": _when(second.since), "starts": second.starts,
                "out_of_memory": second.ran_out,
                "failures": second.failures, "folder": str(second.run), "set_aside": second.laid_aside(),
                "turns_running": second.at_work, "pid": life.pid if life else None,
                "answered": life.answered if life else 0,
                "confined": bool(life) and confined(life.limits),
                "limits": dict(life.limits) if life else {}}   # its own: else a later word is no change
        data = {"pid": os.getpid(), "port": self.port, "gateway_pid": self.gateway, "members": members}
        if data == self._written:
            return
        fresh = self.status.with_name(self.status.name + ".new")
        self.open_to_us()
        try:
            fresh.unlink(missing_ok=True)               # one that a broker left which ended here may be closed
            fresh.write_text(json.dumps(data, indent=1), encoding="utf-8")
            os.replace(fresh, self.status)
            self._written = data
        except OSError:
            logger.warning("%s cannot be written", self.status, exc_info=True)


async def _main(line: str) -> None:
    handed, gateway, status, log, settings, members, shut, wrong = parse(line)
    listener = socket.socket(fileno=handed) if isinstance(handed, int) else socket.fromshare(bytes.fromhex(handed))
    for sentence in wrong:
        logger.warning("setting %s", sentence)
    alone = await _only_one(log.with_name("broker.lock"))
    broker, loop = Broker(listener, gateway, status, log, settings, members, shut), asyncio.get_running_loop()

    def wait_for_the_end() -> None:
        while sys.stdin.readline():
            pass
        loop.call_soon_threadsafe(broker.over.set)
        # It ends by itself within this time. Where it does not, its end ends the keepers, and they the rest.
        time.sleep(settings.member_end_seconds + 2 * settings.member_stop_seconds + UPKEEP)
        logger.error("did not end by itself")
        os._exit(1)

    threading.Thread(target=wait_for_the_end, daemon=True).start()
    for number in _signals():
        loop.add_signal_handler(number, broker.over.set)
    await broker.serve()
    logger.info("ended")
    del alone
    _leave(0)


async def _only_one(lock: Path) -> Any:
    """Waits for an earlier broker that is on its way out: it still writes what this one goes on from. The open file is
    the lock; the kernel gives it back however a broker ends. Callers wait at the port meanwhile."""
    try:
        import fcntl
    except ImportError:                                 # Windows
        return None
    regain(os.path.realpath(lock.parent))
    regain(str(lock), folder=False)
    held = open(lock, "ab")
    while True:
        try:
            fcntl.flock(held, fcntl.LOCK_EX | fcntl.LOCK_NB)
            return held
        except BlockingIOError:
            await asyncio.sleep(0.05)


def _leave(code: int) -> None:
    """Without waiting for a thread that may hang in a folder of the second Hermes."""
    logging.shutdown()
    os._exit(code)


def _signals() -> list[int]:
    import signal

    return [signal.SIGTERM, signal.SIGINT, signal.SIGHUP] if os.name == "posix" else []


def main() -> None:
    logging.basicConfig(stream=sys.stderr, level=logging.INFO, format="%(asctime)s %(levelname)s %(message)s")
    os.umask(0o077)
    adopt_orphans()
    open_enough()
    no_core_dump()                                      # it would hold the keys; the processes it starts inherit this
    try:
        asyncio.run(_main(sys.stdin.readline()))
    except Exception:                                   # health: allow BLE001 -- the last thing this process says
        logger.exception("the broker ended with an error")
    _leave(1)


if __name__ == "__main__":
    main()
