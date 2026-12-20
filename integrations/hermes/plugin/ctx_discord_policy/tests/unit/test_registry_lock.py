"""4.2.6, after the second review (NB1): the look asks the lock of Hermes' session registry
(``runtime/active_sessions.lock``, taken by the gateway without a time limit on its event loop) without ever naming a
healthy gateway, and still names a lock another process keeps.

The second review (executed in one process with Hermes' own registry and CPU threads): five tries 20 ms apart named
the lock "held by another process" in 0.9 to 19 % of the questions while only Hermes itself held it, for 35 to 200 ms
at the median under load; a member's message was dropped then, and at the check the whole profile for 10 s. What the
look asks now: whether the lock stays held, by a process other than the gateway, for ``HELD_AFTER`` seconds.
No Hermes needed here: a thread or a process of the test holds the lock as Hermes' ``_FileLock`` does
(``flock(LOCK_EX)``); ``tests/contract/test_registry_lock.py`` runs Hermes' own registry beside the look.
"""

from __future__ import annotations

import os
import random
import subprocess
import sys
import threading
import time
from pathlib import Path

import pytest
from unit.test_manage import world  # noqa: F401  (fixture)

from dsp import hermes_api

pytestmark = pytest.mark.skipif(not hasattr(os, "O_NONBLOCK") or sys.platform == "win32", reason="no flock here")

HELD = getattr(hermes_api, "HELD", "held by another process")


def _registry(world) -> tuple[Path, Path]:
    home = world.home("members")
    path = home / "runtime" / "active_sessions.lock"
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(b"")
    return home, path


def _hold_here(path: Path, seconds: float) -> threading.Thread:
    """A thread of this process that holds ``path``'s lock for ``seconds``, as Hermes' ``_FileLock`` takes it."""
    import fcntl

    taken = threading.Event()

    def run():
        with open(path, "a+b") as fh:
            fcntl.flock(fh.fileno(), fcntl.LOCK_EX)
            taken.set()
            time.sleep(seconds)
            fcntl.flock(fh.fileno(), fcntl.LOCK_UN)
    thread = threading.Thread(target=run, daemon=True)
    thread.start()
    assert taken.wait(10)
    return thread


def _hold_elsewhere(path: Path, seconds: float | None = None, wait: bool = True) -> subprocess.Popen:
    """A process of its own that takes ``path``'s lock (exclusive, waiting for it where ``wait``) and holds it for
    ``seconds`` (until it is killed where None). Returns once it holds the lock, or, where it waits, once it is about
    to ask for it."""
    code = ("import fcntl, sys, time; f = open(sys.argv[1], 'a+b'); print('asking', flush=True); "
            "fcntl.flock(f, fcntl.LOCK_EX); print('held', flush=True); "
            "time.sleep(float(sys.argv[2])); fcntl.flock(f, fcntl.LOCK_UN); print('free', flush=True); time.sleep(600)")
    holder = subprocess.Popen([sys.executable, "-c", code, str(path), str(600 if seconds is None else seconds)],
                              stdout=subprocess.PIPE, text=True)
    assert holder.stdout.readline().strip() == "asking"
    if wait:
        assert holder.stdout.readline().strip() == "held"
    return holder


def _end(holder: subprocess.Popen) -> None:
    holder.kill()
    holder.wait()


def test_the_gateways_own_hold_at_a_message_is_no_finding_and_waits_for_nothing(world):
    """The runtime hook asks the lock at every member's message, in the gateway's process, where Hermes takes it at
    every message that starts a turn and lets it go at its end: a lock this process holds is Hermes' own claim, never
    a finding, and the question does not wait for it (a hold of 2 s here; under load Hermes held it 200 ms at the
    median and 919 ms at most). Red before: named after five tries 20 ms apart."""
    home, path = _registry(world)
    thread = _hold_here(path, 2.0)
    started = time.monotonic()
    found = hermes_api.held_locks(home)
    took = time.monotonic() - started
    thread.join()
    assert found == [], found
    assert took < 1.0, took


