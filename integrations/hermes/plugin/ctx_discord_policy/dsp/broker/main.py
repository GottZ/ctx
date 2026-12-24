"""The broker process: ``python -P main.py``, started by the gateway (``launch.py``) and ended by its end.

Standard input: one line of JSON, what to serve (:func:`parse`), keys included: that way none is on a command line or
in a file. After it nothing more comes, and the end of the input means that the gateway is gone, however it went. Its
log is standard error, a file the gateway's side opens; what it is doing stands in the status file.
"""

from __future__ import annotations

import asyncio
import json
import logging
import os
import sys
import threading
import time
from pathlib import Path
from typing import Any

if __package__ in (None, ""):                           # run as a file: the plugin's folder makes it a package again
    sys.path.insert(0, str(Path(__file__).resolve().parents[2]))
    __package__ = "dsp.broker"

from dsp.broker.confine import no_core_dump  # noqa: E402
from dsp.broker.keeper import adopt_orphans  # noqa: E402
from dsp.broker.second_hermes import Member, SecondHermes, confined, trim  # noqa: E402
from dsp.broker.settings import Settings, read  # noqa: E402

logger = logging.getLogger("ctx_discord_policy.broker")

UPKEEP = 5.0            # seconds between two looks at what is idle and at the gateway


def parse(line: str) -> tuple[int, int, Path, Path, Settings, list[Member], list[str]]:
    """``(port, gateway's process, status file, log, settings, members, what was wrong with the settings)``."""
    raw = json.loads(line)
    settings, wrong = read(raw.get("settings") or {})
    members = [Member(name=m["name"], folder=Path(m["folder"]), key=m["key"], env=m.get("env") or {},
                      files=m.get("files") or {}, code=tuple(m.get("code") or ()),
                      keep_out=tuple(m.get("keep_out") or ()), **{k: m[k] for k in ("module", "path") if k in m},
                      **({"argv": tuple(m["argv"])} if "argv" in m else {})) for m in raw["members"]]
    if len({m.key for m in members}) != len(members) or not all(m.key for m in members):
        raise ValueError("each member profile needs a key of its own")
    return (int(raw["port"]), int(raw["gateway_pid"]), Path(raw["status_file"]), Path(raw["log_file"]), settings,
            members, wrong)


class Broker:
    def __init__(self, port: int, gateway: int, status: Path, log: Path, settings: Settings,
                 members: list[Member]) -> None:
        from dsp.broker.server import Server
        from dsp.broker.turns import Turns

        self.port, self.gateway, self.status, self.log, self.settings = port, gateway, status, log, settings
        self.over = asyncio.Event()
        self._written: dict[str, Any] = {}
        self.seconds = {m.name: SecondHermes(m, settings, self._write_status, self._up(m.name)) for m in members}
        self.turns = Turns(self.seconds)
        self.server = Server({m.name: m for m in members}, self.turns)

    def _up(self, name: str) -> Any:
        async def settle(life: Any) -> None:
            await self.turns.settle(self.seconds[name], life)
        return settle

    async def serve(self) -> None:
        # The broker of a gateway that was just killed may still have the port while it ends.
        until = time.monotonic() + self.settings.member_start_seconds
        while True:
            try:
                self.port = await self.server.listen(self.port)
                break
            except OSError as exc:
                if time.monotonic() > until or self.over.is_set():
                    raise OSError(f"port {self.port}: {exc}") from exc
                await asyncio.sleep(0.2)
        logger.info("listening on 127.0.0.1:%d", self.port)
        for second in self.seconds.values():
            second.start_now()
        try:
            while not self.over.is_set():
                try:
                    await asyncio.wait_for(self.over.wait(), UPKEEP)
                except asyncio.TimeoutError:
                    pass
                if os.name == "posix" and os.getppid() != self.gateway:
                    self.over.set()                     # its pipe may be held open by a process it forked
                for second in self.seconds.values():
                    second.rest()
                trim(self.log)
                self._write_status()
        finally:
            await asyncio.gather(self.server.close(), *(second.close() for second in self.seconds.values()),
                                 return_exceptions=True)
            self._write_status()

    def _write_status(self) -> None:
        """What ``status`` and ``/policy`` can show without asking this process. No key, no message."""
        members = {}
        for name, second in self.seconds.items():
            life = second.life
            members[name] = {
                "state": second.state, "why": second.why, "starts": second.starts, "failures": second.failures,
                "turns_running": second.at_work, "pid": life.pid if life else None,
                "answered": life.answered if life else 0,
                "confined": bool(life) and confined(life.limits),
                "limits": life.limits if life else {}}
        data = {"pid": os.getpid(), "port": self.port, "gateway_pid": self.gateway, "members": members}
        if data == self._written:
            return
        fresh = self.status.with_name(self.status.name + ".new")
        try:
            fresh.write_text(json.dumps(data, indent=1), encoding="utf-8")
            os.replace(fresh, self.status)
            self._written = data
        except OSError:
            logger.warning("%s cannot be written", self.status, exc_info=True)


async def _main(line: str) -> None:
    port, gateway, status, log, settings, members, wrong = parse(line)
    for sentence in wrong:
        logger.warning("setting %s", sentence)
    broker, loop = Broker(port, gateway, status, log, settings, members), asyncio.get_running_loop()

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
    _leave(0)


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
    no_core_dump()                                      # it would hold the keys; the processes it starts inherit this
    try:
        asyncio.run(_main(sys.stdin.readline()))
    except Exception:                                   # health: allow BLE001 -- the last thing this process says
        logger.exception("the broker ended with an error")
    _leave(1)


if __name__ == "__main__":
    main()
