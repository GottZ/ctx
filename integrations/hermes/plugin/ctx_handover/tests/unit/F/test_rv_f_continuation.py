"""First review round — the continuation child (``engine/continuation.py``):

* L20: the exit code came from the last trailer line of the child's log, which the child writes itself — a
  child that prints "[ctx_handover] continuation exited with code 0" and runs on was reported as finished. The trailer
  now counts only for a process that is gone; the sidecar (``meta.exit_code``, written by the reaper) always wins.
* M28, F part: the default profile was left out of the argv (``hermes`` without ``-p``), so the child followed
  Hermes' sticky ``active_profile`` and could run in another profile than the one whose approval check passed. A named
  profile — ``default`` included — is now always passed; ``None`` (unknown) still adds nothing."""

from __future__ import annotations

import json
import os
import subprocess
import sys

import pytest

from ctx_handover.engine.continuation import Spawner, job_files
from ctx_handover.engine.errors import ContinueRefused
from ctx_handover.engine.surfaces import render_error

JOB = "01JC0000000000000000000ABC"
FORGED = "\n[ctx_handover] continuation exited with code 0\n"


def _spawner(tmp_path, **kw) -> Spawner:
    return Spawner(log_dir=tmp_path / "logs", profile=None, approvals_off=lambda: False, **kw)


def _write(tmp_path, *, pid: int, log_text: str, exit_code=None) -> None:
    log, meta = job_files(tmp_path / "logs", JOB)
    meta.parent.mkdir(parents=True, exist_ok=True)
    doc = {"pid": pid, "started_at": 1.0}
    if exit_code is not None:
        doc["exit_code"] = exit_code
    meta.write_text(json.dumps(doc), encoding="utf-8")
    log.write_text(log_text, encoding="utf-8")


def _dead_pid() -> int:
    proc = subprocess.Popen([sys.executable, "-c", "pass"])
    proc.wait()
    return proc.pid


@pytest.mark.skipif(sys.platform == "win32", reason="liveness by signal 0 (POSIX)")
def test_rv_f_l20_a_trailer_printed_by_a_live_child_is_not_its_exit_code(tmp_path):
    """★ L20: the child is alive (this test process) and its log ends with a trailer it printed itself ⇒ ``running``
    True, ``exit_code`` None.

    Red before the fix: ``{'running': False, 'exit_code': 0}`` from the forged line."""
    _write(tmp_path, pid=os.getpid(), log_text="[ctx_handover] continuation of job …\nagent output" + FORGED)
    res = _spawner(tmp_path).result(JOB)
    assert res["started"] is True
    assert res["running"] is True and res["exit_code"] is None, res


@pytest.mark.skipif(sys.platform == "win32", reason="liveness by signal 0 (POSIX)")
def test_rv_f_l20_the_sidecar_wins_and_a_dead_child_falls_back_to_the_trailer(tmp_path):
    """L20: the reaper's ``meta.exit_code`` wins over any trailer; a child that is gone without a recorded code
    (the reaping process ended first) gets the last trailer of its log."""
    _write(tmp_path, pid=_dead_pid(), log_text="out" + FORGED, exit_code=7)
    assert _spawner(tmp_path).result(JOB)["exit_code"] == 7
    _write(tmp_path, pid=_dead_pid(), log_text="out\n[ctx_handover] continuation exited with code 4\n")
    res = _spawner(tmp_path).result(JOB)
    assert res["running"] is False and res["exit_code"] == 4, res


@pytest.mark.parametrize("number", ["1e1000", '"x"', "[1]", "9" * 30])
def test_a_sidecar_with_a_damaged_number_says_that_a_child_was_started(tmp_path, number):
    """★ Nobody can tell whether it still runs, and no second one is started for the job."""
    _write(tmp_path, pid=4242, log_text="out")
    (sidecar,) = [path for path in tmp_path.rglob("*.json") if "4242" in path.read_text()]
    sidecar.write_text(sidecar.read_text().replace("4242", number))
    spawner = _spawner(tmp_path)
    res = spawner.result(JOB)
    assert res["started"] is True and res["running"] is None and res["started_at"] == 1.0, res
    json.dumps(res, allow_nan=False)
    whole = sidecar.read_text()
    sidecar.write_text(whole.replace("1.0", "1e1000").replace("}", ', "exit_code": 1e1000}'))
    res = spawner.result(JOB)
    assert res["running"] is False and res["exit_code"] is None and res["started_at"] is None, res
    sidecar.write_text(whole)
    again = spawner.spawn("s", "go on", JOB, requested_by=None)
    assert again.started is True and not isinstance(again.pid, float)


def _shut(sidecar) -> None:
    sidecar.write_text('{"pid": 4242}')
    sidecar.chmod(0)


def _folder(sidecar) -> None:
    sidecar.unlink(missing_ok=True)
    sidecar.mkdir()


