"""The checker's own process (``dsp.managed.checker.Process``, ``dsp.managed.worker``): its limits of time and memory, its
end with the caller's, the code it runs. No Hermes here: ``agent.secret_scope`` is a stand-in the test writes, which the
check of the profile's ``.env`` calls in the process. The contract suite repeats the decisive cases with Hermes."""

from __future__ import annotations

import logging
import os
import shutil
import signal
import subprocess
import sys
import time
from pathlib import Path

import pytest

from dsp.managed import checker, worker

pytestmark = pytest.mark.checker_process
PLUGIN = Path(__file__).resolve().parents[2]


@pytest.fixture
def ask(tmp_path, monkeypatch):
    """``ask(body, seconds=…, megabytes=…)``: the check of a profile whose ``.env`` is read by ``body``."""
    root = tmp_path / "root"
    home = root / "profiles" / "members"
    home.mkdir(parents=True)
    (home / "config.yaml").write_text("model:\n  default: x\n", encoding="utf-8")
    (home / ".env").write_text("A=1\n", encoding="utf-8")
    monkeypatch.syspath_prepend(str(tmp_path / "hermes"))

    def run(body: str, seconds: float = 60, megabytes: int = 1024):
        write_reader(tmp_path / "hermes", body)
        monkeypatch.setattr(checker, "limits", lambda _root: checker.Limits(seconds, megabytes))
        checker.forget()
        return checker.ask([checker.question("members", root)])[0]

    run.note = tmp_path / "note"
    run.root = root
    return run


def write_reader(folder: Path, body: str) -> None:
    (folder / "agent").mkdir(parents=True, exist_ok=True)
    (folder / "agent" / "__init__.py").write_text("", encoding="utf-8")
    lines = "\n    ".join(body.splitlines())
    (folder / "agent" / "secret_scope.py").write_text(f"def load_env_file(path):\n    {lines}\n    return {{}}\n",
                                                      encoding="utf-8")


def gone(pid: int, within: float) -> bool:
    end = time.monotonic() + within
    while time.monotonic() < end:
        try:
            if Path(f"/proc/{pid}/stat").read_text(encoding="ascii").rsplit(")", 1)[1].split()[0] == "Z":
                return True
        except OSError:
            return True
        time.sleep(0.05)
    return False


def test_the_check_runs_in_a_process_of_its_own_which_ends_with_it(ask):
    answer = ask(f"import os\nopen({str(ask.note)!r}, 'w').write(str(os.getpid()))\nprint('not an answer')")
    assert answer.unfinished is None and answer.seen is not None and not answer.check.ok
    pid = int(ask.note.read_text(encoding="utf-8"))
    assert pid != os.getpid() and gone(pid, 5)


def test_a_reading_that_waits_is_ended_at_the_limit_with_what_it_started(ask):
    began = time.monotonic()
    answer = ask("import subprocess, os\np = subprocess.Popen(['sleep', '300'])\n"
                 f"open({str(ask.note)!r}, 'w').write(f'{{os.getpid()}} {{p.pid}}')\np.wait()", seconds=4)
    assert 4 <= time.monotonic() - began < 9
    assert not answer.check.ok and "it took longer than 4 seconds and was ended (it was checking it)" in answer.unfinished
    assert "member_check_seconds" in answer.check.problems[0]
    checked, started = map(int, ask.note.read_text(encoding="utf-8").split())
    assert gone(checked, 2) and gone(started, 2)


def test_a_reading_that_holds_the_interpreter_is_ended_at_the_limit(ask):
    answer = ask("import re\nre.match(r'(a+)+$', 'a' * 60 + 'b')", seconds=4)
    assert "longer than 4 seconds" in answer.unfinished


@pytest.mark.skipif(not sys.platform.startswith("linux"), reason="the limit of the system is Linux's")
@pytest.mark.parametrize("how", ["swallowed", "raised", "little by little"])
def test_a_reading_that_runs_out_of_memory_fails_whoever_caught_the_error(ask, how):
    """Hermes' readers take an error of one file for "nothing there": a check that missed something for want of memory must
    not pass, and the caller's own memory is untouched."""
    body = {"swallowed": "try:\n    x = bytearray(3 << 30)\nexcept MemoryError:\n    pass",
            "raised": "x = bytearray(3 << 30)",
            "little by little": "x = []\nwhile True:\n    x.append(bytearray(1 << 20))"}[how]
    if how != "little by little" and sys.version_info < (3, 12):
        body = "x = [bytearray(1 << 20) for _ in range(450)]\n" + body      # no watch there: near the limit counts
    before = rss()
    answer = ask(body, megabytes=512)
    assert not answer.check.ok and "it needed more than 512 MiB of memory" in answer.unfinished, answer.unfinished
    assert "member_check_megabytes" in answer.check.problems[0]
    assert rss() - before < 64


