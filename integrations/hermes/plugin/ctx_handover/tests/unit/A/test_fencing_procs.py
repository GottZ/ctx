"""File-system fencing across processes (cluster A, layer 2 open point): a process that hangs while it changes
the file system (heartbeats stop, process alive) must never be overtaken by a second run of the same steps.

The ledger's owner epoch fences journal writes only; the ``JobLock`` (``flock``) is what the kernel releases
only when the holder's process dies. Two real processes, no mocks. The gaps between the ledger row and the lock
(a worker that hangs before it takes the lock, concurrent restarts) are covered in ``test_l2_runtime_fencing.py``.
"""

from __future__ import annotations

import multiprocessing as mp
import os
import signal
import time

import pytest

from ctx_handover.engine.ledger import Ledger, owner_dead
from ctx_handover.engine.model import OpState
from ctx_handover.engine.ops import OpRunner
from ctx_handover.tests.unit.A import procs_helpers

CTX = mp.get_context("spawn")


def _second_run(marker):
    def fn(report):
        with open(marker, "a", encoding="utf-8") as fh:
            fh.write("M-start\n")
        return {"by": "M"}

    return fn


def test_hung_holder_is_not_overtaken_then_dead_holder_is(tmp_path):
    """★ Hung (alive) holder: its op stays ``running`` although the heartbeat is stale, and a second start does
    not run the steps again; after the holder dies, the op is ``interrupted`` and the restart runs.

    Mutant: ``OpRunner._interrupt`` marks the row without taking the job lock (no file-system fencing, only the
    stale heartbeat) → the hung holder's op reads ``failed`` and the second start runs ``M-start``."""
    path = tmp_path / "ledger.sqlite3"
    locks = tmp_path / "locks"
    marker = tmp_path / "marker.txt"
    Ledger(path).close()
    started, release = CTX.Event(), CTX.Event()
    out = CTX.Queue()
    proc = CTX.Process(
        target=procs_helpers.hung_op_owner,
        args=(str(path), str(locks), "J1", str(marker), started, release, out),
    )
    proc.start()
    op_id = out.get(timeout=60)
    assert started.wait(60)
    time.sleep(0.6)  # far beyond stale_s = 0.2: the heartbeat is "missing"
    lg = Ledger(path)
    other = OpRunner(lg, None, stale_s=0.2, lock_dir=locks)
    assert other.status("J1", op_id).state is OpState.RUNNING
    st = other.start("J1", "commit", "d", _second_run(marker), exclusive=True, restart_failed=True)
    assert st.state is OpState.RUNNING
    time.sleep(0.3)
    assert "M-start" not in marker.read_text(), "a second run overtook a live holder"
    release.set()
    proc.join(60)
    assert proc.exitcode == 0
    assert other.status("J1", op_id).state is OpState.DONE

    started2, release2 = CTX.Event(), CTX.Event()
    out2 = CTX.Queue()
    proc2 = CTX.Process(
        target=procs_helpers.hung_op_owner,
        args=(str(path), str(locks), "J2", str(marker), started2, release2, out2),
    )
    proc2.start()
    op2 = out2.get(timeout=60)
    assert started2.wait(60)
    os.kill(proc2.pid, signal.SIGKILL)
    proc2.join(60)
    time.sleep(0.4)
    assert other.status("J2", op2).state is OpState.FAILED  # interrupted: the holder is gone
    st2 = other.start("J2", "commit", "d", _second_run(marker), exclusive=True, restart_failed=True)
    assert other.wait("J2", st2.op_id).result == {"by": "M"}
    assert marker.read_text().count("M-start") == 1
    lg.close()


@pytest.mark.skipif(os.name != "posix", reason="descriptors are passed to children on POSIX only")
def test_a_git_that_outlives_its_process_keeps_the_job(tmp_path):
    """★ Only the process is killed (``kill -9``, the kernel's out-of-memory killer); the git it started goes on. The
    process is known dead at once, but the step must not start again beside that git: it holds the job lock until
    it ends. Mutant: ``gitops`` starts git without ``pass_fds``."""
    path, locks = tmp_path / "ledger.sqlite3", tmp_path / "locks"
    go, running = tmp_path / "go", tmp_path / "running"
    slow_git = tmp_path / "git"
    script = f"#!/bin/sh\n: > '{running}'\nwhile [ ! -e '{go}' ]; do sleep 0.05; done\n"
    slow_git.write_text(script, encoding="utf-8")
    slow_git.chmod(0o755)
    Ledger(path).close()
    proc = CTX.Process(target=procs_helpers.git_op_owner, args=(str(path), str(locks), "J1", str(slow_git)))
    proc.start()
    _until(running.exists)
    os.kill(proc.pid, signal.SIGKILL)
    proc.join(60)
    lg = Ledger(path)
    (op,) = lg.ops_for_job("J1")
    other = OpRunner(lg, None, lock_dir=locks)
    assert owner_dead(op["owner"])
    assert other.status("J1", op["op_id"]).state is OpState.RUNNING, "a second run would start beside the old git"
    go.touch()
    _until(lambda: other.status("J1", op["op_id"]).state is OpState.FAILED)
    st = other.start("J1", "commit", "d", _second_run(tmp_path / "marker.txt"), exclusive=True)
    assert other.wait("J1", st.op_id).state is OpState.DONE


def _until(what, timeout: float = 60.0) -> None:
    deadline = time.monotonic() + timeout
    while not what():
        assert time.monotonic() < deadline, "waited in vain"
        time.sleep(0.05)