def test_a_hold_of_this_process_is_no_finding_at_the_check(world):
    """The check (``home_unreadable``) runs in the gateway too, in its thread pool: a hold of its own process is
    Hermes' claim there as at a message, never a finding, and not waited for. Red before: named after 100 ms."""
    home, path = _registry(world)
    thread = _hold_here(path, 2.0)
    started = time.monotonic()
    found = hermes_api.home_unreadable(home)
    took = time.monotonic() - started
    thread.join()
    assert found == [], found
    assert took < 1.0, took


def test_a_hold_of_the_live_gateway_is_no_finding_beside_it(world, monkeypatch):
    """The plugin's ``check-profile`` and ``apply`` run beside the gateway, in a process of their own: a lock the live
    gateway of the profile's root holds (the pid Hermes' liveness reader names for the root) is its claim there too,
    and not waited for. A process of the test stands in for the gateway. Red before: named."""
    home, path = _registry(world)
    holder = _hold_elsewhere(path)
    monkeypatch.setattr(hermes_api, "live_gateway_pid",
                        lambda where: holder.pid if Path(where) == Path(world.root) else None)
    try:
        started = time.monotonic()
        assert hermes_api.held_locks(home) == []
        assert hermes_api.home_unreadable(home) == []
        assert time.monotonic() - started < 1.0
    finally:
        _end(holder)


def test_a_gateway_named_in_the_profiles_own_home_is_not_believed(world, monkeypatch):
    """The gateway's pid file and state record of the member profile's own home are written by whoever can write that
    home: a process of theirs named there as the profile's gateway, holding the lock, is named once the lock has
    stayed held ``HELD_AFTER_OTHER`` (shortened here). Only the default home's gateway is asked. Red before (this
    round's first build asked the profile's own home too)."""
    monkeypatch.setattr(hermes_api, "HELD_AFTER_OTHER", 1.0, raising=False)
    home, path = _registry(world)
    holder = _hold_elsewhere(path)
    monkeypatch.setattr(hermes_api, "live_gateway_pid",
                        lambda where: holder.pid if Path(where) == home else None)
    try:
        assert hermes_api.held_locks(home) == [(path, HELD)]
    finally:
        _end(holder)


def test_a_hold_of_another_process_that_ends_is_no_finding(world):
    """Another process may hold the lock for a moment where it is healthy: a Hermes of the same profile beside the
    gateway (its CLI claims a slot in the same registry), the plugin's own ``check-profile`` or ``apply``. A hold of
    1 s that ends is waited out, at a message and at the check. Red before: named."""
    home, path = _registry(world)
    holder = _hold_elsewhere(path, 1.0)
    try:
        assert hermes_api.held_locks(home) == []
    finally:
        _end(holder)
    holder = _hold_elsewhere(path, 1.0)
    try:
        assert hermes_api.home_unreadable(home) == []
    finally:
        _end(holder)


def test_a_hold_another_process_keeps_is_named_once_it_lasts_and_at_once_after(world, monkeypatch):
    """A lock another process keeps (the class review's B1: it stopped the gateway's event loop while the check
    passed) is named once it has stayed held ``HELD_AFTER`` seconds; while the same process keeps it, every later
    question names it at once (each message would wait ``HELD_AFTER_OTHER`` again else, in the gateway's thread pool).
    Let go, the profile passes. Red before: named after 100 ms, without waiting for it to last."""
    monkeypatch.setattr(hermes_api, "HELD_AFTER_OTHER", 1.0, raising=False)
    home, path = _registry(world)
    holder = _hold_elsewhere(path)
    try:
        started = time.monotonic()
        found = hermes_api.held_locks(home)
        took = time.monotonic() - started
        assert found == [(path, HELD)], found
        assert took >= 1.0, took
        time.sleep(1.5)                    # longer than HELD_GAP: the same holder, seen by the kernel's list
        started = time.monotonic()
        assert hermes_api.held_locks(home) == [(path, HELD)]
        assert hermes_api.home_unreadable(home) == [(path, HELD)]
        assert time.monotonic() - started < 0.5
    finally:
        _end(holder)
    assert hermes_api.held_locks(home) == []
    assert hermes_api.home_unreadable(home) == []


