"""The gateway's side of the broker as tests play it: starts one broker with one member profile and talks to it the way
Hermes' proxy mode does. Used with a real Hermes (``tests/second_hermes``) and with a stand-in for it
(``tests/unit``)."""

from __future__ import annotations

import http.client
import json
import os
import re
import sys
import threading
import time
from pathlib import Path

from . import stacks

KEY = "the-gateways-key-for-members-0123456789"


def processes() -> dict[int, tuple[int, str]]:
    """Every process of this machine or container: ``{pid: (parent, state)}``."""
    found = {}
    for name in os.listdir("/proc"):
        if name.isdigit():
            try:
                fields = Path(f"/proc/{name}/stat").read_text(errors="replace").rpartition(")")[2].split()
            except OSError:
                continue
            found[int(name)] = (int(fields[1]), fields[0])
    return found


def below(pid: int) -> set[int]:
    """``pid``'s processes, theirs, and so on."""
    every, found = processes(), {pid}
    while True:
        more = {p for p, (parent, _) in every.items() if parent in found} - found
        if not more:
            return found - {pid}
        found |= more


def _children(pid: int) -> set[int]:
    return {p for p, (parent, _) in processes().items() if parent == pid}


def gone(pids: set[int], seconds: float) -> dict[int, str]:
    """Which of ``pids`` are still there after at most ``seconds``, with their state and command line (a zombie is gone:
    nobody has asked for it yet)."""
    until = time.monotonic() + seconds
    while True:
        every = processes()
        left = [p for p in pids if p in every and every[p][1] not in "ZX"]
        if not left or time.monotonic() > until:
            return {p: f"{every[p]} {_line(p)}" for p in left}
        time.sleep(0.05)


def _line(pid: int) -> str:
    try:
        return Path(f"/proc/{pid}/cmdline").read_bytes().replace(b"\0", b" ").decode(errors="replace")
    except OSError:
        return "?"


def makes_sockets_elsewhere() -> bool:
    """Whether this kernel lets one process make the sockets of another, with the ports it may have (Linux 6.3). By its
    number: one that can and does not is no reason to leave out a test."""
    if not sys.platform.startswith("linux") or os.uname().machine not in ("x86_64", "aarch64"):
        return False
    return tuple(map(int, re.findall(r"\d+", os.uname().release)[:2])) >= (6, 3)


class World:
    """``folder``: the plugin's folder of the broker; ``settings``: the broker's; the rest as ``Member``."""

    def __init__(self, folder: Path, settings: dict, key: str = KEY, **member) -> None:
        from dsp.broker.launch import Broker
        from dsp.broker.second_hermes import Member

        self.folder, self.key, self.pid = Path(folder), key, 0
        self.member = Member(name="members", folder=self.folder / "members", key=key, **member)
        self.home = self.member.folder / "run" / "hermes"
        self.broker = Broker(port=0, folder=self.folder, settings=settings, members=[self.member])

    def aside(self) -> list[Path]:
        """The folders that were laid aside, the oldest first; the state says the same."""
        found = sorted((self.member.folder / "set-aside").glob("*/run"))
        assert [str(p.parent) for p in found] == [e["folder"] for e in self.status().get("set_aside", [])]
        return found

    @property
    def port(self) -> int:
        return self.broker.port

    @port.setter
    def port(self, port: int) -> None:
        self.broker.port = port

    def status(self) -> dict:
        """What the running broker wrote; an earlier one's is none. ``pid``: the broker's, where it is not our child."""
        try:
            said = json.loads((self.folder / "broker.json").read_text())
            if (self.broker.process.pid if self.broker.process else self.pid) in (0, said["pid"]):
                return said["members"]["members"]
        except (OSError, ValueError, KeyError):
            pass
        return {"state": "?", "starts": 0, "pid": None}

    def until(self, state: str, seconds: float, starts: int = 0) -> dict:
        end = time.monotonic() + seconds
        while time.monotonic() < end:
            status = self.status()
            if status["state"] == state and status["starts"] >= starts:
                return status
            assert self.broker.running(), self.log()
            time.sleep(0.05)
        raise AssertionError(f"not {state} after {seconds} s: {self.status()}\n{self.log()}")

    def log(self) -> str:
        text = ""
        for path in (self.folder / "broker.log", self.member.folder / "second.log"):
            if path.exists():
                text += f"--- {path.name}\n{path.read_text(errors='replace')[-6000:]}\n"
        return text + stacks.of(self.home, self.status().get("pid"))

    def ask(self, text: str, session: str = "s1", *, key: "str | None" = None, give_up_after: float = 0) -> dict:
        """One message as Hermes' proxy mode sends it: ``{"status", "text", "done", "seconds"}``. The broker says something each
        second for as long as it is at it, so there is an end here as well."""
        began = time.monotonic()
        link = http.client.HTTPConnection("127.0.0.1", self.port, timeout=give_up_after or 600)
        body = {"model": "hermes-agent", "stream": True, "messages": [
            {"role": "system", "content": "You talk to members."}, {"role": "user", "content": text}]}
        link.request("POST", "/v1/chat/completions", json.dumps(body), {
            "Authorization": f"Bearer {self.key if key is None else key}", "Content-Type": "application/json",
            "X-Hermes-Session-Id": session})
        answer, said, done = link.getresponse(), "", False
        try:
            for line in answer:
                if give_up_after and time.monotonic() - began > give_up_after:
                    break
                assert time.monotonic() - began < 600, f"no answer to {text!r} after 600 s\n{self.log()}"
                if line.startswith(b"data: ") and line.strip() != b"data: [DONE]":
                    said += json.loads(line[6:])["choices"][0]["delta"].get("content", "")
                done = done or line.strip() == b"data: [DONE]"
        except TimeoutError:
            assert give_up_after
        link.close()
        return {"status": answer.status, "text": said, "done": done, "seconds": time.monotonic() - began}

    def ask_meanwhile(self, text: str, session: str) -> "Asked":
        return Asked(self, text, session)


class Asked(threading.Thread):
    """A message whose answer is waited for later (:meth:`answer`)."""

    def __init__(self, world: World, text: str, session: str) -> None:
        super().__init__(daemon=True)
        self.world, self.text, self.session, self.result = world, text, session, None
        self.start()

    def run(self) -> None:
        self.result = self.world.ask(self.text, self.session)

    def answer(self, seconds: float) -> dict:
        self.join(seconds)
        assert self.result is not None, f"no answer to {self.text!r} after {seconds} s\n{self.world.log()}"
        return self.result
