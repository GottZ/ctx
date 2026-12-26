"""Where a second Hermes stands that a test has waited for in vain: every wait of ``tests/second_hermes`` ends with this, and
not with the clock alone. A process that has no memory left lives and says nothing, so "for as long as it lives" is no end."""

from __future__ import annotations

import asyncio
import faulthandler
import json
import os
import signal
import subprocess
import sys
import time
from pathlib import Path
from typing import Any, Awaitable, Mapping, NoReturn

STACKS = ("logs", "gateway_faulthandler.log")       # below its home (Hermes' ``gateway/run_startup.py``)


def of(home: Path, pid: "int | None", seconds: float = 5) -> str:
    """The stacks of all its threads. Hermes has that written into a file of its own at a SIGUSR2 (``faulthandler``), which takes
    no memory and no thread and waits for none; to a process that has not opened that file the signal would be the end."""
    file = Path(home).joinpath(*STACKS)
    if not pid or not file.exists() or not _is_of(pid, home):
        return f"no stacks: process {pid}, {file} {'is' if file.exists() else 'is not'} there"
    before, until, has = file.stat().st_size, time.monotonic() + seconds, 0
    try:
        os.kill(pid, signal.SIGUSR2)
    except ProcessLookupError:
        return f"process {pid} has ended"
    while time.monotonic() < until and not (has > before and file.stat().st_size == has):
        has = file.stat().st_size
        time.sleep(0.2)
    with open(file, "rb") as written:
        written.seek(before)
        return f"process {pid} stands at:\n{written.read().decode(errors='replace')}"


def _is_of(pid: int, home: Path) -> bool:
    """Whether this process has that home, and not one that has got the number since."""
    try:
        return any(os.fsencode(str(home)) in Path(f"/proc/{pid}/{name}").read_bytes() for name in ("environ", "cmdline"))
    except OSError:
        return False


def of_the_member(root: Path) -> str:
    """The same of the one a gateway with this Hermes root has for the profile ``members``, and what its broker says of it."""
    there = Path(root) / "plugin-data" / "ctx_discord_policy"
    try:
        state = json.loads((there / "broker" / "broker.json").read_text(encoding="utf-8"))["members"]["members"]
    except (OSError, ValueError, KeyError) as exc:
        return f"no second Hermes: {exc!r}"
    log = there / "broker" / "broker.log"
    said = log.read_text(encoding="utf-8", errors="replace")[-3000:] if log.exists() else "no log"
    return f"{state}\n{of(there / 'members' / 'members' / 'run' / 'hermes', state.get('pid'))}\nthe broker's log:\n{said}"


def stop(what: str, root: Path) -> NoReturn:
    """Ends this very process, a gateway of the suite, and says where the second Hermes stands."""
    sys.stdout.flush()
    print(f"{what}\n{of_the_member(root)}", file=sys.stderr, flush=True)
    os._exit(3)


async def within(seconds: float, doing: Awaitable, what: str, root: Path) -> Any:
    """What ``doing`` gives. Where that takes longer than ``seconds``: :func:`stop`, without waiting for it to give up."""
    task = asyncio.ensure_future(doing)
    if not (await asyncio.wait({task}, timeout=seconds))[0]:
        stop(f"{what}: nothing after {seconds:g} s", root)
    return task.result()


def of_this_one() -> None:
    """A gateway of the suite, asked by :func:`run` where it stands."""
    faulthandler.register(signal.SIGUSR2, all_threads=True)


def run(command: "list[str]", seconds: float, env: Mapping[str, str], root: Path) -> "subprocess.CompletedProcess[str]":
    """A gateway of the suite (:func:`of_this_one`) with this Hermes root, from its start to its end. One that has not ended after
    ``seconds`` is ended, with a word on where it stood and where its second Hermes did."""
    process = subprocess.Popen(command, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, errors="replace", env=env)
    try:
        out, err = process.communicate(timeout=seconds)
    except subprocess.TimeoutExpired:
        there = of_the_member(root)
        process.send_signal(signal.SIGUSR2)
        time.sleep(2)
        process.kill()
        out, err = process.communicate()
        err += f"\nit had not ended after {seconds:g} s; its second Hermes:\n{there}"
        return subprocess.CompletedProcess(command, process.returncode or 3, out, err)      # it may have come to its end since
    return subprocess.CompletedProcess(command, process.returncode, out, err)