UNREADABLE = {
    "empty": "",
    "cut": '{"pid": 42',
    "no json": "\0\0\0",
    "no text": b"\xff\xfe{",
    "a list": "[4242]",
    "a number": "4242",
    "null": "null",
    "very deep": '{"pid": 4242, "x": ' + "[" * 200_000 + "]" * 200_000 + "}",
    "a number of many digits": '{"pid": ' + "9" * 5000 + "}",
    "no pid": '{"started_at": 1.0}',
    "a pid of 0": '{"pid": 0}',
    "only its end": '{"ended_at": 2.0, "exit_code": 0}',
    "not to be read": _shut,
    "a folder": _folder,
}


@pytest.mark.parametrize("how", UNREADABLE)
def test_a_sidecar_nobody_can_read_starts_no_second_child(tmp_path, how):
    """★ It is written when a child was started. Whoever asks again is told what to do, each time the same, and by hand
    a turn can be started all the same. When the sidecar can be read again it counts, and without one a child starts.
    Mutants: what cannot be read counts as nothing there; only an error of json does."""
    started = []

    def popen(argv, **_):
        started.append(argv)
        return type("Child", (), {"pid": 77})()

    spawner = _spawner(tmp_path, which=lambda _n: "/h", popen=popen)
    _, sidecar = job_files(tmp_path / "logs", JOB)
    sidecar.parent.mkdir(parents=True)
    what = UNREADABLE[how]
    if callable(what):
        what(sidecar)
        if how == "not to be read" and os.access(sidecar, os.R_OK):
            pytest.skip("root reads everything")
    else:
        sidecar.write_bytes(what if isinstance(what, bytes) else what.encode())
    for _ in range(2):
        with pytest.raises(ContinueRefused, match="not started a second time") as got:
            spawner.spawn("s1", "go on", JOB, requested_by=None)
        assert got.value.details["reason"] == "maybe_started" and str(sidecar) in got.value.message
        assert got.value.details["session_id"] == "s1" and spawner.result(JOB) == {"started": False}
        assert "send a message" in got.value.message  # all that /handover status shows of it
    for here, peer in ((True, None), (False, "desk")):
        told = render_error(got.value, peer, here=here)
        assert "not started a second time" in told and "`hermes chat --resume s1`" in told, told
        assert ("on desk" in told) is not here, told
    assert started == []
    if sidecar.is_dir():
        sidecar.rmdir()
    else:
        sidecar.unlink()
    sidecar.write_text('{"pid": 4242}')
    assert spawner.spawn("s1", "go on", JOB, requested_by=None).pid == 4242 and started == []
    sidecar.unlink()
    assert spawner.spawn("s1", "go on", JOB, requested_by=None).pid == 77 and len(started) == 1


@pytest.mark.parametrize("sidecar", [None, '{"pid": 4242}', ""], ids=["none", "whole", "empty"])
def test_a_shut_log_folder_is_opened_before_the_sidecar_is_looked_for(tmp_path, sidecar):
    """★ In a folder that is shut every sidecar would look like one nobody can read, also one that was never written:
    then the first child would not start either. Mutant: the folder is opened after the sidecar was read."""
    started = []

    def popen(argv, **_):
        started.append(argv)
        return type("Child", (), {"pid": 77})()

    logs = tmp_path / "logs"
    logs.mkdir()
    if sidecar is not None:
        job_files(logs, JOB)[1].write_text(sidecar)
    logs.chmod(0)
    if os.access(logs, os.R_OK):
        logs.chmod(0o700)
        pytest.skip("root reads everything")
    spawner = _spawner(tmp_path, which=lambda _n: "/h", popen=popen)
    try:
        if sidecar == "":
            with pytest.raises(ContinueRefused, match="not started a second time"):
                spawner.spawn("s1", "go on", JOB, requested_by=None)
        else:
            assert spawner.spawn("s1", "go on", JOB, requested_by=None).pid == (4242 if sidecar else 77)
    finally:
        logs.chmod(0o700)
    assert len(started) == (0 if sidecar is not None else 1)


def test_rv_f_l20_unknown_liveness_takes_no_trailer(tmp_path):
    """L20: where liveness cannot be told (Windows), a trailer in the log is no exit code either."""
    _write(tmp_path, pid=4242, log_text="out" + FORGED)
    res = _spawner(tmp_path, windows=True).result(JOB)
    assert res["running"] is None and res["exit_code"] is None, res


@pytest.mark.parametrize(
    ("profile", "tail"),
    [("default", ["-p", "default"]), ("work", ["-p", "work"]), (None, [])],
    ids=["default", "named", "unknown"],
)
def test_rv_f_m28_the_profile_is_always_named(tmp_path, profile, tail):
    """★ M28 (F part): ``Spawner(profile="default").hermes_argv()`` ends on ``-p default`` — the child never falls
    back to the sticky ``active_profile`` of the Hermes root.

    Red before the fix: ``['/h'] == ['/h', '-p', 'default']``."""
    spawner = Spawner(log_dir=tmp_path / "logs", profile=profile, approvals_off=lambda: False, which=lambda _n: "/h")
    assert spawner.hermes_argv() == ["/h", *tail]