def test_a_lock_another_process_keeps_is_named_within_the_bounds_the_readme_gives(world):
    """With the bounds as they ship: a holder the kernel's list names is named after ``HELD_AFTER_OTHER`` (5 s), and
    neither bound is above what README and CHANGELOG say (5 s and 30 s; a bound of 600 s passed every other test, the
    independent look's mutant F-M7)."""
    assert hermes_api.HELD_AFTER_OTHER <= 5.0 and hermes_api.HELD_AFTER <= 30.0
    home, path = _registry(world)
    holder = _hold_elsewhere(path)
    try:
        started = time.monotonic()
        assert hermes_api.held_locks(home) == [(path, HELD)]
        assert 4.9 <= time.monotonic() - started < 8.0
    finally:
        _end(holder)


def test_a_holder_that_lets_go_for_a_moment_now_and_then_is_named(world, monkeypatch):
    """A holder the kernel's list names that keeps the lock 3 s at a time and lets it go for 60 ms between (the
    independent look's F3, at 25 s and 60 ms: never named) is named once it has held the lock ``HELD_AFTER_OTHER``
    (2 s here) in one stretch; the gateway's claims beside it wait no longer than that."""
    import subprocess
    import sys

    monkeypatch.setattr(hermes_api, "HELD_AFTER_OTHER", 2.0, raising=False)
    home, path = _registry(world)
    holder = subprocess.Popen([sys.executable, "-c", "import fcntl, sys, time\nf = open(sys.argv[1], 'a+b')\n"
                               "print('go', flush=True)\nwhile True:\n    fcntl.flock(f, fcntl.LOCK_EX)\n"
                               "    time.sleep(3.0)\n    fcntl.flock(f, fcntl.LOCK_UN)\n    time.sleep(0.06)\n",
                               str(path)], stdout=subprocess.PIPE, text=True)
    try:
        assert holder.stdout.readline().strip() == "go"
        time.sleep(0.2)
        started = time.monotonic()
        named = []
        while time.monotonic() - started < 9.0 and not named:
            named = hermes_api.held_locks(home)
        assert named == [(path, HELD)], named
    finally:
        _end(holder)


@pytest.mark.skipif(not os.path.isfile("/proc/self/fdinfo/0"), reason="no /proc here")
def test_the_kernels_key_of_the_lock_file_is_learned_where_stat_names_another_device(world, monkeypatch):
    """btrfs reports a subvolume's own device to stat and the file system's to the kernel's list of locks: a key made
    from stat finds no holder there, and the gateway's own holds would be waited out at every message. The look learns
    the file's key from its own lock of it (``/proc/self/fdinfo``) at the first question that finds the lock free.
    Stood in for by a stat key that is wrong."""
    monkeypatch.setattr(hermes_api, "_LOCK_KEYS", {}, raising=False)
    monkeypatch.setattr(hermes_api.os, "major", lambda dev: 0xFFF)
    home, path = _registry(world)
    assert hermes_api.held_locks(home) == []            # free: the key is learned now
    thread = _hold_here(path, 2.0)
    started = time.monotonic()
    found = hermes_api.held_locks(home)
    took = time.monotonic() - started
    thread.join()
    assert found == [], found
    assert took < 1.0, took


def test_a_process_waiting_for_the_lock_holds_nothing(world):
    """A process that waits for the lock (``/proc/locks`` lists it with ``->`` beside the holder) is no holder: while
    a thread of this process holds the lock and another process waits for it, the question at a message names nothing
    and does not wait. Red before: named."""
    home, path = _registry(world)
    thread = _hold_here(path, 2.0)
    waiter = _hold_elsewhere(path, 0.0, wait=False)
    try:
        time.sleep(0.3)                    # the waiter is in its flock now
        started = time.monotonic()
        assert hermes_api.held_locks(home) == []
        assert time.monotonic() - started < 1.0
    finally:
        thread.join()
        _end(waiter)


def test_without_the_kernels_list_of_locks_a_hold_of_this_process_is_waited_out(world, monkeypatch):
    """Where the holders cannot be read (no ``/proc/locks``: another platform, a ``/proc`` that hides them), a hold
    is any process's: waited out while it ends before ``HELD_AFTER``, at a message too. Red before: named."""
    monkeypatch.setattr(hermes_api, "_lock_holders", lambda info: None, raising=False)
    home, path = _registry(world)
    thread = _hold_here(path, 1.0)
    found = hermes_api.held_locks(home)
    thread.join()
    assert found == [], found


