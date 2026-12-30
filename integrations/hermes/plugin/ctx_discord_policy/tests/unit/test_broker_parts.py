"""The broker's parts without a process: settings, when a second Hermes counts as hung, what is written into its folder,
what it may reach, which key it has."""

import asyncio
import contextlib
import ctypes
import errno
import json
import os
import re
import shutil
import socket
import stat
import struct
import subprocess
import sys
import time
from pathlib import Path
from types import SimpleNamespace

import pytest
from dsp.broker import confine, inside, keeper, launch, main, second_hermes
from dsp.broker.runs import Runs
from dsp.broker.settings import LEAST, OR_ZERO, Settings, read
from dsp.broker.turns import FULL, Turn, Turns
from dsp.second import attachments
from fakes.broker_world import makes_sockets_elsewhere

MIB = 1 << 20
LEAST_FREE = 118 * MIB, 5400                            # what has to be left of the disk, as the settings say it


def a_free_port() -> int:
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


# ── settings ──────────────────────────────────────────────────────────────────────────────────────

def test_every_setting_has_a_least_value_and_a_default_above_it():
    for name, value in Settings().__dict__.items():
        assert isinstance(value, bool) or value >= LEAST[name] or not value and name in OR_ZERO, name


def test_the_settings_as_written():
    settings, wrong = read({"member_turn_seconds": 90, "member_idle_minutes": 0, "member_confinement_required": True,
                            "member_lives_before_new_folder": 2.0, "operators": "1"})
    assert not wrong
    assert (settings.member_turn_seconds, settings.member_idle_minutes) == (90, 0)
    assert settings.member_confinement_required is True and settings.member_lives_before_new_folder == 2
    assert settings.member_start_seconds == Settings().member_start_seconds


@pytest.mark.parametrize("name,value", [
    ("member_turn_seconds", 0), ("member_turn_seconds", -3), ("member_turn_seconds", "300"),
    ("member_turn_seconds", True), ("member_turn_seconds", float("nan")), ("member_turn_seconds", float("inf")),
    ("member_turn_seconds", 10 ** 400), ("member_processes", -10 ** 400),
    ("member_silence_seconds", 0), ("member_folder_mb", 100), ("member_confinement_required", "yes"), ("member_answer_bytes", 10)])
def test_a_value_that_says_nothing_counts_as_the_default_and_is_named(name, value):
    settings, wrong = read({name: value})
    assert settings == Settings() and len(wrong) == 1 and wrong[0].startswith(name) and len(wrong[0]) < 200


# ── hung ──────────────────────────────────────────────────────────────────────────────────────────

class Play:
    """A clock, a processor time and a process that wants one or not, all moved by the test."""

    def __init__(self, uses=0.0, wants=False, said=True):
        self.now, self.used, self.uses, self.wants, self.said = 100.0, 5.0, uses, wants, said

    def go(self, seconds):
        self.now += seconds
        self.used += self.uses * seconds

    def clock(self):
        return self.now

    def work(self, pid):
        return second_hermes.Work(pid, self.clock, lambda pid: self.used if self.said else None, lambda pid: self.wants)

    def watch(self, silence=30.0):
        return second_hermes.Watch(1, silence, self.clock, self.work)


def silent_for(play, watch, seconds, step=5.0):
    until = play.now + seconds
    while play.now < until:
        asked = play.now
        play.go(step)
        watch.not_heard(asked)
        if watch.hung():
            return True
    return False


def test_silence_without_work_is_hung_and_not_before_its_time():
    play = Play()
    watch = play.watch()
    assert not silent_for(play, watch, 25)
    assert silent_for(play, watch, 10)


@pytest.mark.parametrize("said", [True, False])
def test_one_question_says_nothing_however_long_it_took(said):
    """Nor a second one right after it: the broker itself was held up in the first. Also where the system says nothing
    about the work of a process."""
    play = Play(said=said)
    watch = play.watch()
    asked = play.now
    play.go(1000)
    watch.not_heard(asked)
    assert not watch.hung()
    asked = play.now
    play.go(1)
    watch.not_heard(asked)
    assert not watch.hung()


def test_one_that_works_and_answers_nothing_is_silent_whoever_asks():
    """Another turn that asks finds that it is not hung, and looks at the next while. How long it has answered nothing is what it was."""
    play = Play(uses=1.0)
    watch = play.watch()
    assert not silent_for(play, watch, 60) and watch.silent()
    asked = play.now
    play.go(1)
    watch.not_heard(asked)
    assert not watch.hung() and watch.silent()
    watch.heard()
    assert not watch.silent()


def test_the_silence_begins_with_the_first_question_not_with_the_last_answer():
    """Nobody asked for a long time (nobody wrote, or the broker was held up): that says nothing."""
    play = Play()
    watch = play.watch()
    watch.heard()
    play.go(1000)
    assert not silent_for(play, watch, 15, step=1.0)


def test_an_answer_begins_the_silence_anew():
    play = Play()
    watch = play.watch()
    assert not silent_for(play, watch, 25)
    watch.heard()
    assert not silent_for(play, watch, 25)


@pytest.mark.parametrize("how", [{"uses": 0.5}, {"wants": True}])
def test_one_that_works_or_would_is_not_hung_and_is_once_it_stands_still(how):
    """``wants``: it gets no processor time at all, as in a container that has used up its share."""
    play = Play(**how)
    watch = play.watch()
    assert not silent_for(play, watch, 300)
    play.uses, play.wants = 0.026, False                # what an idle one was measured to use
    assert silent_for(play, watch, 70)


def test_where_the_system_says_nothing_about_work_silence_alone_counts():
    play = Play(said=False)
    assert silent_for(play, play.watch(), 40)


@pytest.mark.skipif(not os.path.isdir("/proc/self/task"), reason="no /proc")
def test_work_as_the_system_reports_it(tmp_path):
    """A process that computes, one that waits on a FIFO, one that is stopped, and none."""
    import signal
    import subprocess
    import sys
    import time

    os.mkfifo(tmp_path / "fifo")
    started = []
    try:
        for code in ("while True: pass", f"open({str(tmp_path / 'fifo')!r})", "while True: pass"):
            started.append(subprocess.Popen([sys.executable, "-c", code]))
        busy, waits, stopped = started
        time.sleep(1)
        stopped.send_signal(signal.SIGSTOP)
        time.sleep(0.2)
        works = {p: second_hermes.Work(p.pid) for p in (busy, waits, stopped)}
        for _ in range(20):
            time.sleep(0.05)
            for work in works.values():
                work.look()
        assert [works[p].enough() for p in (busy, waits, stopped)] == [True, False, False]
    finally:
        for process in started:
            process.kill()
            process.wait()
    gone = second_hermes.Work(busy.pid)
    gone.look()
    assert gone.enough() is None


# ── its folder, its key ───────────────────────────────────────────────────────────────────────────

def test_files_are_written_whole_and_nothing_in_their_place_is_followed(tmp_path):
    home, outside = tmp_path / "home", tmp_path / "outside"
    home.mkdir()
    outside.mkdir()
    (outside / "file").write_text("untouched")
    (home / "config.yaml").symlink_to(outside / "file")
    second_hermes.put(home, "config.yaml", "a: 1\n")
    second_hermes.put(home, "plugins/x/plugin.yaml", "name: x\n")
    assert (home / "config.yaml").read_text() == "a: 1\n" and not (home / "config.yaml").is_symlink()
    assert (home / "plugins/x/plugin.yaml").read_text() == "name: x\n"
    assert stat.S_IMODE((home / "config.yaml").stat().st_mode) == 0o600
    assert (outside / "file").read_text() == "untouched"
    os.unlink(home / "config.yaml")
    os.mkfifo(home / "config.yaml")
    second_hermes.put(home, "config.yaml", "a: 2\n")
    assert (home / "config.yaml").read_text() == "a: 2\n"


@pytest.mark.parametrize("what", ["link", "fifo", "file"])
def test_a_folder_that_is_none_is_refused_and_not_waited_for(tmp_path, what):
    home, outside = tmp_path / "home", tmp_path / "outside"
    home.mkdir()
    outside.mkdir()
    place = home / "plugins"
    {"link": lambda: place.symlink_to(outside), "fifo": lambda: os.mkfifo(place),
     "file": lambda: place.write_text("")}[what]()
    with pytest.raises(OSError):
        second_hermes.put(home, "plugins/plugin.yaml", "x")
    assert not list(outside.iterdir())


@pytest.mark.parametrize("name", ["/etc/x", "../x", "a/../../x", ""])
def test_a_name_that_leads_out_is_refused(tmp_path, name):
    with pytest.raises(ValueError):
        second_hermes.put(tmp_path, name, "x")


def test_its_key_is_its_own_and_always_the_same():
    """A run can only be settled with the key that started it."""
    assert second_hermes.second_key("a") == second_hermes.second_key("a") != second_hermes.second_key("b")
    assert "a-long-key" not in second_hermes.second_key("a-long-key") and len(second_hermes.second_key("a")) == 64


def test_the_mark_of_a_key_is_not_the_key():
    assert second_hermes.key_mark("a") == second_hermes.key_mark("a") != second_hermes.key_mark("b")
    assert second_hermes.key_mark("a") not in second_hermes.second_key("a")


@pytest.mark.skipif(not os.path.isdir("/proc/self/fd"), reason="Linux")
def test_who_listens_on_a_port():
    import socket

    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        sock.listen()
        port = sock.getsockname()[1]
        assert second_hermes.listens(os.getpid(), port) is True
        assert second_hermes.listens(os.getppid(), port) in (False, None)
    assert second_hermes.listens(os.getpid(), port) is False


@pytest.mark.skipif(not sys.platform.startswith("linux"), reason="no port can be kept there")
def test_a_port_is_kept_for_one_second_hermes_after_the_other():
    """Nobody gets it in between: not who asks for it, not who asks for any, not a connection that goes out. It is for
    who listens as Hermes does. One that did the same loses it for the next start, and is no fault of a folder."""
    port, target = second_hermes.Port(), socket.create_server(("127.0.0.1", 0))
    number = port.take()
    assert port.take() == number and not port.lost()
    with socket.socket() as other, pytest.raises(OSError):
        other.bind(("127.0.0.1", number))
    with socket.socket() as other:
        try:
            other.setsockopt(socket.IPPROTO_IP, 51, struct.pack("=I", number | number << 16))  # IP_LOCAL_PORT_RANGE
        except OSError as exc:                          # a kernel before 6.3 does not know it: then nobody asks like that
            assert exc.errno == errno.ENOPROTOOPT
        else:
            with pytest.raises(OSError):
                other.connect(target.getsockname())
    for _ in range(2):                                  # the second Hermes, and the next one
        with socket.create_server(("127.0.0.1", number)) as listening:
            socket.create_connection(("127.0.0.1", number)).close()
            listening.accept()[0].close()
            assert port.lost()
        assert not port.lost()
    with socket.create_server(("127.0.0.1", number)):
        assert port.take() != number
    port.let_go()
    with socket.socket() as out:                        # not kept, a connection can have it: no server gets in then
        out.connect(target.getsockname())
        port.number = out.getsockname()[1]
        assert port.lost()
    target.close()


@pytest.mark.skipif(not sys.platform.startswith("linux"), reason="no port can be kept there")
def test_the_port_it_gets_instead_was_kept_for_it_all_along(monkeypatch):
    """Those that run were shut out from the ports that were known when they started. So the next one is one of them, for
    as long as nobody has that one too, and there is another beside it for the time after."""
    port = second_hermes.Port()
    first, known = port.take(), port.all()
    assert first == known[0] and len(set(known)) == 2 and port.take() == first and port.all() == known
    with socket.socket() as other, pytest.raises(OSError):
        other.bind(("127.0.0.1", known[1]))
    with socket.create_server(("127.0.0.1", first)):
        assert port.take() == known[1] and port.all()[0] == known[1] and len(set(port.all())) == 2
        assert first not in port.all()
        with socket.create_server(("127.0.0.1", port.all()[0])), socket.create_server(("127.0.0.1", port.all()[1])):
            assert port.take() not in known + port.all()[1:] and len(set(port.all())) == 2
    known = port.all()
    with socket.create_server(("127.0.0.1", known[1])):     # nobody waits until it is needed
        assert port.take() == known[0] and port.all()[1] not in known
    monkeypatch.setattr(second_hermes, "_a_port", lambda: (_ for _ in ()).throw(OSError(errno.EADDRINUSE, "none left")))
    with socket.create_server(("127.0.0.1", port.number)):
        assert port.take() and len(port.all()) == 1         # no other to be had: this one is enough
    port.let_go()
    assert port.all() == []


@pytest.mark.skipif(not sys.platform.startswith("linux"), reason="no port can be kept there")
async def test_each_is_kept_from_the_gateway_the_broker_and_both_ports_of_every_other_one(tmp_path):
    """They come from three places, and one that is left out is open without a word: the gateway names the relay's, the
    broker has its own, and each second Hermes the one it uses and the next."""
    relays, names = 7, "abc"
    orders = launch.Broker(port=0, folder=tmp_path, settings={}, shut=(relays,), members=[
        second_hermes.Member(name=name, folder=tmp_path / name, key=f"k-{name}") for name in names])._orders
    with socket.create_server(("127.0.0.1", 0)) as listener:
        _, *handed, wrong = main.parse(json.dumps(dict(orders, listener=listener.fileno(), gateway_pid=os.getpid())))
        broker = main.Broker(listener, *handed)
        try:
            theirs = {name: (second.port.take(), second.port.spare) for name, second in broker.helpers.items()}
            assert wrong == [] and list(theirs) == list(names) and len({*theirs["a"], *theirs["b"], *theirs["c"]}) == 6
            for name, second in broker.helpers.items():
                shut = set(second.shut())
                assert relays in shut and listener.getsockname()[1] in shut
                assert all(set(theirs[other]) <= shut for other in names if other != name)
        finally:
            for second in broker.helpers.values():
                second.port.let_go()


async def test_its_port_is_given_back_at_the_end(tmp_path):
    second = second_hermes.SecondHermes(second_hermes.Member(name="m", folder=tmp_path, key="k"), Settings())
    second.port.take()
    kept = second.port.all()
    await second.close()
    for number in kept:
        with socket.socket() as other:
            other.bind(("127.0.0.1", number))