_FILL = """import mmap, os
state = [0]
def fill(kind):
    keep = None
    try:
        while True:
            state[0] += 1
            if kind == 'nested lists':
                keep = [keep]
            elif kind == 'numbers and texts':
                keep = (keep, 10 ** 30 + state[0], str(state[0]) * 3)
            else:
                keep = (keep, bytes(state[0] % 500), 'x' * (state[0] % 480), {{state[0]: None}}, [None] * (state[0] % 60))
    except MemoryError:
        pass
fill({kind!r})
open({note!r}, 'w').write('went on')"""


@pytest.mark.skipif(not sys.platform.startswith("linux"), reason="the limit of the system is Linux's")
@pytest.mark.parametrize("megabytes", [96, 100, 129, 160])
@pytest.mark.parametrize("kind", ["nested lists", "numbers and texts", "of every size"])
def test_no_answer_goes_out_after_small_things_filled_the_memory(ask, kind, megabytes):
    """The independent reader: with the memory full to the last byte the end of the process had none either, the reader caught
    that, and the check went on."""
    answer = ask(_FILL.format(kind=kind, note=str(ask.note)), megabytes=megabytes)
    assert answer.unfinished and f"more than {megabytes} MiB" in answer.unfinished, answer.unfinished


@pytest.mark.skipif(sys.version_info < (3, 12) or not sys.platform.startswith("linux"), reason="nothing watches there")
def test_a_call_of_the_system_refused_for_want_of_memory_ends_the_check(ask):
    answer = ask("import errno\ntry:\n    raise OSError(errno.ENOMEM, 'no')\nexcept OSError:\n    pass")
    assert "it needed more than" in (answer.unfinished or "")


def test_the_mark_of_a_refused_allocation_stands_where_the_end_had_no_memory(monkeypatch):
    memory = object.__new__(worker._OutOfMemory)               # without the watch: this is the test's own process
    said, ended = [], []
    memory.megabytes, memory.say, memory.hit = 1 << 20, said.append, False

    def refused():
        raise MemoryError
    monkeypatch.setattr(worker, "_spare", refused)
    monkeypatch.setattr(worker.os, "_exit", ended.append)
    memory.look()
    assert not ended
    with pytest.raises(MemoryError):
        memory._raise(None, 0, MemoryError())
    assert not ended
    monkeypatch.setattr(worker, "_spare", lambda: None)
    memory.look()
    assert ended == [0] and "out_of_memory" in said[0]


@pytest.mark.skipif(not sys.platform.startswith("linux"), reason="Linux's")
def test_the_kernel_takes_this_process_first_when_the_host_runs_short_of_memory(ask):
    ask(f"open({str(ask.note)!r}, 'w').write(open('/proc/self/oom_score_adj').read())")
    assert int(ask.note.read_text(encoding="utf-8")) == 1000


@pytest.mark.parametrize("fails", ["the first thread", "the last thread", "an answer that is no object"])
def test_no_process_is_left_where_talking_to_it_fails(ask, monkeypatch, fails):
    """The independent reader: each question to a gateway without a thread to spare left one behind."""
    pids = []
    popen = subprocess.Popen

    def started(*args, **kwargs):
        process = popen(*args, **kwargs)
        pids.append(process.pid)
        return process
    monkeypatch.setattr(checker.subprocess, "Popen", started)
    if fails == "an answer that is no object":
        monkeypatch.setattr(checker, "_BOOT", "import time\nprint('[1]', flush=True)\ntime.sleep(300)")
    else:
        real, left = checker.Process._thread, [0 if fails == "the first thread" else 2]

        def thread(run, what):
            if not left[0]:
                raise RuntimeError("can't start new thread")
            left[0] -= 1
            return real(run, what)
        monkeypatch.setattr(checker.Process, "_thread", staticmethod(thread))
    answer = ask("pass")
    assert not answer.check.ok and answer.unfinished and len(pids) == 1
    assert gone(pids[0], 3)


