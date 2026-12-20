"""4.2.6, after the second review (NB1): the look's question about the lock of Hermes' session registry, beside
Hermes' own registry in one process, as in the gateway.

Hermes' ``hermes_cli.active_sessions`` (its real ``try_acquire_active_session`` and ``release_active_session``: the
registry file under ``_FileLock``, a liveness check of each entry, a write through a new file with fsync) claims and
lets go the turns of other members of the member profile beside 20 standing sessions, threads of CPU work run (what
the checks of other profiles do in the gateway's thread pool, stood in for by the look's own YAML shape), and the look
asks the lock as the runtime hook does at every member's message (``held_locks``) and as the check does (``_held``),
as often as it can. Not once a finding. The second review measured five tries 20 ms apart there: named in 0.9 to 19 %
of the questions, while only Hermes held the lock (35 to 200 ms at the median, 919 ms at most). Red before: named.
"""

from __future__ import annotations

import os
import subprocess
import sys
import threading
import time
from pathlib import Path

import pytest

pytestmark = pytest.mark.skipif(sys.platform == "win32", reason="no flock here")


def _registry(hermes, home: Path):
    """Hermes' registry module, with each hold of its lock timed (seconds, appended to the returned list)."""
    from hermes_cli import active_sessions as reg

    holds: list[float] = []
    since = threading.local()
    real = reg._flock

    def timed(fh, *, lock, timeout=None):
        if not lock and getattr(since, "t", None) is not None:
            holds.append(time.perf_counter() - since.t)
            since.t = None
        real(fh, lock=lock, timeout=timeout)
        if lock:
            since.t = time.perf_counter()
    return reg, holds, timed


@pytest.mark.parametrize("cpu", [1, 4])
def test_hermes_own_registry_under_load_is_never_named(hermes, tmp_path, monkeypatch, cpu):
    from dsp import hermes_api

    home = tmp_path / "members"
    (home / "runtime").mkdir(parents=True)
    reg, holds, timed = _registry(hermes, home)
    monkeypatch.setattr(reg, "_flock", timed)

    def claim(session_id):
        lease, _refusal = reg.try_acquire_active_session(session_id=session_id, surface="gateway:discord", config=None,
                                                         metadata={"platform": "discord"}, registry_home=home)
        return lease

    standing = [claim(f"standing-{number}") for number in range(20)]
    assert all(standing)
    holds.clear()
    stop = time.monotonic() + 12.0
    counts = {"message": 0, "check": 0, "named": 0, "turns": 0}

    def turns():
        number = 0
        while time.monotonic() < stop:
            lease = claim(f"turn-{number}")
            if lease is not None:
                reg.release_active_session(lease)
            counts["turns"] += 1
            number += 1
            time.sleep(0.005)

    text = "a: [" + ", ".join(str(i) for i in range(3000)) + "]\n"

    def work():
        while time.monotonic() < stop:
            hermes_api._yaml_shape(text, [], [])

    def ask(kind, question):
        while time.monotonic() < stop:
            found = question(home)
            counts[kind] += 1
            counts["named"] += bool(found)

    threads = ([threading.Thread(target=turns)] + [threading.Thread(target=work) for _ in range(cpu)]
               + [threading.Thread(target=ask, args=("message", hermes_api.held_locks)) for _ in range(2)]
               + [threading.Thread(target=ask, args=("check", hermes_api._held))])
    for thread in threads:
        thread.start()
    for thread in threads:
        thread.join()
    for lease in standing:
        reg.release_active_session(lease)
    longest = max(holds, default=0.0)
    report = dict(counts, holds=len(holds), longest_hold_ms=round(longest * 1000, 1))
    assert counts["turns"] >= 5 and counts["message"] >= 5 and counts["check"] >= 2, report
    assert counts["named"] == 0, report
    # the bounds wait out the longest hold measured here at least twice over (0.9 s at most measured for them)
    assert longest * 2 < hermes_api.HELD_AFTER_OTHER < hermes_api.HELD_AFTER, report


def test_a_lock_another_process_keeps_beside_hermes_registry_is_named(hermes, tmp_path, monkeypatch):
    """The other half (the class review's B1): a process of its own takes the lock and keeps it; the look names it,
    at a message and at the check, once it has stayed held ``HELD_AFTER_OTHER`` (shortened here), and Hermes' own claim
    beside it would wait without end (it is not asked here: it would hold this test)."""
    from dsp import hermes_api

    monkeypatch.setattr(hermes_api, "HELD_AFTER_OTHER", 1.5, raising=False)
    home = tmp_path / "members"
    (home / "runtime").mkdir(parents=True)
    reg, _holds, _timed = _registry(hermes, home)
    lease, _refusal = reg.try_acquire_active_session(session_id="standing", surface="gateway:discord", config=None,
                                                     metadata={"platform": "discord"}, registry_home=home)
    reg.release_active_session(lease)
    path = home / "runtime" / "active_sessions.lock"
    assert path.is_file()
    holder = subprocess.Popen([sys.executable, "-c", "import fcntl, sys, time; f = open(sys.argv[1], 'a+b'); "
                               "fcntl.flock(f, fcntl.LOCK_EX); print('held', flush=True); time.sleep(600)", str(path)],
                              stdout=subprocess.PIPE, text=True)
    try:
        assert holder.stdout.readline().strip() == "held"
        assert hermes_api.held_locks(home) == [(path, hermes_api.HELD)]
        assert hermes_api.home_unreadable(home) == [(path, hermes_api.HELD)]
    finally:
        holder.kill()
        holder.wait()
    assert hermes_api.held_locks(home) == []
    assert os.path.exists(path)