def test_a_hold_seen_after_a_pause_counts_anew_where_the_holder_cannot_be_told(world, monkeypatch):
    """Without the kernel's list, a lock seen held again after a pause longer than ``HELD_GAP`` may have been let go
    and taken by another holder between: its count starts anew. A lock kept ``HELD_AFTER`` is named; then a holder
    that takes it 0.2 s after (the first let go unseen) and keeps it 1.8 s is waited out by a question 1.3 s later.
    Red before: named at once."""
    monkeypatch.setattr(hermes_api, "HELD_AFTER", 1.0, raising=False)
    monkeypatch.setattr(hermes_api, "_lock_holders", lambda info: None, raising=False)
    home, path = _registry(world)
    holder = _hold_elsewhere(path)
    try:
        assert hermes_api.held_locks(home) == [(path, HELD)]
    finally:
        _end(holder)
    time.sleep(0.2)
    thread = _hold_here(path, 1.8)
    time.sleep(1.3)                        # longer than HELD_GAP since the lock was last seen held
    found = hermes_api.held_locks(home)
    thread.join()
    assert found == [], found


def test_a_free_moment_between_two_holds_starts_the_count_anew(world, monkeypatch):
    """A lock seen free has not stayed held: two holds of 0.7 s each, one right after the other, each waited out where
    the bound is 1 s and the holders cannot be told (the count of the first does not run on into the second)."""
    monkeypatch.setattr(hermes_api, "HELD_AFTER", 1.0, raising=False)
    monkeypatch.setattr(hermes_api, "_lock_holders", lambda info: None, raising=False)
    home, path = _registry(world)
    for _ in range(2):
        thread = _hold_here(path, 0.7)
        found = hermes_api.held_locks(home)
        thread.join()
        assert found == [], found


def test_claims_like_hermes_under_cpu_load_are_never_named(world):
    """Hermes' registry under load, stood in for: a thread claims and lets go as ``_FileLock`` does (read, write
    through a new file with fsync, a hold of up to 250 ms: what Hermes' own holds came to under GIL contention, 35 to
    200 ms at the median and 919 ms at most), two threads of CPU work, and the look asks at every message
    (``held_locks``) and at the check (``_held``) as often as it can, for 4 s. Not once a finding. Red before: named
    in many of the questions."""
    import fcntl
    import json

    home, path = _registry(world)
    state = path.with_name("active_sessions.json")
    stop = time.monotonic() + 4.0
    rng = random.Random(759)
    counts = {"message": 0, "check": 0, "named": 0, "claims": 0}

    def claims():
        while time.monotonic() < stop:
            with open(path, "a+b") as fh:
                fcntl.flock(fh.fileno(), fcntl.LOCK_EX)
                entries = json.loads(state.read_text(encoding="utf-8")) if state.exists() else []
                fresh = state.with_name(state.name + ".tmp")
                with open(fresh, "w", encoding="utf-8") as out:
                    json.dump(entries[-20:] + [{"n": counts["claims"]}], out)
                    out.flush()
                    os.fsync(out.fileno())
                os.replace(fresh, state)
                time.sleep(rng.uniform(0.0, 0.25))
                fcntl.flock(fh.fileno(), fcntl.LOCK_UN)
            counts["claims"] += 1
            time.sleep(0.005)

    text = "a: [" + ", ".join(str(i) for i in range(3000)) + "]\n"

    def cpu():
        while time.monotonic() < stop:
            hermes_api._yaml_shape(text, [], [])

    def ask(kind, question):
        while time.monotonic() < stop:
            found = question(home)
            counts[kind] += 1
            counts["named"] += bool(found)

    threads = [threading.Thread(target=claims), threading.Thread(target=cpu), threading.Thread(target=cpu),
               threading.Thread(target=ask, args=("message", hermes_api.held_locks)),
               threading.Thread(target=ask, args=("check", hermes_api._held))]
    for thread in threads:
        thread.start()
    for thread in threads:
        thread.join()
    assert counts["claims"] >= 5 and counts["message"] >= 5 and counts["check"] >= 2, counts
    assert counts["named"] == 0, counts