def test_the_ports_member_profiles_have(tmp_path, monkeypatch):
    """A quarter of what the system gives out for all of them together, and none is another's."""
    said = tmp_path / "range"
    said.write_text("32768\t60999\n")
    monkeypatch.setattr(keeper, "GIVEN_OUT", str(said))
    assert second_hermes.share_of_ports(0, 1, keeper.given_out()) == (32768, 39825)
    for members in (2, 3, 40, 28232 // 4):
        shares = [second_hermes.share_of_ports(which, members, keeper.given_out()) for which in range(members)]
        assert all(first <= last for first, last in shares)
        assert all(before[1] + 1 == after[0] for before, after in zip(shares, shares[1:]))
        assert shares[0][0] == 32768 and shares[-1][1] <= 32768 + 28232 // 4
    with pytest.raises(OSError, match="gives out 11 .*not one for each of 3 "):
        second_hermes.share_of_ports(0, 3, "50000 50010")
    for text in ("nothing", ""):
        said.write_text(text)
        assert second_hermes.share_of_ports(0, 1, keeper.given_out()) is None
    said.unlink()
    assert keeper.given_out() == ""


def test_a_full_log_is_put_aside_and_never_copied(tmp_path):
    """What it holds and the one before are never more than it may, whatever comes; the last of it is what stays."""
    import subprocess

    code = f"""
import io, sys
sys.path.insert(0, {str(second_hermes.HERE.parents[1])!r})
from dsp.broker.keeper import Log
log = Log({str(tmp_path / "log")!r}, 200)
log.take(io.BytesIO(b"a" * 90))
log.take(io.BytesIO(b"b" * 20))
log.take(io.BytesIO(b"c" * 1000 + b"last"))
sys.stderr.write("its own")
"""
    (tmp_path / "log").write_text("of an earlier one")
    subprocess.run([sys.executable, "-c", code], check=True)
    assert (tmp_path / "log").read_bytes() == b"c" * 96 + b"lastits own"
    assert (tmp_path / "log.1").read_bytes() == b"b" * 20
    assert (tmp_path / "log").stat().st_mode & 0o777 == 0o600


def test_a_log_that_cannot_be_put_aside_takes_no_open_file_each_time(tmp_path, monkeypatch):
    """It is tried again with everything that is printed."""
    monkeypatch.setattr(keeper.os, "dup2", lambda *_: None)
    log = keeper.Log(str(tmp_path / "log"), 100)
    (tmp_path / "log.1").mkdir()                        # no file goes in the place of a folder
    before = set(os.listdir("/proc/self/fd")) if os.path.isdir("/proc/self/fd") else set()
    for _ in range(5):
        with pytest.raises(OSError):
            log.begin()
    assert not before or set(os.listdir("/proc/self/fd")) == before
    assert (tmp_path / "log").exists()


def test_a_log_that_cannot_be_begun_anew_stays_where_it_is(tmp_path, monkeypatch):
    """No file can be opened any more, say. It was put aside for one that did not come, and grew on under that name."""
    path = tmp_path / "log"
    path.write_text("what was said")

    def none_left(*args, **how):
        raise OSError(errno.EMFILE, "Too many open files")

    monkeypatch.setattr(keeper.os, "open", none_left)
    with pytest.raises(OSError):
        keeper.Log(str(path), 100)
    assert [p.name for p in tmp_path.iterdir()] == ["log"] and path.read_text() == "what was said"


@pytest.mark.parametrize("begun", [False, True])
def test_the_brokers_own_log_is_bounded_though_no_file_can_be_opened(tmp_path, begun):
    """It is emptied where it is: that takes no other file. And what is written after that begins at its beginning."""
    path = tmp_path / "log"

    def writes():
        os.dup2(os.open(path, os.O_WRONLY | os.O_CREAT | os.O_APPEND, 0o600), 2)
        this = SimpleNamespace(settings=Settings(member_log_mb=1), log=path)
        if begun:
            os.write(2, bytes(600_000))
            main.Broker._bound_log(this)
            assert os.fstat(2).st_size == 0 and (tmp_path / "log.1").stat().st_size == 600_000

        def none_left(*args):
            raise OSError(errno.EMFILE, "Too many open files")

        main.Log = none_left
        found = []
        for _ in range(3):
            os.write(2, bytes(600_000))
            main.Broker._bound_log(this)
            found.append(os.fstat(2).st_size)
        os.write(2, bytes(100))
        return [*found, os.fstat(2).st_size, path.stat().st_size]

    assert _in_a_child(writes) == [0, 0, 0, 100, 100]


def test_the_memory_it_gets(monkeypatch):
    gib = 1 << 30
    assert second_hermes.memory_bytes(Settings(member_memory_mb=700)) == 700 << 20
    for machine, given in ((1, 2), (8, 2), (16, 4), (64, 6)):
        monkeypatch.setattr(os, "sysconf", lambda name, m=machine: m * gib if name == "SC_PHYS_PAGES" else 1)
        monkeypatch.setattr(Path, "read_text", lambda *a, **k: "max")
        assert second_hermes.memory_bytes(Settings()) == given * gib, machine


# ── the runs it left ──────────────────────────────────────────────────────────────────────────────

def test_the_message_is_kept_only_until_hermes_has_named_the_run(tmp_path):
    runs = Runs(tmp_path / "runs.json")
    runs.handing_over("k1", "s1", {"input": "a private word", "session_id": "s1"}, "mark")
    assert Runs(tmp_path / "runs.json").left("s1")["k1"]["body"]["input"] == "a private word"
    runs.accepted("k1", "run_1")
    assert "a private word" not in (tmp_path / "runs.json").read_text()
    assert runs.left("s1")["k1"] == {"session": "s1", "by": "mark", "run_id": "run_1"}
    runs.handing_over("k2", "s2", {"input": "b"})
    assert set(runs.left()) == {"k1", "k2"} and set(runs.left("s1")) == {"k1"}
    runs.settled("k1")
    runs.settled("k1")
    assert set(Runs(tmp_path / "runs.json").left()) == {"k2"}
    assert stat.S_IMODE((tmp_path / "runs.json").stat().st_mode) == 0o600
    assert [p.name for p in tmp_path.iterdir()] == ["runs.json"]


def test_a_conversation_nobody_can_let_go_begins_anew_and_stays_there(tmp_path):
    runs = Runs(tmp_path / "runs.json")
    runs.handing_over("k1", "s1", {})
    runs.handing_over("k2", "s2", {})
    assert runs.name("s1") == "s1"
    runs.begin_anew("s1")
    name = runs.name("s1")
    assert name != "s1" and set(runs.left()) == {"k2"}
    assert Runs(tmp_path / "runs.json").name("s1") == name and runs.name("s2") == "s2"


@pytest.mark.parametrize("content", ["", "[]", "{", '{"k": 1}', '{"runs": {"k": 1}, "names": {}}'])
def test_a_damaged_file_stops_nothing(tmp_path, content):
    (tmp_path / "runs.json").write_text(content)
    runs = Runs(tmp_path / "runs.json")
    runs.handing_over("k", "s", {})
    assert "k" in json.loads((tmp_path / "runs.json").read_text())["runs"]


class Scripted:
    """A second Hermes that answers what the test says, one after the other; ``None`` is no answer."""

    def __init__(self, *answers):
        self.answers, self.watch = list(answers), second_hermes.Watch(os.getpid(), 1000)

    async def ask(self, method, path, body=None, *, headers=None, seconds=0):
        answer = self.answers.pop(0) if self.answers else None
        if answer is None:
            raise second_hermes.NoAnswer(path)
        self.watch.heard()                              # as an answer to anybody does
        return answer

    async def pause(self, seconds):
        await asyncio.sleep(min(seconds, 0.02))


@pytest.mark.parametrize("answers,handed", [
    ([(202, {"run_id": "r"})], ("r", "", False)),
    ([(429, {}), (202, {"run_id": "r"})], ("r", "", False)),
    ([None, None, (202, {"run_id": "r"})], ("r", "", False)),
    ([(400, {"error": "no"})], ("", "HTTP 400: no", True)),
    ([(500, {"error": "oh"})], ("", "HTTP 500: oh", False)),
    ([None] * 99, ("", "", False)),
    ([(429, {})] * 99, ("", FULL, True)),
    ([(429, {})] * 3 + [None] * 99, ("", "", False)),
])
async def test_what_became_of_handing_a_message_over(answers, handed):
    """Only what certainly made no run is forgotten: a place may have come free just as the answer was lost."""
    said = await Turns({})._hand_over(Scripted(*answers), "k", {}, time.monotonic() + 0.3)
    assert tuple(said) == handed


@pytest.mark.parametrize("left", ["beginning", "ending"])
def test_a_trial_cut_off_between_two_steps(tmp_path, left):
    """What belongs to the folder was moved and the folder not yet; or the folder is back and the rest is not."""
    member = second_hermes.Member(name="m", folder=tmp_path, key="k")
    entry = tmp_path / "set-aside" / "then.moving"
    (tmp_path / "run" / "hermes").mkdir(parents=True)
    entry.mkdir(parents=True)
    stored = {"runs": {"k": {"session": "s", "by": "b", "run_id": "r"}}, "names": {"s1": "s1~x"}}
    (entry / "runs.json").write_text(json.dumps(stored))
    (entry / "why.json").write_text("{}")
    if left == "ending":
        (entry / "run.limit.json").write_text("[7, 5]")
    (tmp_path / "run.on-trial").write_text("then")
    second = second_hermes.SecondHermes(member, Settings())
    assert second.runs.left() == stored["runs"] and second.runs.name("s1") == "s1~x" and second.trial == ""
    assert second._might == ((7, 5) if left == "ending" else (float("inf"),) * 2)
    assert not entry.exists() and second.laid_aside() == []


@pytest.mark.parametrize("name", ["", ".", "..", "../run", "nowhere", "/", "a\0b"])
def test_what_does_not_lead_back_to_a_folder_is_no_trial(tmp_path, name):
    (tmp_path / "run").mkdir()
    (tmp_path / "set-aside" / "then" / "run").mkdir(parents=True)
    (tmp_path / "run.on-trial").write_text(name)
    assert second_hermes.SecondHermes(second_hermes.Member(name="m", folder=tmp_path, key="k"), Settings()).trial == ""


# ── how much its folder may hold ──────────────────────────────────────────────────────────────────

def test_a_folder_is_weighed_as_the_disk_does(tmp_path):
    (tmp_path / "a" / "b").mkdir(parents=True)
    (tmp_path / "a" / "file").write_bytes(b"x" * 100_000)
    with open(tmp_path / "a" / "sparse", "wb") as sparse:
        sparse.truncate(1 << 30)                        # takes next to nothing
    (tmp_path / "a" / "loop").symlink_to(tmp_path)      # not followed
    size, count = keeper.weigh([str(tmp_path)])
    assert 100_000 <= size < 200_000 and count == 5
    assert keeper.weigh([str(tmp_path / "gone")]) == (0, 0)
    for number in range(1000):
        (tmp_path / "a" / f"empty-{number}").touch()    # they take none of the bytes, but of the disk's files
    assert keeper.weigh([str(tmp_path)])[1] == 1005
    assert keeper.weigh([str(tmp_path)], most_entries=10)[1] == 11 and keeper.weigh([str(tmp_path)], 10)[0] < 200_000


@pytest.fixture(autouse=True)
def _nothing_known_of_any_disk(monkeypatch):
    """As in a process that has just started: what the disk under one test does says nothing about the next one's."""
    monkeypatch.setattr(keeper, "_STAYS", {})


class SetsRoomAside:
    """A file system that has twice as much as was written ready behind the end of each file, but in folders where it was
    told to give out one block at a time. As XFS, which the disk under a test seldom is.

    ``others``: folders on the way down that belong to another file system, and what that does: ``refuses`` (as most), or
    ``ignores``, which is to take the call and leave the folder as it was (as ext4). ``trouble``: folders with an error of
    their own, or 0: somebody takes it back at once."""

    def __init__(self, monkeypatch, folder, does="stays", others=(), trouble=None) -> None:
        self.size, self.asked, self.written, self.block = {}, 0, [], os.statvfs(folder).f_bsize
        self.does, self.others, self.trouble = does, dict(others), trouble or {}
        self._fstat = os.fstat
        monkeypatch.setattr(keeper.fcntl, "ioctl", self.ioctl)
        monkeypatch.setattr(keeper, "_looked_at", self.look)
        monkeypatch.setattr(keeper.os, "fstat", lambda fd: self.on_its_disk(self._fstat(fd), os.readlink(f"/proc/self/fd/{fd}")))

    @property
    def told(self) -> set:
        return {folder for folder, size in self.size.items() if size == self.block}

    def on_its_disk(self, info, place):
        """The number of each disk is made up."""
        there = next((n for n, other in enumerate(self.others, 1) if f"{place}/".startswith(f"{other}/")), 0)
        return SimpleNamespace(st_mode=info.st_mode, st_size=info.st_size, st_blocks=info.st_blocks, st_ino=info.st_ino,
                               st_dev=1000 + there)

    def ioctl(self, fd, call, said) -> None:
        self.asked += 1
        folder, place = self._fstat(fd).st_ino, os.readlink(f"/proc/self/fd/{fd}")
        does = next((does for other, does in self.others.items() if f"{place}/".startswith(f"{other}/")), self.does)
        if does == "refuses":
            raise OSError(errno.EOPNOTSUPP, "Operation not supported")
        if call == 0x801C581F:                          # what is set there
            size = self.size.get(folder, 0)
            struct.pack_into("=5I", said, 0, 0x1080 if size else 0x80, size, 0, 7, 0)
        elif call == 0x401C5820:                        # one flag more, one block, and the rest as it was
            assert struct.unpack("=5I8x", said) == (0x1080, self.block, 0, 7, 0)
            if self.trouble.get(place):
                raise OSError(self.trouble[place], os.strerror(self.trouble[place]))
            self.written.append(folder)
            if does == "stays" and place not in self.trouble:
                self.size[folder] = self.block
        else:
            raise OSError(errno.ENOTTY, "no such call")

    def look(self, entry, _place):
        info = self.on_its_disk(entry.stat(follow_symlinks=False), entry.path)
        if stat.S_ISREG(info.st_mode) and os.stat(os.path.dirname(entry.path)).st_ino not in self.told:
            info.st_blocks += 2 * info.st_size // 512
        return info


@pytest.mark.skipif(not hasattr(os, "O_PATH"), reason="Linux")
def test_a_folder_is_weighed_by_what_was_written_where_the_disk_sets_room_aside(tmp_path, monkeypatch):
    """By everybody who weighs it: the broker before a start, the keeper while it runs, the gateway for its pictures."""
    disk, run = SetsRoomAside(monkeypatch, tmp_path), tmp_path / "run"
    second = second_hermes.SecondHermes(second_hermes.Member(name="m", folder=tmp_path, key="k"), Settings())
    second._folder()                                    # before there is anything in it
    (run / "hermes" / "new").mkdir()
    (run / "hermes" / "new" / "file").write_bytes(b"x" * 300_000)
    for has in (second_hermes.folder_room(Settings(), run, 1).has[0], keeper.weigh([str(run)])[0],
                attachments.space(run).has):
        assert 300_000 <= has < 400_000
    assert {folder.stat().st_ino for folder in (run, run / "hermes", run / "hermes" / "new")} <= disk.told


@pytest.mark.skipif(not hasattr(os, "O_PATH"), reason="Linux")
def test_a_disk_is_told_once_and_never_of_what_lies_elsewhere(tmp_path, monkeypatch):
    disk, own, others = SetsRoomAside(monkeypatch, tmp_path), tmp_path / "own", tmp_path / "others"
    (own / "in").mkdir(parents=True)
    (others / "in").mkdir(parents=True)
    keeper.weigh([str(own)])
    assert disk.told == {own.stat().st_ino, (own / "in").stat().st_ino} == set(disk.written) and len(disk.written) == 2
    assert disk.asked == 6                              # each: what there is, the call, and whether it stayed
    keeper.weigh([str(own)])
    assert disk.asked == 8 and len(disk.written) == 2   # it is only asked whether that still holds
    (own / "link").symlink_to(others)                   # in the place of a folder, right after that was looked at
    assert keeper.only_as_written(str(own / "link"), str(own)) and keeper.only_as_written(str(own / "link" / "in"), str(own))
    assert not disk.told & {others.stat().st_ino, (others / "in").stat().st_ino}


@pytest.mark.skipif(not hasattr(os, "O_PATH"), reason="Linux")
@pytest.mark.parametrize("says", ["ENOTTY", "EOPNOTSUPP", "EINVAL", "ENOSYS"])
def test_a_disk_that_cannot_be_told_is_weighed_as_it_is(tmp_path, monkeypatch, says):
    """Most: they set nothing aside. Each is asked once for all that is weighed, not for every folder."""
    asked = []

    def cannot(fd, call, said):
        asked.append(call)
        raise OSError(getattr(errno, says), "Inappropriate ioctl for device")

    (tmp_path / "a" / "b" / "c").mkdir(parents=True)
    (tmp_path / "a" / "b" / "file").write_bytes(b"x" * 100_000)
    monkeypatch.setattr(keeper.fcntl, "ioctl", cannot)
    size, count = keeper.weigh([str(tmp_path)])
    assert 100_000 <= size < 200_000 and count == 4 and len(asked) == 1
    assert keeper.weigh([str(tmp_path)]) == (size, count) and len(asked) == 1
    assert not keeper.only_as_written(str(tmp_path / "a"), str(tmp_path)) and len(asked) == 1


@pytest.mark.skipif(not hasattr(os, "O_PATH"), reason="Linux")
def test_a_disk_that_takes_the_call_and_does_nothing_is_written_to_once(tmp_path, monkeypatch):
    """As ext4: each call that it takes is a write to the folder, and the folder is weighed every few seconds."""
    for name in "abc":
        (tmp_path / name / "in").mkdir(parents=True)
    (tmp_path / "a" / "file").write_bytes(b"x" * 100_000)
    disk = SetsRoomAside(monkeypatch, tmp_path, does="ignores")
    weighs = keeper.weigh([str(tmp_path)])
    assert disk.written == [tmp_path.stat().st_ino] and disk.asked == 3 and weighs[0] >= 300_000 and weighs[1] == 7
    looked_at, tell = [], keeper.only_as_written
    monkeypatch.setattr(keeper, "only_as_written", lambda folder, place: looked_at.append(folder) or tell(folder, place))
    assert keeper.weigh([str(tmp_path)]) == weighs and len(disk.written) == 1 and disk.asked == 3
    assert looked_at == [str(tmp_path)]                 # the others are not even opened for that
    assert not tell(str(tmp_path / "a"), str(tmp_path)) and disk.asked == 3


@pytest.mark.skipif(not hasattr(os, "O_PATH"), reason="Linux")
@pytest.mark.parametrize("does, asked", [("refuses", 1), ("ignores", 3)])
def test_what_one_disk_does_says_nothing_about_another(tmp_path, monkeypatch, does, asked):
    """Neither of the two: the folder that is weighed, and one in it on another disk."""
    (tmp_path / "other" / "in").mkdir(parents=True)
    (tmp_path / "own" / "in").mkdir(parents=True)
    own = {tmp_path.stat().st_ino, (tmp_path / "own").stat().st_ino, (tmp_path / "own" / "in").stat().st_ino}
    disk = SetsRoomAside(monkeypatch, tmp_path, others={str(tmp_path / "other"): does})
    keeper.weigh([str(tmp_path)])
    assert disk.told == own and len(disk.written) == 3 + (does == "ignores") and disk.asked == 9 + asked
    keeper.weigh([str(tmp_path)])
    assert len(disk.written) == 3 + (does == "ignores") and disk.asked == 9 + asked + 3
    monkeypatch.setattr(keeper, "_STAYS", {})           # the other way round
    disk = SetsRoomAside(monkeypatch, tmp_path, does=does, others={str(tmp_path / "own"): "stays"})
    keeper.weigh([str(tmp_path)])
    assert disk.told == own - {tmp_path.stat().st_ino} and disk.asked == asked + 6


@pytest.mark.skipif(not hasattr(os, "O_PATH"), reason="Linux")
@pytest.mark.parametrize("which,trouble", [("", errno.EPERM), ("", errno.ENOSPC), ("a", errno.EPERM), ("a", errno.ENOSPC),
                                           ("a", errno.EINVAL), ("a", 0), ("a/in", errno.EPERM)])
def test_a_folder_with_a_trouble_of_its_own_leaves_the_others_out_of_it(tmp_path, monkeypatch, which, trouble):
    """It is another user's, say. The next time it is asked again: a disk that was full may have room by then. (``EINVAL``
    from the first folder there is would count for all of them.)"""
    for name in "abc":
        (tmp_path / name / "in").mkdir(parents=True)
    disk = SetsRoomAside(monkeypatch, tmp_path, trouble={str(tmp_path / which): trouble})
    keeper.weigh([str(tmp_path)])
    every = {folder.stat().st_ino for folder in (tmp_path, *tmp_path.rglob("*"))}
    assert disk.told == every - {(tmp_path / which).stat().st_ino}
    assert not keeper.only_as_written(str(tmp_path / which), str(tmp_path))
    disk.trouble.clear()
    keeper.weigh([str(tmp_path)])
    assert disk.told == every


@pytest.mark.skipif(not hasattr(os, "O_PATH"), reason="Linux")
def test_a_size_somebody_else_set_is_taken_back(tmp_path, monkeypatch):
    """That a folder was told once is not enough: it is asked each time it is weighed."""
    (tmp_path / "in").mkdir()
    disk = SetsRoomAside(monkeypatch, tmp_path)
    keeper.weigh([str(tmp_path)])
    inside = (tmp_path / "in").stat().st_ino
    disk.size[inside] = 1 << 30
    keeper.weigh([str(tmp_path)])
    assert disk.size[inside] == disk.block and disk.written[2:] == [inside]


@pytest.mark.skipif(not hasattr(os, "O_PATH"), reason="Linux")
def test_a_folder_that_was_weighed_is_not_written_to_again(tmp_path):
    """On the disk there is, whatever that does. Where it does not hold, one folder is tried and no other."""
    folders = [tmp_path, *(tmp_path / str(n) for n in range(300))]
    for folder in folders[1:]:
        folder.mkdir()

    def written_to() -> int:
        before = [folder.stat().st_ctime_ns for folder in folders]
        time.sleep(0.05)                                # more than the clock of a disk takes from one time to the next
        keeper.weigh([str(tmp_path)])
        return sum(folder.stat().st_ctime_ns != was for folder, was in zip(folders, before))

    first = written_to()
    assert first <= (len(folders) if keeper.only_as_written(str(tmp_path), str(tmp_path)) else 1)
    assert written_to() == 0 == written_to()


@pytest.mark.skipif(not hasattr(os, "O_PATH"), reason="Linux")
@pytest.mark.parametrize("does, posix", [("stays", True), ("refuses", True), ("ignores", True), ("refuses", False)])
def test_the_keeper_says_once_where_the_disk_cannot_be_told(tmp_path, monkeypatch, does, posix):
    """However often it weighs. Nothing of the folder for sockets, in which no file grows, and nothing where only the
    length of a file is weighed, which no room behind it adds to (Windows)."""
    monkeypatch.setattr(keeper, "POSIX", posix)
    (tmp_path / "run").mkdir()
    (tmp_path / "sockets").mkdir()
    SetsRoomAside(monkeypatch, tmp_path, does=does)
    run, weighed, weigh = str(tmp_path / "run"), [], keeper.weigh
    watcher, said, watch = _watched(monkeypatch, "watch_folder", {"places": [run], "way": [], "open_files": 9}, WEIGH=0,
                                    weigh=lambda places, *most: weighed.extend(places) or weigh(places, *most))
    watcher.sockets, watcher.disk = str(tmp_path / "sockets"), keeper.Room((1 << 30, 1000), (None, None, None), (0, 0), LEAST_FREE)
    monkeypatch.setattr(keeper, "unnamed", lambda: weighed.count(run) > 2 and watcher.gone.set() or 0)
    watch()
    assert weighed.count(run) == 3 <= weighed.count(watcher.sockets)
    assert said == ([{"not_told": run}] if does != "stays" and posix else [])


def test_what_the_keeper_says_of_the_disk_is_logged_and_in_the_state(tmp_path, caplog):
    """``status`` reads that from there (``limits``) and weighs nothing itself."""
    second = second_hermes.SecondHermes(second_hermes.Member(name="m", folder=tmp_path, key="k"), Settings())
    second._after, seen = lambda life, outside: None, []
    lines = [json.dumps(word).encode() + b"\n" for word in ({"limits": {"confined": 1}}, {"not_told": "/f/run"}, {"exit": 0})] + [b""]

    async def said():
        return lines.pop(0)

    async def nothing():
        return 0

    async def lives():
        life = second_hermes.Life(second.member, second.settings, 0,
                                  SimpleNamespace(stdout=SimpleNamespace(readline=said), wait=nothing, pid=0), 0)
        second.changed = lambda: seen.append(dict(life.limits))
        await second._listen(life)

    with caplog.at_level("INFO"):
        asyncio.run(lives())
    assert seen[:2] == [{"confined": 1}, {"confined": 1, "not_told": "/f/run"}]
    assert [r.getMessage() for r in caplog.records if "/f/run" in r.getMessage()] == [f"m: {second_hermes.NOT_TOLD} (/f/run)"]


@pytest.mark.skipif(not sys.platform.startswith("linux"), reason="no port can be kept there")
async def test_what_the_keeper_says_after_the_start_comes_into_the_state_too(tmp_path):
    """The keeper weighs for the first time when Hermes may be up already. What it says then is written at once, not only
    when something else of the state changes: what was written last is kept apart from what a second Hermes goes on
    changing."""
    orders = launch.Broker(port=0, folder=tmp_path, settings={}, shut=(), members=[
        second_hermes.Member(name="m", folder=tmp_path / "m", key="k")])._orders
    with socket.create_server(("127.0.0.1", 0)) as listener:
        _, *handed, wrong = main.parse(json.dumps(dict(orders, listener=listener.fileno(), gateway_pid=os.getpid())))
        broker = main.Broker(listener, *handed)
        try:
            second = broker.helpers["m"]
            second.life = life = SimpleNamespace(pid=7, answered=0, limits={"confined": 1})
            broker._write_status()
            assert json.loads(broker.status.read_text(encoding="utf-8"))["members"]["m"]["limits"] == {"confined": 1}
            life.limits["not_told"] = "/f/run"
            broker._write_status()
            assert json.loads(broker.status.read_text(encoding="utf-8"))["members"]["m"]["limits"] == {
                "confined": 1, "not_told": "/f/run"}
        finally:
            second.life = None
            second.port.let_go()


@pytest.mark.skipif(not hasattr(os, "O_PATH"), reason="Linux")
def test_what_a_growing_file_weighs_is_what_was_written(tmp_path):
    """On the disk there is, whatever that does."""
    keeper.weigh([str(tmp_path)])
    (tmp_path / "below").mkdir()
    with open(tmp_path / "below" / "grows", "wb", buffering=0) as grows:
        for _ in range(40):
            grows.write(os.urandom(MIB))
        os.fsync(grows.fileno())
        assert 40 * MIB <= keeper.weigh([str(tmp_path)])[0] < 45 * MIB
        os.unlink(tmp_path / "below" / "grows")
        assert keeper.weigh([str(tmp_path)])[0] < MIB
        with subprocess.Popen(["sleep", "60"], stdin=grows) as holds:    # deleted, and open in one below this process
            grows.close()
            assert 40 * MIB <= keeper.unnamed() < 45 * MIB
            holds.kill()


@pytest.mark.skipif(not hasattr(os, "posix_fallocate") or not hasattr(os, "O_PATH"), reason="Linux")
def test_room_behind_the_end_of_a_file_counts(tmp_path):
    """Whoever has it keeps it from everybody else. It is not in the file's length, and neither are its holes in what it
    takes."""
    libc = ctypes.CDLL(None, use_errno=True)
    with open(tmp_path / "ahead", "wb") as ahead:
        if libc.fallocate(ahead.fileno(), 1, ctypes.c_long(0), ctypes.c_long(8 * MIB)):        # 1: its length stays
            pytest.skip(f"not on this disk: {os.strerror(ctypes.get_errno())}")
    with open(tmp_path / "holes", "wb") as holes:
        holes.truncate(1 << 40)
        holes.write(b"x" * MIB)
    assert (tmp_path / "ahead").stat().st_size == 0 and 9 * MIB <= keeper.weigh([str(tmp_path)])[0] < 11 * MIB


def test_a_folder_too_deep_to_look_through_is_said_to_be(tmp_path):
    here = os.getcwd()
    os.chdir(tmp_path)
    try:
        for _ in range(30):
            os.mkdir("d" * 200)
            os.chdir("d" * 200)
    finally:
        os.chdir(here)
    with pytest.raises(OSError):
        keeper.weigh([str(tmp_path)])


@pytest.mark.skipif(not os.path.isdir("/proc/self/task"), reason="Linux")
def test_a_deep_folder_takes_no_open_file_from_the_others(tmp_path):
    """Each folder on the way down is one. Where the system gives few, two that are weighed at a time have half as many each
    for that as one alone: a deeper one is said to be too deep itself, and not the one beside it, that finds none left."""
    def weighs():
        import resource

        for _ in range(100):
            os.mkdir("d")
            os.chdir("d")
        resource.setrlimit(resource.RLIMIT_NOFILE, (256, 256))
        found = [keeper.weigh([str(tmp_path)])[1]]
        with pytest.raises(OSError) as deep:
            keeper.weigh([str(tmp_path)], beside=2)
        return [*found, deep.value.errno in keeper.TOO_DEEP, errno.EMFILE in keeper.TOO_DEEP]

    here = os.getcwd()
    os.chdir(tmp_path)
    try:
        assert _in_a_child(weighs) == [100, True, False]
    finally:
        os.chdir(here)


@pytest.mark.skipif(os.geteuid() == 0, reason="nothing is closed to root")
@pytest.mark.parametrize("mode", [0, 0o200, 0o400, 0o600])
def test_a_folder_that_is_closed_in_any_way_is_opened_to_be_weighed(tmp_path, mode):
    """One that can be listed and not gone into, too: it held its profile until somebody came to mend it."""
    (tmp_path / "a" / "b").mkdir(parents=True)
    (tmp_path / "a" / "b" / "file").touch()
    (tmp_path / "a" / "b").chmod(mode)
    (tmp_path / "a").chmod(mode)
    assert keeper.weigh([str(tmp_path)])[1] == 3


@pytest.mark.skipif(not hasattr(os, "fwalk"), reason="no such folders there")
def test_a_folder_is_removed_whatever_was_made_of_it(tmp_path):
    """Deeper than a path is long, read-only, closed: nothing of it stays, nor gathers from one folder to the next."""
    run, here = tmp_path / "run", os.getcwd()
    run.mkdir()
    (run / "elsewhere").symlink_to(tmp_path / "kept")
    (tmp_path / "kept").mkdir(mode=0o500)
    os.chdir(run)
    try:
        for _ in range(30):
            os.mkdir("d" * 200)
            os.chdir("d" * 200)
        Path("file").write_text("deep down")
        os.chmod(".", 0)
    finally:
        os.chdir(here)
    keeper.clear(str(run))
    assert [p.name for p in tmp_path.iterdir()] == ["kept"]
    assert (tmp_path / "kept").stat().st_mode & 0o777 == 0o500


@pytest.mark.skipif(not hasattr(os, "fwalk"), reason="no such folders there")
def test_a_folder_deeper_than_files_may_be_open_is_removed(tmp_path):
    import resource

    here = tmp_path / "run"
    here.mkdir()
    (here / "beside").mkdir()
    (here / "beside" / "file").touch()
    fd = os.open(here, os.O_RDONLY)
    for _ in range(300):
        os.mkdir("d", dir_fd=fd)
        os.close(os.open("file", os.O_CREAT, dir_fd=fd))
        below = os.open("d", os.O_RDONLY, dir_fd=fd)
        os.close(fd)
        fd = below
    before = resource.getrlimit(resource.RLIMIT_NOFILE)
    resource.setrlimit(resource.RLIMIT_NOFILE, (fd + 100, before[1]))
    os.close(fd)
    try:
        keeper.clear(str(here))
    finally:
        resource.setrlimit(resource.RLIMIT_NOFILE, before)
    assert not list(tmp_path.iterdir())


@pytest.mark.skipif(not hasattr(os, "O_PATH"), reason="Linux")
def test_rights_are_given_back_to_the_thing_itself(tmp_path):
    """Whatever became of it, and to nobody else; never to what a link in its place leads to."""
    (tmp_path / "theirs").mkdir(mode=0o755)
    (tmp_path / "theirs").chmod(0o755)
    (tmp_path / "link").symlink_to(tmp_path / "theirs")
    (tmp_path / "file").touch(0o644)
    for mode in (0, 0o777, 0o500):
        (tmp_path / "run").mkdir(exist_ok=True)
        (tmp_path / "run").chmod(mode)
        keeper.regain(str(tmp_path / "run"))
        assert (tmp_path / "run").stat().st_mode & 0o7777 == 0o700
    keeper.regain(str(tmp_path / "link"))
    keeper.regain(str(tmp_path / "file"))               # a file where a folder belongs is left for what comes next
    assert (tmp_path / "theirs").stat().st_mode & 0o777 == 0o755 and (tmp_path / "file").stat().st_mode & 0o100 == 0
    keeper.regain(str(tmp_path / "file"), folder=False)
    assert (tmp_path / "file").stat().st_mode & 0o777 == 0o600
    keeper.regain(str(tmp_path / "gone"))
    # On the way to a folder in one the second Hermes writes in there may be a link by now.
    (tmp_path / "theirs" / "in").mkdir()
    (tmp_path / "theirs" / "in").chmod(0o755)
    (tmp_path / "run" / "out").symlink_to(tmp_path / "theirs")
    (tmp_path / "run" / "in").mkdir()
    (tmp_path / "run" / "in").chmod(0)
    for name in ("out/in", "in"):
        keeper.regain(str(tmp_path / "run" / name), below=str(tmp_path / "run"))
    assert (tmp_path / "theirs" / "in").stat().st_mode & 0o777 == 0o755
    assert (tmp_path / "run" / "in").stat().st_mode & 0o777 == 0o700


# ── how much it takes ─────────────────────────────────────────────────────────────────────────────

@pytest.fixture
def family(tmp_path):
    """A child of this process with 5 of its own and one that has ended, for which it has not asked."""
    import subprocess

    code = ("import os, time\nfor _ in range(5):\n    if os.fork() == 0:\n        time.sleep(60)\n        os._exit(0)\n"
            "if os.fork() == 0:\n    os._exit(0)\nprint('there', flush=True)\ntime.sleep(60)")
    child = subprocess.Popen([sys.executable, "-c", code], stdout=subprocess.PIPE, start_new_session=True)
    child.stdout.readline()
    yield child
    os.killpg(child.pid, 9)
    child.wait()
    child.stdout.close()


@pytest.mark.skipif(not os.path.isdir("/proc/self/task"), reason="Linux")
@pytest.mark.parametrize("listed", [True, False])
def test_a_thread_that_ends_while_it_is_looked_at_hides_nobody(family, monkeypatch, listed):
    """And a kernel that keeps no list of a process' children hides nobody either."""
    before, listdir, exists = keeper.below()[0], os.listdir, os.path.exists

    def one_more(place):
        if str(place).endswith("/fd") and keeper._stat(str(place)[:-3])[:1] == ["Z"]:
            raise PermissionError(place)                # as kernels do for a dead one, 7.3 no longer
        return [*(["999999999"] if str(place).endswith("/task") else []), *listdir(place)]

    monkeypatch.setattr(os, "listdir", one_more)
    monkeypatch.setattr(os.path, "exists", lambda p: exists(p) and (listed or not str(p).endswith("/children")))
    tasks, files, closed = keeper.below()
    assert before >= 7 and tasks >= before + 7 and files >= 6 * 3 and not closed
    assert family.pid in keeper.children()


@pytest.mark.skipif(not os.path.isdir("/proc/self/task"), reason="Linux")
def test_one_that_is_not_to_be_seen_counts_and_is_said_to_be_there(family, monkeypatch):
    """As where /proc shows a user only what it may look into. One that has ended meanwhile counts, and no more."""
    listdir = os.listdir

    def closed(place):
        if str(place) == f"/proc/{family.pid}/task":
            raise FileNotFoundError(place)
        return listdir(place)

    monkeypatch.setattr(os, "listdir", closed)
    without = keeper.below()
    monkeypatch.setattr(os, "kill", lambda pid, number: (_ for _ in ()).throw(ProcessLookupError()))
    ended = keeper.below()
    monkeypatch.undo()
    assert without[2] and not ended[2] and without[0] == ended[0] == keeper.below()[0] - 6


@pytest.mark.skipif(not os.path.isdir("/proc/self/task"), reason="Linux")
def test_the_rest_is_ended_though_the_kernel_does_not_list_it():
    """It leaves some out of a process' list of children while others end."""
    def ends():
        if os.fork() == 0:
            os.execvp("sleep", ["sleep", "60"])
        lists, listed = [[], [], []], keeper.children
        keeper.children = lambda: lists.pop() if lists else listed()
        keeper.Keeper({}).end_the_rest()
        return [len(lists), keeper._childless()]

    assert _in_a_child(ends) == [0, True]


def test_what_went_on_a_disk():
    """All that went since it started counts with what it had, where less is left than it may have."""
    may = 256, 1000
    room = keeper.Room(may, (900, 5000, 70), (100, 50), LEAST_FREE)
    assert room.short((900, 5000, 70)) == (0, 0) == room.short((300, 1100, 9000))    # there is room all the same
    assert room.short((200, 1100, 9000)) == (700, 0) and room.short((200, 900, 4170)) == (700, 4100)
    assert room.short((300, 900, 80)) == (0, 0)         # room for files that went for bytes: nobody made any
    room.has((1200, 5000, 70), (300, 60))               # somebody made room
    assert room.short((200, 5000, 70)) == (1200, 0)
    assert room.short((None, None, None)) == (0, 0)     # the system does not say
    with_folder = keeper.Room(may, (440, None, None), (100, 50), LEAST_FREE)  # neither is too much without the other
    assert with_folder.short((240, None, None)) == (200, 0) and with_folder.short((290, None, None)) == (0, 0)
    late = keeper.Room(may, (200, None, None), (50, 50), LEAST_FREE)    # the next one, on a disk that is low already
    assert late.short((0, None, None)) == (0, 0)


def test_what_is_written_while_it_is_weighed_counts_once(monkeypatch):
    """Not as room there was before, and as found in its folder too."""
    left = iter([(300, None, None), (200, None, None)])
    watcher, said, watch = _watched(monkeypatch, "watch_folder", {"places": [""], "way": [], "open_files": 9}, _free=lambda _: next(left),
                                    weigh=lambda *a: (200, 50))
    watcher.disk = keeper.Room((256, 1000), (300, None, None), (100, 50), LEAST_FREE)
    monkeypatch.setattr(keeper, "unnamed", lambda: watcher.gone.set() or 0)
    watch()
    assert said == [] and watcher.disk.short((200, None, None)) == (0, 0)


def test_who_wrote_most_of_what_went_last(monkeypatch):
    """What it wrote while there was room says nothing about who filled the disk."""
    wrote = [0]
    monkeypatch.setattr(keeper, "written", lambda: wrote[0])
    room = keeper.Room((256 * MIB, 1000), (900 * MIB, None, None), (100 * MIB, 50), LEAST_FREE)
    wrote[0] = 5000 * MIB
    room.has((800 * MIB, None, None), (100 * MIB, 50))
    assert not room.wrote_most((200 * MIB, None, None))
    wrote[0] = 5300 * MIB
    room.has((200 * MIB, None, None), (100 * MIB, 50))              # too little by now: what there was before is what counts
    assert room.wrote_most((200 * MIB, None, None)) and not room.wrote_most((199 * MIB, None, None))
    assert not room.wrote_most((900 * MIB, None, None)) and not room.wrote_most((None, None, None))
    room = keeper.Room((50 * MIB, 1000), (900 * MIB, None, None), (0, 50), LEAST_FREE)
    wrote[0] = 6000 * MIB
    room.has((119 * MIB, None, None), (0, 50))
    wrote[0] = 6100 * MIB
    room.has((117 * MIB, None, None), (0, 50))          # nearly full is too little as well, whatever it may have
    assert room.before == (119 * MIB, 6000 * MIB)


def _watched(monkeypatch, what, orders, **patches) -> tuple:
    """What the keeper says while it watches: ``what`` of it, with looks that follow each other at once."""
    watcher, said = keeper.Keeper(orders), []
    monkeypatch.setattr(keeper, "LOOK", 0.001)
    monkeypatch.setattr(keeper, "say", lambda **event: said.append(event))
    for name, value in patches.items():
        monkeypatch.setattr(keeper, name, value)
    monkeypatch.setattr(watcher, "_signal", lambda number: said.append(number))
    return watcher, said, lambda: watcher._watch(getattr(watcher, what))


@pytest.mark.parametrize("left,wrote,looks", [
    ([200] * 15, 350, 2), ([200] * 15, 349, 9), ([200] * 8 + [800] * 4, 0, 0), ([300] * 9, 900, 0),
    ([200, 300] * 15, 349, 0), ([200, 300, 300, 200] * 5, 900, 4), ([117] * 15, 0, 9), ([117] * 15, 900, 2)],
    ids=["it wrote that", "it did not", "another one had it", "there is room", "others, for moments", "it, for moments",
         "nearly full", "by it"])
def test_one_that_may_have_filled_the_disk_is_ended(monkeypatch, left, wrote, looks):
    """At the second look where it wrote most of what went, and else when no other one's end has given the room back."""
    mib, seen = 1 << 20, iter(left)

    def free(place):
        if (now := next(seen, None)) is None:
            watcher.gone.set()
        return now and now * mib, None, None

    watcher, said, watch = _watched(monkeypatch, "watch_disk", {"places": [""]}, _free=free, written=lambda: 0)
    watcher.disk = keeper.Room((256 * mib, 1000), (900 * mib, None, None), (100 * mib, 50), LEAST_FREE)
    monkeypatch.setattr(keeper, "written", lambda: wrote * mib)
    watch()
    if looks:
        full = "nearly full: it has 117 MiB left, and a start needs 118"
        assert ("700 MiB of it went" if left[0] == 200 else full) in said[0]["too_much"] and "folder" not in said[0] and said[1] == 9
        assert len(list(seen)) == len(left) - looks
    else:
        assert said == []


def test_nobody_can_wait_for_the_end_of_a_look_at_the_disk(monkeypatch):
    """A second Hermes sees when its keeper has looked. The next look can come at once, and is never late."""
    waits, orders = [], {"places": [""]}
    watcher, _, watch = _watched(monkeypatch, "watch_disk", orders, _free=lambda _: (900 * MIB, None, None), written=lambda: 0)
    watcher.disk = keeper.Room((256 * MIB, 1000), (900 * MIB, None, None), (0, 0), LEAST_FREE)
    watcher.gone = SimpleNamespace(wait=lambda seconds: waits.append(seconds) or len(waits) > 200)
    watch()
    assert min(waits) < keeper.LOOK / 5 and keeper.LOOK / 5 * 4 < max(waits) <= keeper.LOOK and len(set(waits)) > 150


def test_one_that_has_no_part_in_it_and_no_more_than_it_may_is_ended_on_a_full_disk(monkeypatch):
    """The gateway needs what is left, whatever a folder may hold."""
    left = iter([300] + [117] * 15)

    def free(place):
        if (now := next(left, None)) is None:
            watcher.gone.set()
        return now and now * MIB, None, None

    watcher, said, watch = _watched(monkeypatch, "watch_disk", {"places": [""]}, _free=free, written=lambda: 0)
    watcher.disk = keeper.Room((1 << 40, 1000), (300 * MIB, None, None), (0, 0), LEAST_FREE)
    watch()
    assert said and "nearly full" in said[0]["too_much"] and "folder" not in said[0] and said[1] == 9


@pytest.mark.parametrize("given,ended", [("100\t200\n", False), ("100\t150\n", True), ("90\t200\n", True), ("300\t400\n", True),
                                         ("", False), (None, False)])
def test_all_are_ended_where_the_system_gives_out_other_ports(tmp_path, monkeypatch, given, ended):
    """The kernel takes no notice of a share outside of those, and one inside of them may be another's by now."""
    said, left = tmp_path / "given", [1] * 5
    if given is not None:
        said.write_text(given)
    watcher, heard, watch = _watched(monkeypatch, "watch_processes", {
        "processes": 9, "open_files": 9, "given_out": "100\t200"}, GIVEN_OUT=str(said), below=lambda *_: (1, 1, False))
    monkeypatch.setattr(watcher.gone, "wait", lambda _: not left or not left.pop())
    watch()
    assert [event for event in heard if isinstance(event, dict) and "other ports" in event["too_much"]] == heard[:1]
    assert bool(heard) == ended


@pytest.mark.skipif(not os.path.isdir("/proc/self/task"), reason="Linux")
def test_what_there_was_is_looked_up_before_anything_is_started(tmp_path, monkeypatch):
    """What an earlier one left in the folder may run before the first look."""
    def starts():
        orders = {"places": [str(tmp_path)], "way": [], "folder_has": [7, 1], "log": str(tmp_path / "log"),
                  "log_bytes": 1000, "lock": str(tmp_path / "lock"), "lock_seconds": 1, "inside": {}, "env": {},
                  "short_name": "dsp-x-", "short_places": [], "inside_env": "X", "argv": ["/nowhere"], "cwd": "/",
                  "folder_bytes": 100, "folder_entries": 100, "disk_free": LEAST_FREE}
        begins = keeper.Keeper(orders)
        try:
            begins.start()
        except FileNotFoundError:
            return [begins.disk.most[0] - keeper._free(str(tmp_path))[0] > -(1 << 30) and begins.disk.most[0] > 7]

    assert _in_a_child(starts) == [True]


@pytest.mark.skipif(not os.path.isdir("/proc/self/task"), reason="Linux")
def test_a_keeper_that_cannot_look_says_so_and_not_that_there_is_nobody(family):
    """No file may be opened any more: weighing a folder of a thousand folders one in the other came to that."""
    def looks():
        import resource

        hard = resource.getrlimit(resource.RLIMIT_NOFILE)[1]
        resource.setrlimit(resource.RLIMIT_NOFILE, (3, hard))
        try:
            keeper.below()
        except OSError as exc:
            resource.setrlimit(resource.RLIMIT_NOFILE, (64, hard))
            keeper.open_enough()
            return [exc.errno, resource.getrlimit(resource.RLIMIT_NOFILE)[0] == hard]

    assert _in_a_child(looks) == [errno.EMFILE, True]


@pytest.mark.parametrize("trouble,new_folder", [
    (OSError(errno.ENAMETOOLONG, "too deep"), True), (OSError(errno.EIO, "a bad disk"), False),
    (OSError(errno.EMFILE, "none left"), False),
    (PermissionError(errno.EACCES, "closed"), False), (RuntimeError("nobody thought of it"), False)])
def test_one_that_cannot_be_watched_is_ended(tmp_path, monkeypatch, trouble, new_folder):
    """And it keeps its folder, but where a new one is the cure."""
    def fails(*args):
        raise trouble

    watcher, said, watch = _watched(monkeypatch, "watch_folder", {"places": [str(tmp_path)], "way": [], "open_files": 9}, weigh=fails)
    watcher.disk = keeper.Room((1 << 30, 1000), (None, None, None), (0, 0), LEAST_FREE)
    watch()
    assert str(trouble.args[-1]) in said[0]["too_much"] and said[0].get("folder", False) is new_folder and said[1] == 9


def test_why_it_was_ended_is_said_before_its_exit(monkeypatch):
    """What waits for its end holds this lock and says the exit after that: the broker goes by what comes first."""
    watcher, said, _ = _watched(monkeypatch, "watch_disk", {})
    monkeypatch.setattr(keeper, "say", lambda **event: said.append((event, watcher.guard.locked())))
    watcher._too_much("it did")
    assert said == [({"too_much": "it did"}, True), 9]


@pytest.mark.skipif(not os.path.isdir("/proc/self/task"), reason="Linux")
def test_what_is_written_below_it_is_seen(tmp_path):
    import subprocess

    before = keeper.written()
    code = f"open({str(tmp_path / 'x')!r}, 'wb').write(bytes(3 << 20)); print('done', flush=True); input()"
    child = subprocess.Popen([sys.executable, "-c", code], stdin=subprocess.PIPE, stdout=subprocess.PIPE)
    child.stdout.readline()
    assert keeper.written() - before >= 3 << 20
    child.communicate(b"\n")


@pytest.mark.skipif(os.geteuid() == 0, reason="nothing is closed to root")
def test_a_folder_the_operator_put_elsewhere_is_opened_through_a_closed_one(tmp_path):
    """The link is seen only when what it lies in is open again."""
    top, elsewhere = tmp_path / "top", tmp_path / "elsewhere"
    top.mkdir()
    elsewhere.mkdir()
    (top / "m").symlink_to(elsewhere)
    elsewhere.chmod(0)
    top.chmod(0)
    assert second_hermes._open_way(top, top / "m") == [str(top), str(elsewhere)]
    assert {p.stat().st_mode & 0o777 for p in (top, elsewhere)} == {0o700}


@pytest.mark.parametrize("wrote", ["[100, 5]", "", "{}", "[1]", None])
def test_the_last_limit_is_kept_for_the_next_broker(tmp_path, wrote):
    """What nobody can read says nothing."""
    member = second_hermes.Member(name="m", folder=tmp_path, key="k")
    if wrote is not None:
        (tmp_path / "run.limit.json").write_text(wrote)
    first = second_hermes.SecondHermes(member, Settings())
    assert first._might == ((100, 5) if wrote == "[100, 5]" else (float("inf"),) * 2)
    first._write_limit(300, 7)
    assert second_hermes.SecondHermes(member, Settings())._might == (300, 7) == first._might
    first._folder()
    first._lay_aside("it was said of that one")
    assert second_hermes.SecondHermes(member, Settings())._might == (float("inf"),) * 2 == first._might


def test_folders_are_not_made_behind_a_link(tmp_path):
    """The broker makes them, and nothing holds the broker back."""
    (tmp_path / "run").mkdir()
    (tmp_path / "theirs").mkdir()
    (tmp_path / "run" / "home").symlink_to(tmp_path / "theirs")
    with pytest.raises(OSError) as refused:
        second_hermes.folder_in(tmp_path / "run", ("home", ".git"))
    assert refused.value.errno in second_hermes.MADE_WRONG and not list((tmp_path / "theirs").iterdir())
    os.close(second_hermes.folder_in(tmp_path / "run", ("a", "b")))
    assert (tmp_path / "run" / "a" / "b").stat().st_mode & 0o777 == 0o700


def allowing(folders=9, **settings) -> Settings:
    """The operator lets the plugin lay so many folders aside by itself."""
    return Settings(member_new_folders=folders, **settings)


def _filled(tmp_path, settings=allowing(member_folder_files=10), name="large", **member):
    """A second Hermes whose folder has 17 files: more than it may, where nothing else is said."""
    second = second_hermes.SecondHermes(second_hermes.Member(name="m", folder=tmp_path, key="k", **member), settings)
    second._folder()
    for number in range(10):
        (tmp_path / "run" / "hermes" / f"{name}{number}").touch()
    return second


def _large(tmp_path) -> list:
    """Every folder that has it, by where it lies."""
    return sorted("/".join(p.relative_to(tmp_path).parts[:-2:2]) for p in tmp_path.rglob("large0"))


@pytest.mark.parametrize("when", ["", "over", "next broker", "unseen"])
def test_a_folder_that_grew_too_large_is_laid_aside_whenever(tmp_path, when):
    second = _filled(tmp_path)
    second.runs.begin_anew("s1")
    second._write_limit(*((1 << 40, 10) if when == "unseen" else (1 << 40, 100)))
    if when == "next broker":
        second.grew.touch()
        second = second_hermes.SecondHermes(second.member, second.settings)
    elif when != "unseen":
        second.outgrown, second.trial = True, when
    second._folder()
    assert not second.grew.exists() and second._last_limit()[1] == 10   # what was said of the other one is with that
    assert _large(tmp_path) == ["set-aside/run"] and (tmp_path / "run" / "hermes").is_dir()
    (said,), entry = second.laid_aside(), next((tmp_path / "set-aside").iterdir())
    assert said["folder"] == str(entry) and "in 17 files, and it may have" in said["why"] and said["since"].endswith("Z")
    assert "s1~" in (entry / "runs.json").read_text() and second.runs.name("s1") == "s1"
    assert (entry / "run.limit.json").exists()


def test_nothing_that_was_laid_aside_makes_way_for_another(tmp_path, monkeypatch):
    """Three in the same second, and one that lies there already."""
    monkeypatch.setattr(second_hermes.time, "gmtime", lambda *_: time.struct_time((2026, 12, 24, 1, 2, 3, 3, 358, 0)))
    second = _filled(tmp_path)
    for number in range(3):
        for file in range(10):
            (tmp_path / "run" / "hermes" / f"large{file}").write_text(str(number))
        second.outgrown = True
        second._folder()
    found = sorted((tmp_path / "set-aside").iterdir())
    assert [p.name for p in found] == [f"2026-12-24T010203Z{more}" for more in ("", "-2", "-3")]
    assert [(p / "run" / "hermes" / "large0").read_text() for p in found] == ["0", "1", "2"]
    assert [said["folder"] for said in second.laid_aside()] == [str(p) for p in found]


@pytest.mark.parametrize("trial", [True, False])
@pytest.mark.parametrize("step", range(1, 20))
def test_a_broker_that_ends_while_a_folder_is_laid_aside_loses_nothing(tmp_path, monkeypatch, trial, step):
    """Whatever step was its last: the next ones come to the same, and every folder is still there with its runs. In a
    trial the old one comes back."""
    second = _filled(tmp_path)
    second.runs.begin_anew("large")
    if trial:
        old = tmp_path / "set-aside" / "then"
        (old / "run" / "hermes").mkdir(parents=True)
        (old / "run" / "hermes" / "good").touch()
        (old / "runs.json").write_text(json.dumps({"runs": {}, "names": {"good": "good~1"}}))
        (tmp_path / "run.on-trial").write_text("then")
    second.grew.touch()
    second, steps = second_hermes.SecondHermes(second.member, second.settings), []

    def cut(what):
        def _cut(*args, **kwargs):
            steps.append(what)
            if len(steps) == step:
                raise KeyboardInterrupt
            return what(*args, **kwargs)
        return _cut

    monkeypatch.setattr(os, "replace", cut(os.replace))
    for name in ("unlink", "mkdir", "write_text", "rmdir"):
        monkeypatch.setattr(Path, name, cut(getattr(Path, name)))
    try:
        second._folder()
    except KeyboardInterrupt:
        pass
    monkeypatch.undo()
    for _ in range(2):
        second = second_hermes.SecondHermes(second.member, second.settings)
        second._folder()
    assert not second.grew.exists() and _large(tmp_path) == ["set-aside/run"]
    entry = next((tmp_path / "set-aside").glob("*/run/hermes/large0")).parents[2]
    assert "large~" in (entry / "runs.json").read_text() and second.runs.name("large") == "large"
    if trial:
        assert (tmp_path / "run" / "hermes" / "good").exists() and second.runs.name("good") == "good~1"
        assert second.trial == "" and len(second.laid_aside()) == 1


@pytest.mark.parametrize("free,least,says", [
    ((236 * MIB, 99_999), LEAST_FREE, ""), ((90 << 30, 10_800), LEAST_FREE, ""), ((None, None), LEAST_FREE, ""),
    ((236 * MIB - 1, 99_999), LEAST_FREE, "room for 235 MiB, and another folder needs 236"),
    ((90 << 30, 10_799), LEAST_FREE, "room for 10799 files, and another folder needs 10800"),
    ((1000 * MIB, 99_999), (600 * MIB, 5400), "another folder needs 1200"), ((9 * MIB, 99), (4 * MIB, 40), "")])
def test_when_there_is_room_for_another_folder(free, least, says):
    """What has to be left of the disk decides, not what a folder may hold: 90 GiB are enough beside one of 100."""
    said = second_hermes.no_room_for_another(free, least)
    assert said == "" if not says else says in said


@pytest.mark.parametrize("free", [(235 * MIB, None, None), (1 << 40, 10_799, 7)], ids=["bytes", "files"])
@pytest.mark.parametrize("then", ["room", "raised", "the next broker"])
def test_a_folder_that_grew_too_large_stays_where_there_is_no_room_for_another(tmp_path, monkeypatch, free, then):
    """The profile is held, however often it is looked at, and goes on by itself."""
    second, now = _filled(tmp_path), [free]
    monkeypatch.setattr(second_hermes, "_free", lambda _: now[0])
    second._write_limit(1 << 50, 10)
    second.outgrown = True
    second.grew.touch()
    for _ in range(3):
        with pytest.raises(second_hermes.Held) as held:
            second._folder()
        assert "another folder needs" in str(held.value) and _large(tmp_path) == ["run"]
        if then == "the next broker":
            second = second_hermes.SecondHermes(second.member, second.settings)
    if then == "raised":
        second = second_hermes.SecondHermes(second.member, Settings(member_folder_files=1000))
    else:
        now[0] = (1 << 40, 99_999, 7)
    second._folder()
    assert _large(tmp_path) == (["run"] if then == "raised" else ["set-aside/run"]) and not second.grew.exists()


@pytest.mark.parametrize("free,says", [((118 * MIB - 1, 9999, 7), "117 MiB left, and a start needs 118"),
                                       ((1 << 40, 5399, 7), "room for 5399 more files, and a start needs 5400")])
def test_nothing_is_begun_on_a_disk_that_is_nearly_full(tmp_path, monkeypatch, free, says):
    """Not the end of a trial either, and no new folder where three in a row answered nobody."""
    second = _filled(tmp_path)
    second.outgrown, second.fruitless = True, 9
    monkeypatch.setattr(second_hermes, "_free", lambda _: free)
    with pytest.raises(second_hermes.Held, match=says):
        second._folder()
    assert _large(tmp_path) == ["run"] and second.outgrown and "nearly full" in second._elsewhere()


@pytest.mark.parametrize("asked,little,enough", [({}, 200, 300), ({"member_disk_free_mb": 200}, 300, 400)])
def test_no_new_folder_is_tried_where_there_is_no_room_for_one(tmp_path, monkeypatch, asked, little, enough):
    second = _filled(tmp_path, allowing(member_folder_files=1000, **asked))
    second.fruitless = 3
    monkeypatch.setattr(second_hermes, "_free", lambda _: (little * MIB, None, None))
    second._folder()
    assert _large(tmp_path) == ["run"] and second.trial == ""
    monkeypatch.setattr(second_hermes, "_free", lambda _: (enough * MIB, None, None))
    second._folder()
    assert _large(tmp_path) == ["set-aside/run"] and second.trial == "new"
    assert second.laid_aside()[0]["comes_back"] is True


@pytest.mark.parametrize("trial,its_own,then", [("new", True, ""), ("new", False, "new"), ("over", True, ""),
                                                ("over", False, ""), ("", True, "")])
def test_an_answer_ends_the_trial_of_the_folder_it_came_from(tmp_path, trial, its_own, then):
    """One that comes from a second Hermes that has ended says nothing any more: what follows its end is under way."""
    second, life = _filled(tmp_path, allowing(member_folder_files=1000)), SimpleNamespace(answered=0)
    if trial == "new":
        second.fruitless = 3
        second._folder()
    second.trial, second.failures, second.fruitless, second.life = trial, 5, 4, life if its_own else None
    second.answered(life)
    assert (second.trial, second.on_trial.exists()) == (then, bool(then)) and life.answered == 1
    assert second.failures == second.fruitless == second.trial_began == 0


def test_what_was_said_of_a_new_folder_is_not_said_of_the_old_one(tmp_path, monkeypatch):
    """The new one grew too large, and the broker ended right after the old one was back. That has more than the setting
    allows by now, but it did not grow: it is held, not laid aside."""
    second = _filled(tmp_path, allowing(member_folder_files=100))
    second.fruitless = 3
    second._folder()
    second.settings = allowing(member_folder_files=10)
    for number in range(10):
        (tmp_path / "run" / "hermes" / f"new{number}").touch()
    second.grew.touch()
    second.outgrown, tidy, seen = True, second._tidy, []

    def cut_off():
        seen.append(tidy())
        if len(seen) == 2:
            raise KeyboardInterrupt

    monkeypatch.setattr(second, "_tidy", cut_off)
    with pytest.raises(KeyboardInterrupt):
        second._folder()
    second = second_hermes.SecondHermes(second.member, second.settings)
    with pytest.raises(second_hermes.Held, match="too small for it"):
        second._folder()
    assert _large(tmp_path) == ["run"] and len(second.laid_aside()) == 1


def test_the_operator_takes_the_old_folder_back_in_the_middle_of_a_trial(tmp_path):
    """What is there is moved away: the old one comes back by itself, with its runs, and nothing is on trial."""
    second = _filled(tmp_path, allowing(member_folder_files=1000))
    second.runs.begin_anew("old")
    second.fruitless = 3
    second._folder()
    second.runs.begin_anew("new")
    for name in ("run", "runs.json", "run.limit.json"):
        os.rename(tmp_path / name, tmp_path / f"{name}-away")
    second = second_hermes.SecondHermes(second.member, second.settings)
    second._folder()
    assert _large(tmp_path) == ["run"] and second.runs.name("old") != "old" and second.runs.name("new") == "new"
    assert second.trial == "over" and not second.on_trial.exists() and second.laid_aside() == []


@pytest.mark.parametrize("on_trial", [True, False])
def test_the_operator_takes_a_folder_back(tmp_path, on_trial):
    """As the README says: with the gateway stopped, what lies there and what is there change places. In the middle of a
    trial, which would else go on with it, too."""
    second = _filled(tmp_path, allowing(member_folder_files=1000))
    second.runs.begin_anew("old")
    second.fruitless = 3
    second._folder()
    second.runs.begin_anew("new")
    if not on_trial:
        second._trial_passed()
    second.on_trial.unlink(missing_ok=True)
    entry, spare = Path(second.laid_aside()[0]["folder"]), tmp_path / "spare"
    for name in ("run", "runs.json", "run.limit.json"):
        os.rename(tmp_path / name, spare)
        os.rename(entry / name, tmp_path / name)
        os.rename(spare, entry / name)
    second = second_hermes.SecondHermes(second.member, second.settings)
    second._folder()
    assert _large(tmp_path) == ["run"] and second.runs.name("old") != "old" and second.runs.name("new") == "new"
    assert "new~" in (entry / "runs.json").read_text() and len(second.laid_aside()) == 1 and second.trial == ""


@pytest.mark.parametrize("code,works,from_outside", [
    (None, False, True), (-9, False, True), (-15, False, True), (-11, True, False), (1, True, False), (0, True, False),
    (75, True, True), (75, False, False)])
def test_which_exits_are_not_its_own(code, works, from_outside):
    """Hermes' own watchdog ends it with 75 where its event loop stands still: for want of a processor, or held up. That
    one was full when it ended changes nothing about it: something in its folder may be what fills it."""
    ended = SimpleNamespace(exit=code, full=False, watch=SimpleNamespace(works=works))
    assert second_hermes.Life.killed(ended) is from_outside
    ended.full = True
    assert second_hermes.Life.killed(ended) is from_outside


def test_what_it_did_while_it_was_silent_is_known_after_its_end():
    """Then nobody can look any more."""
    works, watch = [True], second_hermes.Watch(1, 30, work=lambda pid: SimpleNamespace(
        look=lambda: None, enough=lambda: works[0]))
    assert watch.works is False
    watch.not_heard(0)
    works[0] = None                                     # it is gone, and its keeper has not said so yet
    watch.not_heard(0)
    assert watch.works is True
    works[0] = False
    watch.not_heard(0)
    assert watch.works is False
    works[0] = True
    watch.not_heard(0)
    watch.heard()
    assert watch.works is False


@pytest.mark.parametrize("used,blamed", [(4.9, False), (5.0, True), (None, True)])
async def test_a_start_that_got_no_processor_says_nothing_about_its_folder(tmp_path, monkeypatch, used, blamed):
    """Another member profile can take it. One that computed for longer than a start takes was not kept from it."""
    second = second_hermes.SecondHermes(second_hermes.Member(name="m", folder=tmp_path, key="k"),
                                        Settings(member_start_seconds=5))
    life = Scripted()
    life.pid, life.started = os.getpid(), time.monotonic() - 51
    monkeypatch.setattr(second_hermes, "used_seconds", lambda _: used)
    monkeypatch.setattr(second_hermes, "wants_to_run", lambda _: True)

    async def ask(*args, **kwargs):
        raise second_hermes.NoAnswer("busy")

    life.ask = ask
    with pytest.raises(second_hermes.StartFailed, match="not up after 50 s") as failed:
        await second._until_up(life)
    assert failed.value.of_the_folder is blamed


@pytest.mark.parametrize("up", [False, True])
async def test_what_was_missing_for_a_moment_of_a_start_counts_after_it(tmp_path, monkeypatch, up):
    """The disk was full when it wrote, and has room again when somebody asks why it ended. Not once it was up."""
    second = second_hermes.SecondHermes(second_hermes.Member(name="m", folder=tmp_path, key="k"), Settings())
    left, life = [300, 100, 300, 300, 300], Scripted()
    monkeypatch.setattr(second_hermes, "_free", lambda _: ((left.pop(0) if len(left) > 1 else left[0]) * MIB, None, None))
    monkeypatch.setattr(second_hermes, "processes_left", lambda: 99)
    monkeypatch.setattr(second_hermes, "listens", lambda *_: True)
    life.pid, life.port, life.started, life.exit, life.why = os.getpid(), 1, time.monotonic(), 1, "it ended by itself"
    asked = []

    async def ask(*args, **kwargs):
        asked.append(1)
        if len(asked) < 4:
            raise second_hermes.NoAnswer("not yet")
        if up:
            return 200, {}
        raise second_hermes.Ended("it ended by itself")

    async def pause(seconds):
        pass

    life.ask, life.pause = ask, pause
    life.watch, life.limits, life.killed = SimpleNamespace(replaced=False), {}, lambda: False
    if up:
        await second._until_up(life)
    else:
        with pytest.raises(second_hermes.StartFailed):
            await second._until_up(life)
    assert ("nearly full: it has 100 MiB left" in second._elsewhere()) is not up


def test_the_fewest_processes_left_in_any_group_count(tmp_path):
    (tmp_path / "mine").write_text("1:name=x:/other\n0::/a/b\n")
    for place, most, now in (("a/b", "max", "9"), ("a", "400", "360"), (".", "500", "100")):
        (tmp_path / "groups" / place).mkdir(parents=True, exist_ok=True)
        (tmp_path / "groups" / place / "pids.max").write_text(f"{most}\n")
        (tmp_path / "groups" / place / "pids.current").write_text(f"{now}\n")
    left = second_hermes.processes_left
    assert left(str(tmp_path / "mine"), str(tmp_path / "groups")) == 40
    assert left(str(tmp_path / "mine"), str(tmp_path / "nowhere")) == float("inf") == left(str(tmp_path / "none"))


async def test_a_broker_that_can_open_nothing_more_starts_the_next_one_all_the_same(tmp_path, monkeypatch):
    """Whoever made that so: to look why one ended must not be what ends it all."""
    second = second_hermes.SecondHermes(second_hermes.Member(name="m", folder=tmp_path, key="k"), Settings())
    started = []
    monkeypatch.setattr(second, "start_now", lambda: started.append(1))
    second.port.take()

    def none_left(*args, **how):
        raise OSError(errno.EMFILE, "Too many open files")

    monkeypatch.setattr(second_hermes.socket, "socket", none_left)
    monkeypatch.setattr("builtins.open", none_left)
    second._after(SimpleNamespace(answered=0, asked=1, why="it ended", exit=1))
    assert started == [1]


@pytest.mark.parametrize("error,says", [(errno.EACCES, "looked through.*What helps"), (errno.EIO, "looked through"), (errno.EMFILE, "looked through"),
                                        (errno.ENAMETOOLONG, "")])
def test_a_folder_nobody_can_look_through_is_not_started_in(tmp_path, monkeypatch, error, says):
    """Its keeper would end it at once, over and over. One that was made too deep is laid aside, the others are held:
    a folder of root's in it, or another profile that closes it, is no reason to begin anew."""
    second, weigh, open_ = _filled(tmp_path, allowing(member_folder_files=1000)), keeper.weigh, []

    def closed(places, *args, **how):
        if not open_ and "set-aside" not in str(places[0]) and _large(tmp_path) == ["run"]:
            raise OSError(error, "no", "large")
        return weigh(places, *args, **how)

    monkeypatch.setattr(second_hermes, "weigh", closed)
    if not says:
        second._folder()
        assert _large(tmp_path) == ["set-aside/run"] and "looked through" in second.laid_aside()[0]["why"]
        return
    for _ in range(4):
        with pytest.raises(second_hermes.Held, match=says):
            second._folder()
    open_.append(True)
    second._folder()
    assert _large(tmp_path) == ["run"]


def test_a_place_on_another_disk_is_said_to_be_one(tmp_path, monkeypatch):
    """The operator put ``set-aside`` elsewhere with a link. A trial is not begun then, and the old folder goes on."""
    second, stat_ = _filled(tmp_path, allowing(member_folder_files=1000)), Path.stat
    (tmp_path / "set-aside").mkdir()
    monkeypatch.setattr(Path, "stat", lambda self, **how: SimpleNamespace(st_dev=-1, st_mode=stat_(
        self, **how).st_mode) if self.name == "set-aside" else stat_(self, **how))
    second.fruitless = 3
    second._folder()
    assert _large(tmp_path) == ["run"] and second.trial == ""
    second.settings, second.outgrown = allowing(member_folder_files=10), True
    with pytest.raises(second_hermes.Held, match="another disk"):
        second._folder()


def test_the_disk_has_something_in_reserve_for_the_gateway(tmp_path, monkeypatch):
    """Taken before a start, with room for one beside it; given back when the disk is full and nobody is left to take
    it. What a broker that ended left is used, but not half of one."""
    now, reserve = [236], second_hermes.Reserve(tmp_path, LEAST_FREE)
    monkeypatch.setattr(second_hermes, "_free", lambda _: (now[0] and now[0] * MIB, None, None))
    now[0] = 235
    assert "235 MiB left, and a start needs 118, and as many in reserve" in reserve.take("a") and not reserve.file.exists()
    now[0] = 236
    assert reserve.take("a") == "" and reserve.file.stat().st_blocks * 512 >= 118 * MIB
    now[0] = 117
    reserve.give_back()
    assert reserve.take("a") == "" and reserve.file.exists()
    assert reserve.take("b") == ""
    reserve.let_go("a")
    reserve.give_back()
    assert reserve.file.exists()                        # b may be on its way, or run
    reserve.let_go("b")
    now[0] = 118
    reserve.give_back()
    assert reserve.file.exists()
    now[0] = 117
    reserve.give_back()
    assert not reserve.file.exists() and "117 MiB left" in reserve.take("a")
    now[0] = None
    reserve.file.write_bytes(b"half")
    assert reserve.take("a") == "" and reserve.file.stat().st_size == 118 * MIB
    reserve.give_back(now=True)
    assert "ending" in reserve.take("a") and not list(tmp_path.iterdir())      # nobody would come to remove it


def test_half_a_reserve_of_an_earlier_broker_holds_nobody_up(tmp_path):
    """It takes the room that a start is refused for."""
    (tmp_path / "reserve.new").write_bytes(b"half")
    second_hermes.Reserve(tmp_path, LEAST_FREE)
    assert not list(tmp_path.iterdir())


def test_a_reserve_that_cannot_be_made_starts_nothing(tmp_path, monkeypatch):
    def full(*args):
        raise OSError(errno.ENOSPC, "No space left on device")

    monkeypatch.setattr(os, "posix_fallocate", full, raising=False)
    second = second_hermes.SecondHermes(second_hermes.Member(name="m", folder=tmp_path / "m", key="k"), Settings(),
                                        reserve=second_hermes.Reserve(tmp_path, LEAST_FREE))
    with pytest.raises(second_hermes.Held, match="No space left"):
        second._folder()
    assert [p.name for p in tmp_path.iterdir()] == ["m"]
    monkeypatch.undo()
    second._folder()
    assert (tmp_path / "reserve").exists()


def test_a_disk_that_does_not_say_how_large_it_is_is_not_full(tmp_path, monkeypatch):
    monkeypatch.setattr(os, "statvfs", lambda _: SimpleNamespace(f_blocks=0, f_bavail=0, f_frsize=4096, f_files=0,
                                                                 f_ffree=0, f_favail=0))
    assert keeper._free(str(tmp_path)) == (None, None, None) and keeper.nearly_full((None, None, None), LEAST_FREE) == ""


@pytest.mark.parametrize("fails", ["", "run", "runs.json"])
def test_a_turn_that_has_not_heard_yet_writes_nothing_for_the_next_folder(tmp_path, monkeypatch, fails):
    """It ends in the moment in which the runs were moved and the folder not yet; or neither could be."""
    second, replace = _filled(tmp_path), os.replace
    second.runs.handing_over("k", "s", {"input": "one"})
    second.outgrown, before = True, second.runs

    def meanwhile(source, target):
        if Path(source).name == "run":
            before.settled("k")
            with pytest.raises(OSError, match="laid aside"):
                before.handing_over("k2", "s", {"input": "two"})
        if Path(source).name == fails:
            raise OSError(errno.EIO, "Input/output error")
        replace(source, target)

    monkeypatch.setattr(os, "replace", meanwhile)
    if fails:
        with pytest.raises(OSError):
            second._folder()
        monkeypatch.undo()
        second.runs.begin_anew("late")
    second._folder()
    entry, = (tmp_path / "set-aside").iterdir()
    assert "late" not in (entry / "runs.json").read_text()
    assert second.runs.left() == {} and set(Runs(entry / "runs.json").left()) == {"k"}
    second.runs.handing_over("k3", "s", {"input": "three"})
    assert set(second.runs.left()) == {"k3"}


def test_what_the_operator_is_removing_gives_nothing_to_the_folder_in_use(tmp_path):
    """`rm -r` takes the folder first, say, and a start comes in between: its runs are about nothing that is left."""
    second = _filled(tmp_path)
    second.runs.handing_over("k", "s", {"input": "one"})
    second.outgrown = True
    second._folder()
    entry = Path(second.laid_aside()[0]["folder"])
    shutil.rmtree(entry / "run")
    second = second_hermes.SecondHermes(second.member, second.settings)
    second._folder()
    assert second.runs.left() == {} and (entry / "runs.json").exists() and second.laid_aside() == []


def test_a_folder_that_could_not_be_laid_aside_goes_on_with_its_runs(tmp_path, monkeypatch):
    """The operator raised the setting: it stays, and can be written about again."""
    second = _filled(tmp_path)
    second.runs.handing_over("k", "s", {"input": "one"})
    second.outgrown = True

    def fails(source, target):
        raise OSError(errno.EIO, "Input/output error")

    monkeypatch.setattr(os, "replace", fails)
    with pytest.raises(OSError):
        second._folder()
    monkeypatch.undo()
    second.settings = Settings(member_folder_files=1000)
    second._folder()
    second.runs.handing_over("k2", "s", {"input": "two"})
    assert _large(tmp_path) == ["run"] and set(second.runs.left()) == {"k", "k2"}


def test_the_old_folder_comes_back_with_its_own_runs(tmp_path, monkeypatch):
    """Whatever was written down in the meantime is not about it."""
    second = _filled(tmp_path, allowing(member_folder_files=1000))
    second.runs.begin_anew("old")
    second.fruitless = 3
    second._folder()
    second.fruitless, lay_aside = 4, second._lay_aside

    def then_a_late_one(*args):
        entry = lay_aside(*args)
        second.runs.begin_anew("late")
        return entry

    monkeypatch.setattr(second, "_lay_aside", then_a_late_one)
    second._folder()
    assert _large(tmp_path) == ["run"] and second.runs.name("old") != "old" and second.runs.name("late") == "late"


async def test_a_turn_whose_second_hermes_has_ended_is_not_written_down(tmp_path, monkeypatch):
    """It is told so; the next one would else be asked for an answer nobody waits for."""
    second = second_hermes.SecondHermes(second_hermes.Member(name="m", folder=tmp_path, key="k"), Settings())
    life, turns = SimpleNamespace(asked=0, ended=asyncio.Event(), why="it is gone"), Turns({"m": second})

    async def ready():
        return life

    async def settle(*args):
        life.ended.set()

    monkeypatch.setattr(second, "ready", ready)
    monkeypatch.setattr(turns, "settle", settle)
    answer = await turns.run(Turn(member="m", session="s", text="hello"))
    assert (answer.refused, answer.why) == ("ended", "it is gone") and second.runs.left() == {}


async def test_keys_beside_hermes_code_move_no_folder(tmp_path, monkeypatch):
    """That is for the operator to mend, and the conversations are where they were then."""
    second = _filled(tmp_path)
    second.outgrown = True
    monkeypatch.setattr(second_hermes, "foreign_keys", lambda _: "/code/.env")
    with pytest.raises(second_hermes.StartFailed, match="/code/.env"):
        await second._room()
    assert _large(tmp_path) == ["run"] and second.laid_aside() == []


def test_a_folder_is_not_used_without_what_was_written_down_about_it(tmp_path, monkeypatch):
    """The names of its conversations: with runs of its own beside it, those would never come back."""
    second = _filled(tmp_path, allowing(member_folder_files=1000))
    second.runs.begin_anew("old")
    second.fruitless = 3
    second._folder()
    second.fruitless, replace = 4, os.replace

    def fails(source, target):
        if Path(source).name == "runs.json" and "set-aside" in str(source):
            raise OSError(errno.EIO, "Input/output error")
        replace(source, target)

    monkeypatch.setattr(os, "replace", fails)
    for _ in range(3):
        with pytest.raises(second_hermes.Held, match="cannot be put back"):
            second._folder()
    second = second_hermes.SecondHermes(second.member, second.settings)
    monkeypatch.undo()
    second._folder()
    assert _large(tmp_path) == ["run"] and second.runs.name("old") != "old" and second.trial == ""


def test_a_trial_that_cannot_be_read_about_is_not_over(tmp_path, monkeypatch):
    """Else the new folder would be laid aside as if it were the old one."""
    second, read_ = _filled(tmp_path, allowing(member_folder_files=1000)), Path.read_text
    second.fruitless = 3
    second._folder()

    def fails(self, *args, **kwargs):
        if self.name == "run.on-trial":
            raise OSError(errno.EIO, "Input/output error")
        return read_(self, *args, **kwargs)

    monkeypatch.setattr(Path, "read_text", fails)
    with pytest.raises(OSError):
        second._folder()
    second = second_hermes.SecondHermes(second.member, second.settings)
    monkeypatch.undo()
    second._folder()
    assert second.trial == "new" and second.old == Path(second.laid_aside()[0]["folder"]) and second.on_trial.exists()


def test_an_old_folder_the_operator_took_away_ends_the_trial(tmp_path):
    """And what is there then is no longer on trial: it is laid aside or stays, like any other."""
    second = _filled(tmp_path, allowing(member_folder_files=1000))
    second.fruitless = 3
    second._folder()
    (tmp_path / "run" / "hermes" / "new").touch()
    shutil.rmtree(second.laid_aside()[0]["folder"])
    second.fruitless = 0
    second._folder()
    assert second.trial == "" and second.laid_aside() == [] and (tmp_path / "run" / "hermes" / "new").exists()
    assert not second.on_trial.exists()


def test_so_many_folders_are_laid_aside_as_the_operator_allows(tmp_path, monkeypatch):
    """Whatever is in them: one that is too deep to be weighed as well (it was held then, with the disk half empty). One
    that the operator removes makes room for the next."""
    second, weigh = _filled(tmp_path, allowing(2, member_folder_files=10)), keeper.weigh

    def too_deep(places, *args, **how):
        if "set-aside" in str(places[0]):
            raise OSError(errno.ENAMETOOLONG, "too deep")
        return weigh(places, *args, **how)

    monkeypatch.setattr(second_hermes, "weigh", too_deep)
    for _ in range(2):
        second.outgrown = True
        for number in range(10):
            (tmp_path / "run" / "hermes" / f"large{number}").touch()
        second._folder()
    assert _large(tmp_path) == ["set-aside/run"] * 2
    second.outgrown = True
    for number in range(10):
        (tmp_path / "run" / "hermes" / f"large{number}").touch()
    with pytest.raises(second_hermes.Held, match="2 lie in .*set-aside already, and member_new_folders is 2"):
        second._folder()
    shutil.rmtree(second.laid_aside()[0]["folder"])
    second._folder()
    assert _large(tmp_path) == ["set-aside/run"] * 2


@pytest.mark.parametrize("why", ["too large", "answers nobody"])
def test_no_conversation_begins_again_unless_the_operator_says_so(tmp_path, monkeypatch, why):
    """Neither where its folder grew too large nor where one after the other answered nobody, and the state says how the
    operator does it: with that done, it goes on in a new one by itself."""
    second = _filled(tmp_path, Settings(member_folder_files=10 if why == "too large" else 1000))
    second.outgrown, second.fruitless = why == "too large", 99 * (why != "too large")
    for _ in range(3):
        if why == "too large":
            with pytest.raises(second_hermes.Held, match="member_new_folders is 0") as held:
                second._folder()
            said = str(held.value)
            assert f"remove from {tmp_path / 'run'} what is not needed" in said
        else:
            second._folder()
            said = second._what_helps()
            assert "99 in a row answered nobody" in said and "with the gateway stopped" in said
        assert _large(tmp_path) == ["run"] and second.laid_aside() == [] and second.trial == ""
    assert f"make one in {tmp_path / 'set-aside'} and move into it what there is of runs.json and run.limit.json" in said
    assert said.split("run.limit.json")[1].startswith(f" in {tmp_path}, and then {tmp_path / 'run'}")
    second.runs.begin_anew("old")
    readme = (Path(__file__).parents[2] / "README.md").read_text(encoding="utf-8")
    by_hand = " ".join(re.search(r"`cd <member profile's folder> && ([^`]*)`", readme)[1].split())
    if why == "too large":                              # the broker looks again and again, also in the middle of it
        aside = [(tmp_path / name).rename(tmp_path / f"{name}.aside") for name in ("runs.json", "run.limit.json")]
        with pytest.raises(second_hermes.Held):
            second._folder()
        for file in aside:
            assert not file.with_suffix("").exists() and file.rename(file.with_suffix(""))
        assert by_hand.endswith("mv runs.json run.limit.json run set-aside/old/")
    assert subprocess.run(["sh", "-c", by_hand], cwd=tmp_path).returncode == 0
    second._folder()
    assert _large(tmp_path) == ["set-aside/run"] and (tmp_path / "run" / "hermes").is_dir()
    assert [said["folder"] for said in second.laid_aside()] == [str(tmp_path / "set-aside" / "old")]
    assert second.runs.name("old") == "old" and "old~" in (tmp_path / "set-aside" / "old" / "runs.json").read_text()
    second.runs.begin_anew("later")                     # a second time: what was laid aside first is not touched
    assert subprocess.run(["sh", "-c", by_hand], cwd=tmp_path, stderr=subprocess.DEVNULL).returncode != 0
    assert "later" not in (tmp_path / "set-aside" / "old" / "runs.json").read_text()
    assert (tmp_path / "run").is_dir() and (tmp_path / "runs.json").exists()


@pytest.mark.parametrize("trial,fruitless,says", [("", 2, False), ("", 3, True), ("over", 9, False), ("new", 9, False)])
def test_what_the_operator_is_told_where_nobody_gets_an_answer(tmp_path, trial, fruitless, says):
    """Not where a new folder was tried and did no better."""
    second = _filled(tmp_path)
    second.trial, second.fruitless = trial, fruitless
    assert bool(second._what_helps()) is says


def test_the_most_a_folder_may_hold(tmp_path, monkeypatch):
    now, beside = [(80 << 30, 8_000_000, 7)], []
    monkeypatch.setattr(second_hermes, "_free", lambda _: now[0])
    monkeypatch.setattr(second_hermes, "weigh", lambda *_, **how: beside.append(how["beside"]) or has)
    has, room = (0, 0), second_hermes.folder_room
    assert room(Settings(member_folder_mb=100), tmp_path, 1).may == (100 * MIB, 2_000_000)
    assert room(Settings(), tmp_path, 1).may == room(Settings(), tmp_path, 1).given == (20 << 30, 2_000_000)
    assert room(Settings(), tmp_path, 4).may == (5 << 30, 500_000) and beside[-2:] == [1, 4]        # weighed at a time
    assert room(Settings(member_folder_files=20_000), tmp_path, 1).may[1] == 20_000
    now[0] = 0, 0, 7
    assert room(Settings(), tmp_path, 1).may == (second_hermes.LEAST_FOLDER, second_hermes.LEAST_FILES)
    now[0] = 80 << 30, None, None                       # it does not count them
    assert room(Settings(), tmp_path, 1).may[1] == sys.maxsize


def test_what_others_take_makes_no_folder_too_large(tmp_path, monkeypatch):
    """It was given 60 GiB, has 59, and another program left 100 free: a quarter of all that is less than it has. It goes
    on, by a quarter of what is free at a time, up to what it was given; with a setting, that alone counts."""
    has, given = (59 << 30, 7), (60 << 30, 1000)
    monkeypatch.setattr(second_hermes, "weigh", lambda *_, **__: has)
    monkeypatch.setattr(second_hermes, "_free", lambda _: (100 << 30, None, None))
    room = second_hermes.folder_room(Settings(), tmp_path, 1, given)
    assert room.fits() and room.may[0] == room.given[0] == 60 << 30
    monkeypatch.setattr(second_hermes, "_free", lambda _: (2 << 30, None, None))
    room = second_hermes.folder_room(Settings(), tmp_path, 1, given)
    assert room.fits() and room.may[0] == (59 << 30) + (1 << 29) and room.given[0] == 60 << 30
    assert second_hermes.folder_room(Settings(), tmp_path, 1).fits()    # nobody knows what it was given
    assert not second_hermes.folder_room(Settings(member_folder_mb=1000), tmp_path, 1, given).fits()
    second = second_hermes.SecondHermes(second_hermes.Member(name="m", folder=tmp_path, key="k"), Settings())
    second.run.mkdir()
    second._might = given
    assert second._folder().may[0] < 60 << 30 and second._last_limit()[0] == 60 << 30      # and it is not forgotten
    has = (61 << 30, 7)
    assert not second_hermes.folder_room(Settings(), tmp_path, 1, given).fits()


@pytest.mark.parametrize("disk,processes,port,answered,asked,outside,blamed", [
    (300, 71, "", 0, 1, False, 1), (300, 71, "", 0, 1, True, 0), (300, 71, "", 0, 0, False, 0), (300, 71, "", 1, 1, False, 0),
    (100, 71, "", 0, 1, False, 0), (300, 70, "", 0, 1, False, 0), (300, 71, "another's", 0, 1, False, 0),
    (300, 71, "its own", 0, 1, False, 1)])
def test_whose_fault_an_end_is(tmp_path, monkeypatch, disk, processes, port, answered, asked, outside, blamed):
    """The folder's only where somebody had asked, nobody was answered, and nothing from outside had a part in it. One that
    hung was told to end just now, and still has its port."""
    second = second_hermes.SecondHermes(second_hermes.Member(name="m", folder=tmp_path, key="k"), Settings())
    monkeypatch.setattr(second_hermes, "_free", lambda _: (disk * MIB, None, None))
    monkeypatch.setattr(second_hermes, "processes_left", lambda: processes)
    monkeypatch.setattr(second, "start_now", lambda: None)
    with socket.create_server(("127.0.0.1", second.port.take())) if port else contextlib.nullcontext():
        second._after(SimpleNamespace(answered=answered, asked=asked, why="it ended", exit=None if port == "its own" else 1),
                      outside)
    assert second.fruitless == blamed and second.failures == 1 - answered


@pytest.mark.parametrize("missing,says", [("disk", "nearly full: it has 100 MiB left"), ("processes", "no more than 70"),
                                          ("port", "another process has its port"), ("ports", "no port left"), ("", "")])
async def test_a_start_that_fails_says_what_was_missing(tmp_path, monkeypatch, missing, says):
    """What lies outside of the folder is no reason for a new one, and the state names it."""
    second = second_hermes.SecondHermes(second_hermes.Member(name="m", folder=tmp_path, key="k"), allowing())
    monkeypatch.setattr(second_hermes, "_free", lambda _: ((100 if missing == "disk" else 300) * MIB, None, None))
    monkeypatch.setattr(second_hermes, "processes_left", lambda: 70 if missing == "processes" else 71)

    async def room():
        second._closed = True                           # once is enough
        return second_hermes.Space((0, 0), (1, 1), (1, 1), (None, None))

    async def begin(room):
        if missing == "port":
            thieves.append(socket.create_server(("127.0.0.1", second.port.number)))
        raise second_hermes.StartFailed("it ended by itself (exit 1)")

    def none_left():
        raise OSError(errno.EADDRINUSE, "Address already in use")

    thieves = []
    monkeypatch.setattr(second, "_room", room)
    if missing == "ports":
        monkeypatch.setattr(second.port, "take", none_left)
    else:
        monkeypatch.setattr(second, "_begin", begin)
    await second._starting()
    assert says in second.why and second.failures == 1 and second.fruitless == (not missing)
    for thief in thieves:
        thief.close()


# ── what it may reach, where Hermes is ────────────────────────────────────────────────────────────

def test_a_root_below_what_it_may_read_stays_open(tmp_path):
    code, root = tmp_path / "root" / "hermes-agent", tmp_path / "root"
    code.mkdir(parents=True)
    assert confine.left_open([str(code)], [str(root)]) == []            # Hermes' code in the root: the usual install
    assert confine.left_open([str(root)], [str(code)]) == [str(code)]
    assert confine.left_open([str(tmp_path / "ro")], [str(root)]) == []


def _confined_with(abi: int, folder: Path, port: int) -> dict:
    """What a process confined with that version of Landlock can do to ``folder``, which is not its own."""
    files = {name: folder / f"{name}-{abi}" for name in ("read", "change", "empty")}
    for path in files.values():
        path.write_text("the operator's")
    door, away = socket.socket(socket.AF_UNIX), os.getcwd()
    os.chdir(folder)                                    # the whole path may be too long for a socket
    door.bind(f"socket-{abi}")
    door.listen()
    out, into = os.pipe()
    shut, open_one = (socket.create_server(("127.0.0.1", 0)) for _ in range(2))
    other = shut.getsockname()[1]
    with socket.socket(type=socket.SOCK_DGRAM) as udp:
        udp.bind(("127.0.0.1", 0))
        free = udp.getsockname()[1]
    if not (child := os.fork()):
        done = {}

        def can(name, what):
            try:
                what()
                done[name] = True
            except OSError as exc:
                done[name] = False if isinstance(exc, PermissionError) else repr(exc)

        try:
            confine.landlock_abi = lambda: abi
            assert confine.landlock([*confine.SYSTEM_READS, sys.prefix, sys.base_prefix], [], port, (), [other]) == abi
            can("read", lambda: open(files["read"]).close())
            can("change", lambda: open(files["change"], "a").close())
            can("empty", lambda: os.truncate(files["empty"], 0))
            can("port", lambda: socket.socket().bind(("127.0.0.1", a_free_port())))
            can("end", lambda: os.kill(os.getppid(), 0))
            can("socket", lambda: socket.socket(socket.AF_UNIX).connect(f"socket-{abi}"))
            can("connect", lambda: socket.create_connection(("127.0.0.1", other)))
            can("connect elsewhere", lambda: socket.create_connection(open_one.getsockname()))
            can("its own port", lambda: socket.socket().bind(("127.0.0.1", port)))
            can("some port", lambda: socket.socket().bind(("127.0.0.1", 0)))
            can("UDP", lambda: socket.socket(type=socket.SOCK_DGRAM).bind(("127.0.0.1", free)))
            can("some port for UDP", lambda: socket.socket(type=socket.SOCK_DGRAM).bind(("127.0.0.1", 0)))
            can("ask by UDP", lambda: socket.socket(type=socket.SOCK_DGRAM).sendto(b"x", ("127.0.0.1", 53)))
            os.write(into, json.dumps(done).encode())
        finally:
            os._exit(0)
    os.close(into)
    os.waitpid(child, 0)
    os.chdir(away)
    for one in (door, shut, open_one):
        one.close()
    with os.fdopen(out) as said:
        return json.loads(said.read())


@pytest.mark.skipif(not confine.landlock_abi(), reason="no Landlock here")
@pytest.mark.parametrize("abi", range(1, 12))
def test_what_it_says_is_left_open_is_that_and_nothing_else(tmp_path, abi):
    """For every version the running kernel can stand in for: a setting that requires the limits goes by these words."""
    if abi > confine.landlock_abi():
        pytest.skip(f"this kernel has version {confine.landlock_abi()}")
    can = _confined_with(abi, tmp_path, a_free_port())
    says = " ".join(confine.missing(abi, True, True))
    assert can.pop("its own port") is True and can.pop("some port") is True and can.pop("connect elsewhere") is True
    assert can.pop("some port for UDP") is True and can.pop("ask by UDP") is True
    assert can == {"read": False, "change": False, "empty": "empty files" in says, "port": "free port" in says, "connect": "connections other" in says,
                   "end": "end processes" in says, "socket": "local sockets" in says, "UDP": "port for UDP" in says}
    assert second_hermes.confined({"open": confine.missing(abi, True, True)}) == (abi >= 10)
    assert (confine.ALL_PORTS in says) == (abi < 4)         # by their numbers, one after the other


@pytest.mark.parametrize("limits,confined", [({}, False), ({"landlock": 11}, False), ({"open": []}, True),
                                             ({"open": confine.missing(0, True, True)}, False),
                                             ({"open": confine.missing(99, False, True)}, False),
                                             ({"open": confine.missing(99, True, False)}, False),
                                             ({"open": confine.missing(99, True, True)}, True)])
def test_only_one_that_said_so_counts_as_confined(limits, confined):
    assert second_hermes.confined(limits) is confined and len(confine.missing(0, True, True)) == len(confine.SINCE)


def _in_a_child(what, meanwhile=lambda: None) -> list:
    """What ``what`` says in a process of its own, which can give up what this one needs."""
    out, into = os.pipe()
    if not (child := os.fork()):
        try:
            os.write(into, json.dumps(what()).encode())
        except BaseException as exc:
            os.write(into, json.dumps([repr(exc)]).encode())
        finally:
            os._exit(0)
    os.close(into)
    meanwhile()
    os.waitpid(child, 0)
    with os.fdopen(out) as said:
        return json.loads(said.read())


@pytest.mark.skipif(not confine.landlock_abi(), reason="no Landlock here")
def test_no_device_can_be_made_in_its_folder(tmp_path):
    """Not by root either: that is the first question (EACCES), who may make one at all the second (EPERM)."""
    def confined():
        confine.landlock([], [str(tmp_path)], 1)
        said = []
        for kind in (stat.S_IFCHR, stat.S_IFBLK, stat.S_IFIFO):
            try:
                os.mknod(tmp_path / f"{kind}", kind | 0o600, os.makedev(7, 0))
                said.append(0)
            except OSError as exc:
                said.append(exc.errno)
        return said

    assert _in_a_child(confined) == [errno.EACCES, errno.EACCES, 0]


@pytest.mark.skipif(not sys.platform.startswith("linux"), reason="Linux")
def test_files_move_between_folders_as_before(tmp_path):
    """A Landlock limit refuses that by itself, also one that is on signals only."""
    def moves():
        confine.signals_stay_below()
        (tmp_path / "a").mkdir()
        (tmp_path / "file").rename(tmp_path / "a" / "file")
        return [(tmp_path / "a" / "file").exists()]

    (tmp_path / "file").touch()
    if confine.landlock_abi() >= 6:
        assert _in_a_child(moves) == [True]


@pytest.mark.skipif(not sys.platform.startswith("linux"), reason="Linux")
def test_a_gateway_that_runs_as_root_hands_none_of_its_rights_on(tmp_path):
    """Nor does a program get them back that is started later. (Run as root to see a difference.)"""
    def gives_up():
        rights = "import re; print(*re.findall(r'Cap(?:Inh|Prm|Eff|Amb):.(\\w+)', open('/proc/self/status').read()))"
        done, own = confine.give_up_privileges(), Path("/proc/self/status").read_text()
        out = os.popen(f'"{sys.executable}" -c "{rights}"').read()
        try:
            os.mknod(tmp_path / "disk", stat.S_IFBLK | 0o600, os.makedev(7, 0))
        except PermissionError:
            out += "refused"
        return [done, [line.split()[1] for line in own.splitlines() if line[:6] in ("CapPrm", "CapEff")], out.split()]

    none = "0" * 16
    assert _in_a_child(gives_up) == [True, [none, none], [none] * 4 + ["refused"]]


@pytest.mark.skipif(not sys.platform.startswith("linux"), reason="Linux")
def test_rights_that_cannot_be_given_up_are_said_to_be_there(monkeypatch):
    """What counts is what the kernel says afterwards."""
    libc = SimpleNamespace(prctl=lambda *a: 0, capset=lambda *a: -1, capget=lambda *a: 0)
    monkeypatch.setattr(confine, "_libc", lambda: libc)
    assert confine.give_up_privileges() is False


CALLS = """
import ctypes, fcntl, json, os, resource, sys, time
sys.path.insert(0, {root!r})
from dsp.broker import confine
libc, other, me = ctypes.CDLL(None, use_errno=True), os.getppid(), os.getpid()
def can(what):
    try:
        return what() is not False
    except PermissionError:
        return False
def made(call, *args):
    number = getattr(libc, call)(*args)
    if number >= 0:
        {{"shmget": libc.shmctl, "msgget": libc.msgctl}}.get(call, lambda *_: libc.semctl(number, 0, 0))(number, 0, None)
    return number >= 0
door, some = libc.socket(2, 1, 0), (ctypes.c_uint32 * 1)(40001 | 40001 << 16)
clone, rings, room, watch = {{"x86_64": (56, 206, 285, 294)}}.get(os.uname().machine, (220, 0, 47, 26))
kept = {kept!r}
fd, folder = os.open(kept, os.O_RDONLY | os.O_CREAT, 0o600), os.open(os.path.dirname(kept), os.O_RDONLY)
def error(call, *args):
    ctypes.set_errno(0)
    return ctypes.get_errno() if getattr(libc, call)(*args) == -1 else 0
def closes(what):
    what()
    closed = os.stat(kept).st_mode & 0o777 != 0o600
    os.chmod(kept, 0o600)
    return closed
def gives():
    to = os.stat(kept).st_gid + 1
    return error("chown", kept.encode(), -1, to) != 0 or os.stat(kept).st_gid == to
def tries():
    core = resource.RLIMIT_CORE
    return {{
        "limits of another": can(lambda: resource.prlimit(other, core, resource.getrlimit(core))),
        "processors of another": can(lambda: os.sched_setaffinity(other, os.sched_getaffinity(other))),
        "priority of another": can(lambda: os.setpriority(os.PRIO_PROCESS, other, os.getpriority(os.PRIO_PROCESS, other))),
        "of all of the user": can(lambda: os.setpriority(os.PRIO_USER, 0, 19)) if len(sys.argv) > 1 else False,
        "policy of another": can(lambda: os.sched_setscheduler(other, os.SCHED_OTHER, os.sched_param(0))),
        "shared memory": made("shmget", 0, 4096, 0o1600), "semaphores": made("semget", 0, 1, 0o1600),
        "messages": made("msgget", 0, 0o1600),
        # 1: refused by this error, and by nothing the kernel itself has against it.
        "not to be read": error("prctl", 4, 0, 0, 0, 0) != 1, "own files": error("unshare", 0x400) != 1,
        "own files, closed": error("close_range", 1000, 1000, 2) != 1, "a ring": error("syscall", 425, 0, 0) != 1,
        "a thread with own files": error("syscall", clone, 0x10000, 0, 0, 0, 0) != 1,
        "own users": error("syscall", clone, 0x10000200, 0, 0, 0, 0) != 1, "clone3": error("syscall", 435, 0, 0) != 38,
        "closes a file": closes(lambda: os.chmod(kept, 0)), "closes an open one": closes(lambda: os.fchmod(fd, 0)),
        "closes it from a folder": closes(lambda: os.chmod(os.path.basename(kept), 0, dir_fd=folder)),
        "closes it by the new call": closes(lambda: libc.syscall(452, folder, os.path.basename(kept).encode(), 0, 0)),
        "gives a file away": gives(), "a lease": error("fcntl", fd, 1024, 0) != 1,
        "a lease on a folder": error("fcntl", folder, 1040, 0) != 1, "another ring": error("syscall", rings, 1, 0) != 1,
        "room without writing": error("syscall", room, fd, 0, 0, 0) != 95,
        "its own locks": error("fcntl", fd, 1) != 1 and can(lambda: fcntl.flock(fd, fcntl.LOCK_SH)),
        "room by another call": error("ioctl", fd, 0x4030582A, 0) != 1, "no list": error("removexattr", b"/", b"user.x") != 95,
        "a list of who may": error("setxattr", kept.encode(), b"user.x", b"", 0, 0) != 95,
        "watches on files": error("syscall", watch, 0) != 24, "the same by the old call": error("inotify_init") != 24,
        "TCP by another name": error("socket", 2, 1, 262) != 93, "the same for IPv6": error("socket", 10, 1, 262) != 93,
        "one more": error("socket", 2, 1, 256) != 93, "and as a family": error("socket", 43, 1, 0) != 97,
        "another family": error("socket", 44, 3, 0) != 97, "SCTP by its type": error("socket", 2, 5, 0) != 93,
        "any other type": error("socket", 2, 4, 0) != 93, "two of another family": error("socketpair", 2, 1, 0, some) != 97,
        "SMC made of it": error("setsockopt", door, 6, 31, b"none", 4) != 92,
        "the port it goes out by": error("setsockopt", door, 0, 51, some, 4) != 1,
        "its own sockets": not any(error("socket", *which) for which in (
            (1, 1, 0), (2, 1, 0), (2, 1 | 0x80000, 6), (2, 2, 17), (10, 1, 0), (10, 2, 0), (16, 3, 0))),
        "its own pair": error("socketpair", 1, 1, 0, (ctypes.c_int * 2)()) == 0,
        "its own options": error("setsockopt", door, 1, 2, some, 4) == 0 == error("setsockopt", door, 0, 24, some, 4),
        "its own reading": error("prctl", 3, 0, 0, 0, 0) != 1 and error("prctl", 4, 1, 0, 0, 0) != 1,
        "its own closing of files": error("close_range", 1000, 1000, 0) != 1,
        "its own limits": can(lambda: resource.setrlimit(core, resource.getrlimit(core))),
        "its own priority": can(lambda: os.nice(0) + 1), "its own processors": can(lambda: os.sched_setaffinity(0, os.sched_getaffinity(0)))}}
before = tries()
print(json.dumps([before, confine.refuse_calls(), tries(), os.system("true")]))
"""


@pytest.mark.skipif(not sys.platform.startswith("linux") or os.uname().machine not in ("x86_64", "aarch64"),
                    reason="no filter there, and it says so")
def test_calls_that_reach_other_processes_without_a_file_are_refused(tmp_path):
    """All of them go through before, with what is set already, but for those a container refuses too; after it none
    does, but for what concerns itself."""
    import subprocess

    said = subprocess.run([sys.executable, "-c", CALLS.format(root=str(second_hermes.HERE.parents[1]),
                                                              kept=str(tmp_path / "kept"))],
                          capture_output=True, text=True)
    before, filtered, after, works = json.loads(said.stdout or said.stderr)
    others = {name for name in after if not name.startswith("its own")}
    assert filtered and works == 0 and {name for name in before if before[name]} >= set(before) - {
        "TCP by another name", "the same for IPv6", "one more", "and as a family",      # where the kernel has them
        "of all of the user", "own files", "a ring", "own users", "clone3", "a list of who may", "closes it by the new call",
        "another ring", "another family"}
    assert {name for name in after if after[name]} == set(after) - others, after


@pytest.mark.skipif(confine.landlock_abi() < 4, reason="Landlock says nothing about ports before that")
@pytest.mark.parametrize("filtered", [True, False])
def test_no_port_of_its_choice_is_opened_by_any_kind_of_socket(tmp_path, filtered):
    """Landlock's rule is about TCP. MPTCP and SMC open the same ports, and answer who connects there with TCP: that takes
    the filter, and without it the state says so."""
    port, own = a_free_port(), a_free_port()

    def opens():
        assert confine.landlock([*confine.SYSTEM_READS, sys.prefix, sys.base_prefix], [], own)
        assert not filtered or confine.refuse_calls()
        found = []
        for family, protocol, number in ((2, 0, port), (2, 262, port), (10, 262, port), (2, 256, port), (2, 0, own)):
            try:
                with socket.socket(family, socket.SOCK_STREAM, protocol) as door:
                    door.bind(("::1" if family == 10 else "127.0.0.1", number))
                    found.append(protocol)
            except OSError:
                pass
        return found

    can = _in_a_child(opens)
    assert can[-1] == 0 and can.count(0) == 1 and (not filtered or can == [0])
    assert ("free port" in " ".join(confine.missing(4, filtered, True))) is not filtered


FILTER = pytest.mark.skipif(not sys.platform.startswith("linux") or os.uname().machine not in ("x86_64", "aarch64"),
                            reason="no filter there, and it says so")


class Message(ctypes.Structure):
    """As sendmsg takes one, and with the last field as sendmmsg takes several (struct mmsghdr)."""

    class Header(ctypes.Structure):
        _fields_ = [("to", ctypes.c_char_p), ("size", ctypes.c_uint32), ("parts", ctypes.c_void_p), ("count", ctypes.c_size_t),
                    ("control", ctypes.c_void_p), ("room", ctypes.c_size_t), ("flags", ctypes.c_uint32)]

    _fields_ = [("header", Header), ("sent", ctypes.c_uint32)]


def _by_a_message(call: str, flags: int, in_the_message: int, port: int) -> None:
    """One message to there from a socket that is not connected, by the system call itself."""
    libc, some = ctypes.CDLL(None, use_errno=True), socket.socket()
    to = struct.pack("=H", socket.AF_INET) + struct.pack("!H", port) + socket.inet_aton("127.0.0.1") + bytes(8)
    text = ctypes.create_string_buffer(b"in")
    part = (ctypes.c_size_t * 2)(ctypes.addressof(text), 2)
    one = Message(Message.Header(to, len(to), ctypes.addressof(part), 1, None, 0, in_the_message))
    done = {"sendto": lambda: libc.sendto(some.fileno(), text, 2, flags, to, len(to)),
            "sendmsg": lambda: libc.sendmsg(some.fileno(), ctypes.byref(one), flags),
            "sendmmsg": lambda: libc.sendmmsg(some.fileno(), ctypes.byref(one), 1, flags)}[call]()
    if done < 0:
        raise OSError(ctypes.get_errno(), call)


@FILTER
def test_no_connection_is_opened_by_a_message(tmp_path):
    """TCP Fast Open: a first message to somewhere opens the connection, and on many kernels before 7.2 Landlock does not
    look at that. So the filter has to, and is alone here: without it each of these is let in. What stands in the message itself opens
    none, which nothing refuses."""
    ways = [(call, 0x20000000, 0) for call in ("sendto", "sendmsg", "sendmmsg")]
    in_the_message = [(call, 0x4000, 0x20000000) for call in ("sendmsg", "sendmmsg")]      # 0x4000: no SIGPIPE
    if not int(Path("/proc/sys/net/ipv4/tcp_fastopen").read_text()) & 1:
        pytest.skip("this machine has it turned off")
    with socket.create_server(("127.0.0.1", 0)) as server:
        port = server.getsockname()[1]

        def tries(filtered):
            assert not filtered or confine.refuse_calls()
            said = []
            for way in ways + in_the_message:
                try:
                    _by_a_message(*way, port)
                    said.append(0)
                except OSError as exc:
                    said.append(exc.errno)
            with socket.socket() as some:                   # said beforehand: then the first message goes with it
                try:
                    some.setsockopt(socket.IPPROTO_TCP, 30, 1)
                    some.connect(("127.0.0.1", port))
                    some.send(b"in")
                    said.append(0)
                except OSError as exc:
                    said.append(exc.errno)
            socket.create_connection(("127.0.0.1", port)).close()
            return said

        def came():
            server.settimeout(0.5)
            count = 0
            with contextlib.suppress(TimeoutError):
                while True:
                    server.accept()[0].close()
                    count += 1
            return count

        no = errno.EPIPE
        assert _in_a_child(lambda: tries(False)) == [0, 0, 0, no, no, 0] and came() == 5
        assert _in_a_child(lambda: tries(True)) == [errno.EOPNOTSUPP] * 3 + [no, no, errno.ENOPROTOOPT] and came() == 1


def _with_a_keeper(what, ports) -> list:
    """What ``what`` says in a process that asks for its sockets, which are made here for as long as somebody could ask."""
    here, there = socket.socketpair()

    def confined():
        asked = confine.ask_for_sockets(ports)
        assert confine.refuse_calls()
        socket.send_fds(there, [b"x"], [asked])
        os.close(asked)
        return what()

    def makes():
        there.close()                                   # else nobody is told that the other one has ended
        for asked in socket.recv_fds(here, 1, 1)[1]:    # none: it could not ask, and says so
            confine.make_sockets(asked, ports)
            os.close(asked)

    with here, there:
        return _in_a_child(confined, makes)


ASKS = pytest.mark.skipif(not makes_sockets_elsewhere(), reason="a kernel before 6.3, and the state says so")


def _bound(**kind) -> socket.socket:
    some = socket.socket(**kind)
    some.bind(("127.0.0.1", 0))
    return some


def _listens(**kind) -> socket.socket:
    some = socket.socket(**kind)                        # nobody asked for a port, and it gets one
    some.listen()
    return some


def _asks(port: int) -> socket.socket:
    some = socket.socket(type=socket.SOCK_DGRAM)
    some.connect(("127.0.0.1", port))
    return some


@ASKS
@pytest.mark.parametrize("way", [_bound, _listens, lambda: _listens(family=socket.AF_INET6), lambda: _bound(type=socket.SOCK_DGRAM),
                                 lambda: _asks(53), None],
                         ids=["asks for any", "listens", "listens for IPv6", "UDP", "asks by UDP", "connects"])
def test_all_its_sockets_together_have_no_more_ports_than_its_share(way):
    """However it gets them and wherever it hides them: closed and mapped into memory, those that can be, which nobody
    counts. (Never without a share: that takes this machine all of its ports.)"""
    first, last = second_hermes.share_of_ports(0, 1, keeper.given_out())
    share = 2 * last - first, 2 * last - first + 7      # in the middle of all: others begin with the first

    def takes():
        libc = ctypes.CDLL(None, use_errno=True)
        libc.mmap.restype = ctypes.c_void_p
        libc.mmap.argtypes = [ctypes.c_void_p, ctypes.c_size_t, *[ctypes.c_int] * 3, ctypes.c_long]
        server, took, kept = socket.create_server(("127.0.0.1", 0)) if way is None else None, [], []
        for _ in range(32):
            with contextlib.suppress(OSError):
                some = way() if way else socket.create_connection(server.getsockname())
                took.append(some.getsockname()[1])
                if some.type == socket.SOCK_STREAM:
                    assert libc.mmap(None, 4096, 1, 1, some.fileno(), 0) not in (None, 2 ** 64 - 1)
                    some.close()
                else:
                    kept.append(some)
        return took

    took = _with_a_keeper(takes, share)
    assert took and len(took) == len(set(took)) <= 8 and set(took) <= set(range(share[0], share[1] + 1)), took
    _bound().close()                                    # and another program has all the others


@ASKS
def test_its_share_goes_on_to_what_is_accepted_and_cannot_be_said_anew():
    share = second_hermes.share_of_ports(1, 2, keeper.given_out())

    def says():
        door, own = _bound(), socket.IPPROTO_IP
        door.listen()
        out, some = socket.create_connection(door.getsockname()), door.accept()[0]
        said = [struct.unpack("=I", each.getsockopt(own, 51, 4))[0] for each in (door, out, some)]
        ctypes.CDLL(None).connect(some.fileno(), bytes(16), 16)          # to nobody (AF_UNSPEC): then it may listen
        door.close()
        some.listen()
        for each in (out, some):
            with pytest.raises(PermissionError):
                each.setsockopt(own, 51, struct.pack("=I", 0))
        return said

    assert _with_a_keeper(says, share) == [share[0] | share[1] << 16] * 3


@ASKS
def test_a_socket_from_the_keeper_is_as_one_of_its_own():
    """What it asked for, no more than it could have by itself (the keeper may be root and may make others), and the
    kernel's own answer where there is none to be had."""
    import resource

    def uses():
        said = []
        for kind in (socket.SOCK_STREAM, socket.SOCK_STREAM | socket.SOCK_NONBLOCK, socket.SOCK_DGRAM):
            for family in (socket.AF_INET, socket.AF_INET6):
                with socket.socket(family, kind) as some:
                    said.append([some.family == family, some.type == kind & 0xF, os.get_blocking(some.fileno()),
                                 os.get_inheritable(some.fileno())])
        with contextlib.suppress(OSError):
            socket.socket(socket.AF_INET, socket.SOCK_RAW, 1)
            said.append("raw")
        with socket.socket(socket.AF_UNIX) as some:
            some.bind(b"\0" + os.urandom(8))
            some.listen()
        socket.getaddrinfo("127.0.0.1", 80, type=socket.SOCK_STREAM)
        resource.setrlimit(resource.RLIMIT_NOFILE, (0, 0))
        try:
            socket.socket()
        except OSError as exc:
            said.append(exc.errno)
        return said

    def rights():
        confine.give_up_privileges()
        return uses()

    said = _with_a_keeper(rights, second_hermes.share_of_ports(0, 1, keeper.given_out()))
    assert said == [[True, True, blocks, False] for blocks in (True, True, False, False, True, True)] + [errno.EMFILE]


@pytest.mark.skipif(not sys.platform.startswith("linux"), reason="Linux")
@pytest.mark.parametrize("family,kind,made", [(2, 1, True), (10, 2 | os.O_NONBLOCK, True), (2, 3, False), (2, 5, False),
                                              (17, 3, False), (1, 1, False)])
def test_the_keeper_makes_none_of_a_kind_it_is_not_there_for(monkeypatch, family, kind, made):
    """A gateway that is root may listen to the whole network (SOCK_RAW, AF_PACKET), and so may its keeper. Whatever
    the kernel lets through to it."""
    import fcntl
    import select

    asked, there = [struct.pack("=QIIiIQ6Q", 7, 0, 0, 41, 0, 0, family, kind, 0, 0, 0, 0)], []

    def ioctl(file, what, data):
        if what == confine._RECEIVE:
            if len(looks) == 2:
                raise OSError(errno.ENOENT, "nobody asks")
            data[:] = asked.pop()
        else:
            there.append((what, data))

    monkeypatch.setattr(fcntl, "ioctl", ioctl)
    looks = [select.POLLHUP, select.POLLIN, select.POLLERR]         # an error comes first, and is not the end
    monkeypatch.setattr(select, "poll", lambda: SimpleNamespace(register=lambda *_: None, poll=lambda: [(5, looks.pop())]))
    monkeypatch.setattr(socket, "socket", lambda *which: there.append(which) or contextlib.nullcontext(
        SimpleNamespace(setsockopt=lambda *_: None, fileno=lambda: 9)))
    confine.make_sockets(5, (1, 2))
    if made:
        assert there == [(family, kind, 0), (confine._HAND_OVER, struct.pack("=QIIII", 7, 2, 9, 0, 0))]
    else:
        assert there == [(confine._ANSWER, struct.pack("=QqiI", 7, 0, -errno.EPERM, 0))]


@pytest.mark.parametrize("ports,fails,opened", [([1, 2], "", ""), ([1, 2], "seccomp", "seccomp"), (None, "", "does not say")])
def test_the_state_says_where_it_makes_its_sockets_itself(ports, fails, opened):
    def ask_for_sockets(asked):
        if fails:
            raise OSError(errno.EBUSY, fails)
        return 77

    done = {}
    here = SimpleNamespace(ask_for_sockets=ask_for_sockets, ALL_PORTS=confine.ALL_PORTS)
    files, says = inside._share(here, {"ports": ports}, done)
    assert files == ([] if opened else [77]) and len(says) == bool(opened) and ("ports" in done) == (not opened)
    assert not opened or says[0].startswith(confine.ALL_PORTS) and opened in says[0]


@pytest.mark.parametrize("fails,asked,landlock,opened", [
    (0, [[7, 8], []], 11, []), (1, [[7, 8], []], 11, ["take up the connections other member profiles need (no memory)"]),
    (2, [[7, 8], []], 0, []), (0, [[], []], 11, []), (1, [[], []], 0, [])])
def test_the_other_limits_hold_where_there_is_no_memory_for_the_rules_about_connections(fails, asked, landlock, opened):
    """Those take five megabytes of the kernel's. And the state says what is open for it."""
    tried, done = [], {}

    def closes(reads, writes, port, for_sockets, shut):
        tried.append(list(shut))
        if len(tried) <= fails:
            raise OSError("no memory")
        return 11

    here = SimpleNamespace(landlock=closes, OTHERS_CONNECTIONS=confine.OTHERS_CONNECTIONS)
    said = inside._close(here, {"reads": [], "writes": [], "port": 1, "shut": asked[0]}, done)
    assert said == opened and done["landlock"] == landlock and tried == [asked[0], []][:min(fails + 1, 1 + bool(asked[0]))]


def test_etc_as_a_whole_is_not_given():
    assert "/etc" not in confine.SYSTEM_READS and "/run" not in confine.SYSTEM_READS
    assert not [p for p in confine.SYSTEM_WRITES if not p.startswith("/dev/")]


def test_hermes_code_is_found_and_the_root_is_not_on_the_path(tmp_path, monkeypatch):
    root, code = tmp_path / "root", tmp_path / "code"
    (code / "hermes_cli").mkdir(parents=True)
    (code / "hermes_cli" / "__init__.py").write_text("")
    (root / "plugins" / "x").mkdir(parents=True)
    monkeypatch.syspath_prepend(str(root / "plugins" / "x"))
    monkeypatch.syspath_prepend(str(code))
    monkeypatch.delitem(__import__("sys").modules, "hermes_cli", raising=False)
    monkeypatch.syspath_prepend(str(root))
    found = launch.hermes_code(root)
    assert found[0] == str(code) and str(root / "plugins" / "x") not in found and str(root) not in found


def test_folders_are_named_from_where_the_gateway_is(tmp_path, monkeypatch):
    """The broker works in a folder of its own."""
    monkeypatch.chdir(tmp_path)
    broker = launch.Broker(port=0, folder=Path("b"), settings={},
                           members=[second_hermes.Member(name="m", folder=Path("b/m"), key="k")])
    assert broker._orders["status_file"] == str(tmp_path / "b" / "broker.json")
    assert broker._orders["members"][0]["folder"] == str(tmp_path / "b" / "m")
    monkeypatch.syspath_prepend("b")
    (tmp_path / "b").mkdir()
    assert str(tmp_path / "b") in launch.hermes_code(tmp_path / "root")


def test_a_run_that_cannot_be_written_down_is_not_begun(tmp_path, monkeypatch):
    runs = Runs(tmp_path / "runs.json")
    runs.handing_over("k1", "s", {"input": "one"})

    def full(*args, **kwargs):
        raise OSError(28, "No space left on device")

    monkeypatch.setattr("dsp.broker.runs.json.dump", full)
    with pytest.raises(OSError):
        runs.handing_over("k2", "s", {"input": "two"})
    monkeypatch.undo()
    assert set(runs.left()) == {"k1"} == set(Runs(tmp_path / "runs.json").left())
    assert [p.name for p in tmp_path.iterdir()] == ["runs.json"]


def test_a_trial_that_was_cut_off_while_the_new_folder_was_kept(tmp_path, monkeypatch):
    """The old one is where it was, with its runs: where it comes back after all, they do too."""
    member = second_hermes.Member(name="m", folder=tmp_path, key="k")
    second = second_hermes.SecondHermes(member, allowing())
    second._folder()
    (tmp_path / "run" / "hermes" / "good").touch()
    second.runs.begin_anew("s1")
    second.fruitless = 3
    second._folder()
    entry, = (tmp_path / "set-aside").iterdir()

    def cut_off(*args, **kwargs):
        raise KeyboardInterrupt

    monkeypatch.setattr(Path, "unlink", cut_off)
    with pytest.raises(KeyboardInterrupt):
        second._trial_passed()
    monkeypatch.undo()
    second = second_hermes.SecondHermes(member, Settings())
    assert second.trial == "new" and "s1~" in (entry / "runs.json").read_text() and second.runs.name("s1") == "s1"
    second._trial_passed()
    assert second_hermes.SecondHermes(member, Settings()).trial == ""
    assert (entry / "run" / "hermes" / "good").exists() and "comes_back" not in second.laid_aside()[0]


@pytest.mark.skipif(not os.path.isdir("/proc/self/task"), reason="Linux")
def test_the_folder_is_free_when_the_last_process_in_it_is_gone(tmp_path):
    """The lock is the second Hermes' own as well: it outlives a killed keeper as long as that one does."""
    import fcntl
    import signal
    import subprocess
    import sys
    import time

    orders = {"argv": [sys.executable, "-c", "import time; time.sleep(60)"], "env": {}, "cwd": str(tmp_path),
              "log": str(tmp_path / "log"), "lock": str(tmp_path / "lock"), "lock_seconds": 1, "end_seconds": 1,
              "inside_env": "INSIDE", "inside": {}, "short_name": "dsp-test-", "short_places": [str(tmp_path)],
              "log_bytes": 1000, "places": [str(tmp_path)], "way": [str(tmp_path)], "folder_bytes": 1 << 30, "folder_entries": 1000,
              "processes": 100, "open_files": 256, "folder_has": [0, 0], "disk_free": [0, 0]}
    watcher = subprocess.Popen([sys.executable, "-P", str(second_hermes.HERE / "keeper.py")], stdin=subprocess.PIPE,
                              stdout=subprocess.PIPE, text=True)
    watcher.stdin.write(json.dumps(orders) + "\n")
    watcher.stdin.flush()
    child = json.loads(watcher.stdout.readline())["pid"]
    watcher.kill()
    watcher.wait()
    with open(tmp_path / "lock") as lock:
        with pytest.raises(BlockingIOError):
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        os.kill(child, signal.SIGKILL)
        for _ in range(100):
            try:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
                break
            except BlockingIOError:
                time.sleep(0.05)
        else:
            pytest.fail("the lock outlived the last process")


def test_one_question_without_an_answer_is_no_silence():
    """A busy machine misses one; what counts is that nothing was answered for as long as one that hangs has."""
    now = [0.0]
    watch = second_hermes.Watch(1, 5, clock=lambda: now[0], work=lambda _pid: SimpleNamespace(look=lambda: None, enough=lambda: True))
    assert not watch.silent()
    watch.not_heard(0)
    now[0] = 4.9
    assert not watch.silent()
    now[0] = 5
    assert watch.silent()
    watch.heard()
    assert not watch.silent()