def rss() -> int:
    for line in Path("/proc/self/status").read_text(encoding="ascii", errors="replace").splitlines():
        if line.startswith("VmRSS:"):
            return int(line.split()[1]) >> 10
    return 0


@pytest.mark.parametrize("body, words", [
    ("import os, sys\nsys.stderr.write('what went wrong\\n'); sys.stderr.flush()\nos._exit(7)",
     ("ended with status 7", "what went wrong")),
    ("import os, signal\nos.kill(os.getpid(), signal.SIGSEGV)", ("ended by signal 11",)),
    ("import os, signal\nos.kill(os.getpid(), signal.SIGKILL)", ("ended by signal 9, from outside",)),
])
def test_a_process_that_ends_by_itself_is_no_pass_and_says_how(ask, body, words):
    answer = ask(body)
    assert not answer.check.ok and all(w in answer.unfinished for w in words), answer.unfinished


def test_what_the_check_logs_reaches_the_callers_log(ask, caplog):
    with caplog.at_level(logging.INFO, logger="ctx_discord_policy"):
        ask("import logging\nlogging.getLogger('ctx_discord_policy').warning('seen in the %s', 'process')")
    assert "seen in the process" in caplog.text


CALLER = """
import os, signal, sys, threading, time
sys.path[:0] = [{plugin!r}, {hermes!r}]
from dsp.managed import checker
checker.limits = lambda root: checker.Limits({seconds}, 1024)
threading.Thread(target=lambda: checker.ask([checker.question("members", {root!r})]), daemon=True).start()
while not os.path.exists({note!r}) or not open({note!r}).read():
    time.sleep(0.05)
os.kill(os.getpid(), signal.SIGKILL)
"""


@pytest.mark.parametrize("body, within", [("import time\ntime.sleep(300)", 3),
                                          ("import re\nre.match(r'(a+)+$', 'a' * 60 + 'b')", 14)])
def test_the_process_ends_with_a_caller_that_was_killed(ask, tmp_path, body, within):
    """No process is left behind: it ends at the end of its input, and where a reading holds the interpreter so that nothing
    of it can look, at its own alarm shortly after its limit."""
    write_reader(tmp_path / "hermes", f"import os\nwith open({str(ask.note)!r}, 'w') as f: f.write(str(os.getpid()))\n{body}")
    script = CALLER.format(plugin=str(PLUGIN), hermes=str(tmp_path / "hermes"), root=str(ask.root), note=str(ask.note),
                           seconds=6)
    done = subprocess.run([sys.executable, "-c", script], timeout=60, capture_output=True, text=True)
    assert done.returncode == -signal.SIGKILL, done.stderr[-500:]
    assert gone(int(ask.note.read_text(encoding="utf-8")), within)


CHANGED = """
import sys
sys.path[:0] = [{plugin!r}, {hermes!r}]
from pathlib import Path
from dsp.managed import checker
for path in Path({plugin!r}, "dsp").rglob("*.py"):
    path.write_text("raise RuntimeError('the code on disk ran')\\n")
answer = checker.ask([checker.question("members", {root!r})])[0]
print(answer.unfinished, len(answer.check.problems))
"""


def test_the_process_runs_the_code_the_caller_loaded_not_what_is_on_disk_now(ask, tmp_path):
    """After an update of the plugin on disk, before the gateway restarts, members are checked by the version that runs."""
    write_reader(tmp_path / "hermes", "pass")
    copy = tmp_path / "plugin"
    shutil.copytree(PLUGIN / "dsp", copy / "dsp", ignore=shutil.ignore_patterns("__pycache__"))
    script = CHANGED.format(plugin=str(copy), hermes=str(tmp_path / "hermes"), root=str(ask.root))
    done = subprocess.run([sys.executable, "-c", script], timeout=60, capture_output=True, text=True)
    assert done.returncode == 0, done.stderr[-1500:]
    unfinished, problems = done.stdout.split()
    assert unfinished == "None" and int(problems) > 0


def test_nothing_but_a_process_answers_outside_the_tests(tmp_path):
    """The stand-in of the other suites is put in place by their fixture alone."""
    process = checker.start(checker.Limits(30, 512), tmp_path)
    try:
        assert type(process) is checker.Process and process.popen.pid != os.getpid()
    finally:
        process.end()
    assert process.popen.returncode is not None
