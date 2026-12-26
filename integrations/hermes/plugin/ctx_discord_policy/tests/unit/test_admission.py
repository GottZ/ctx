"""Who gets in once the last role is off Hermes' list is asked of Hermes (``dsp.managed.admission``); what the plugin does
with the answer, and without one. That Hermes answers right is the contract suite's (``test_withdraw_never_opens.py``)."""

from __future__ import annotations

import json
import os
import shutil
import sys
import threading
import time
from datetime import datetime, timezone
from pathlib import Path
from types import ModuleType, SimpleNamespace

import pytest
from unit.test_manage import BOT, GUILD, OP, ROLE, activate, guild, roles, world  # noqa: F401  (fixture)

from dsp import cli, hermes_api, manage
from dsp.managed import admission, checker, ledger, running, withdraw, workspace
from dsp.managed.admission import Answer
from dsp.managed.apply import Refused, configuration_lock
from dsp.managed.liveness import GatewayStart, gateway_start, in_force

NO_ANSWER = Answer(unknown="its process ended with status 1")


@pytest.fixture
def let_in(world):  # noqa: F811
    activate(world)
    world.restart()
    manage.finish(BOT, GUILD, by=OP, root=world.root)
    assert ROLE in roles(world)
    world.pid = os.getpid()
    told: list[str] = []
    withdraw.set_messenger(world.root, told.append)
    world.told = told
    yield world
    withdraw.set_messenger(world.root, None)


@pytest.mark.parametrize("answer", [NO_ANSWER, Answer(hermes_api.OPEN_TO_ALL, hermes_api.OPEN_TO_ALL)])
def test_no_role_is_taken_out_where_everybody_would_get_in_or_hermes_gives_no_answer(let_in, monkeypatch, answer):
    monkeypatch.setattr(admission, "ask", lambda root, doc: answer)
    with pytest.raises(Refused) as refused:
        manage.pause(BOT, GUILD, by=OP, root=let_in.root)
    assert "everyone in" in str(refused.value) and "discord.allow_from" in str(refused.value), str(refused.value)
    (let_in.home("members") / "config.yaml").unlink()
    withdraw._check(let_in.root)
    assert ROLE in roles(let_in) and GUILD in ledger.let_in(ledger.load(hermes_api.plugin_data_dir(let_in.root)))
    lines = cli._withdrawal_lines(let_in.root)
    assert any(f"server {GUILD}: NOT taken out" in line and "everyone in" in line for line in lines), lines
    assert len(let_in.told) == 1 and "not taken out" in let_in.told[0] and "everyone in" in let_in.told[0], let_in.told


def test_members_whom_hermes_lets_in_all_the_same_are_not_called_taken_out(let_in, monkeypatch):
    """Everybody was in before: taking the role out lets nobody in anew, and nobody out."""
    monkeypatch.setattr(admission, "ask", lambda root, doc: Answer(everyone="'*'"))
    (let_in.home("members") / "config.yaml").unlink()
    withdraw._check(let_in.root)
    assert ROLE not in roles(let_in)
    assert len(let_in.told) == 1 and "lets everyone in all the same, by '*'" in let_in.told[0], let_in.told
    assert GUILD not in ledger.withdrawn(ledger.load(hermes_api.plugin_data_dir(let_in.root)))


def test_uninstall_names_everybody_where_hermes_gives_no_answer(let_in, monkeypatch):
    monkeypatch.setattr(admission, "ask", lambda root, doc: NO_ANSWER)
    problems = manage.uninstall(BOT, by=OP, root=let_in.root, dry_run=True).problems
    assert any("perhaps everyone" in p and "status 1" in p for p in problems), problems


def test_a_role_beside_the_members_is_let_in_without_asking(let_in, monkeypatch):
    """Only taking a role out can open the bot."""
    monkeypatch.setattr(admission, "ask", lambda root, doc: pytest.fail("asked"))
    manage.reconcile(BOT, root=let_in.root)
    assert ROLE in roles(let_in)


@pytest.fixture
def asked(world, monkeypatch):  # noqa: F811
    """``admission.ask`` with Hermes there, its process counted instead of started: the questions, and what is known of the
    gateway that runs (``world.start``, ``world.has``: by its own record)."""
    world.env_now, world.answer, world.has = {"DISCORD_ALLOWED_USERS": "1"}, Answer(), None
    world.start = GatewayStart(None, None, ())

    def answers(root, question) -> Answer:
        asked.append(question)
        return world.answer() if callable(world.answer) else world.answer

    def views(home, pid, held, settled, names, given) -> list:
        asked.has, asked.given = held, given
        return [hermes_api.View(dict(world.env_now), {}, None)]

    asked = type("Asked", (list,), {})()
    monkeypatch.setattr(hermes_api, "hermes_available", lambda: True)
    monkeypatch.setattr(hermes_api, "config_as_written", lambda home, doc: repr(doc).encode())
    monkeypatch.setattr(hermes_api, "views", views)
    monkeypatch.setattr(running, "known", lambda root, start, names: world.has or (running.Known() if start.pid is None else None))
    monkeypatch.setattr(admission, "_answers", answers)
    monkeypatch.setattr("dsp.managed.liveness.gateway_start", lambda root: world.start)
    monkeypatch.setattr(admission, "_LAST", {})
    return asked


def test_the_same_question_is_asked_once(world, asked):  # noqa: F811
    """The timer comes back every 30 seconds while a server cannot be taken out."""
    for _ in range(3):
        assert admission.ask(world.root, {"a": 1}) == world.answer
    assert len(asked) == 1
    admission.ask(world.root, {"a": 2})
    world.env_now["DISCORD_ALLOWED_USERS"] = "2"
    admission.ask(world.root, {"a": 2})
    (world.root / "gateway.json").write_text("{}", encoding="utf-8")
    admission.ask(world.root, {"a": 2})
    assert len(asked) == 4


def test_a_question_without_an_answer_is_asked_again_after_a_pause(world, asked, monkeypatch):  # noqa: F811
    clock = [100.0]
    monkeypatch.setattr(admission.time, "monotonic", lambda: clock.__setitem__(0, clock[0] + 10) or clock[0])
    world.answer = NO_ANSWER
    assert admission.ask(world.root, {}) == admission.ask(world.root, {}) == NO_ANSWER and len(asked) == 1
    clock[0] += 60
    world.answer = Answer()
    assert admission.ask(world.root, {}).unknown is None and len(asked) == 2


def test_a_question_that_cannot_be_put_has_no_answer(world, asked, monkeypatch):  # noqa: F811
    def unreadable(*_):
        raise hermes_api.HermesUnavailable("the environment of the gateway cannot be read")
    monkeypatch.setattr(hermes_api, "views", unreadable)
    answer = admission.ask(world.root, {})
    assert "cannot be read" in answer.unknown and "everyone in" in answer.opens and not asked


@pytest.mark.parametrize("name", [".env", "config.yaml"])
def test_from_outside_what_the_running_gateway_started_with_is_not_guessed(world, asked, name):  # noqa: F811
    """What ``.env`` or config.yaml's top level said then still counts in the gateway that started with it. Whoever is left on
    the list by the files of now may not be on that gateway's."""
    (world.root / ".env").touch()
    started = max((world.root / file).stat().st_mtime for file in (".env", "config.yaml")) + 5
    world.start = GatewayStart(os.getpid() + 1, started, ())
    assert admission.ask(world.root, {"b": 1}).unknown is None              # older than the gateway, which goes by them
    os.utime(world.root / name, (started + 60, started + 60))
    assert "restart the gateway" in admission.ask(world.root, {"b": 1}).unknown
    world.has = running.Known(("what it wrote down",))
    assert admission.ask(world.root, {"b": 1}).unknown is None and asked.has == ("what it wrote down",)


@pytest.fixture
def changed_at(monkeypatch):
    """When the system says a file came to be what it is, which no test can set: the time by its name, else long ago."""
    times: dict[str, float] = {}
    stat, lstat = Path.stat, Path.lstat

    def told(path, info):
        names = ("st_mtime", "st_mtime_ns", "st_ino", "st_size", "st_mode")
        return SimpleNamespace(**{n: getattr(info, n) for n in names}, st_ctime_ns=int(times.get(path.name, 0.0) * 1e9))
    monkeypatch.setattr(Path, "stat", lambda self, **kw: told(self, stat(self, **kw)))
    monkeypatch.setattr(Path, "lstat", lambda self: told(self, lstat(self)))
    return times


def test_a_link_that_leads_elsewhere_now_counts_as_changed(world, changed_at):  # noqa: F811
    """``.env`` kept outside the home: the file it leads to can be an old one."""
    now = time.time()
    for name in ("old", "config.yaml"):
        (world.root / name).touch()
        os.utime(world.root / name, (now - 60, now - 60))
    (world.root / ".env").symlink_to(world.root / "old")
    assert hermes_api.environment_written_since(world.root, now)
    os.utime(world.root / ".env", (now - 60, now - 60), follow_symlinks=False)
    assert not hermes_api.environment_written_since(world.root, now)


@pytest.mark.parametrize("name", ["gateway.json", "config.yaml", ".env", "the profile's config.yaml"])
def test_a_file_that_cannot_be_read_is_not_taken_for_an_empty_one(world, asked, monkeypatch, tmp_path, name):  # noqa: F811
    """The gateway may read it, as another user. Up to 4.2.15 only ``gateway.json`` said so."""
    managed = tmp_path / "managed"
    managed.mkdir()
    monkeypatch.setattr(hermes_api, "_managed_folder", lambda: managed)
    path = hermes_api.config_path(world.root) if "profile" in name else (world.root if name == "gateway.json" else managed) / name
    path.unlink(missing_ok=True)
    assert admission.ask(world.root, {}) == world.answer
    path.mkdir()                                                            # there, and no file to read, for root as well
    answer = admission.ask(world.root, {"a": 1})
    assert answer.unknown and len(asked) == 1, answer
    assert "profile" in name or f"{path} cannot be read" in answer.unknown, answer


@pytest.mark.parametrize("name", [".env", "config.yaml"])
def test_a_file_put_in_place_with_an_old_time_counts_as_changed(world, changed_at, name):  # noqa: F811
    """A backup put back, or a copy that keeps its time."""
    now = time.time()
    for file in (".env", "config.yaml"):
        (world.root / file).touch()
        os.utime(world.root / file, (now - 60, now - 60))
    assert not hermes_api.environment_written_since(world.root, now)
    before = hermes_api.dotenv_looks(world.root)
    changed_at[name] = now
    assert hermes_api.environment_written_since(world.root, now)
    assert (hermes_api.dotenv_looks(world.root) != before) is (name == ".env")


def test_a_link_on_the_way_to_a_file_counts_as_the_file_does(world, changed_at, tmp_path):  # noqa: F811
    """A folder of settings that is switched by a link, as a deployment does; the file it leads to now can be an old one, or
    gone."""
    now = time.time()
    store = tmp_path / "store"
    for folder in ("one", "two"):
        (store / folder).mkdir(parents=True)
        (store / folder / ".env").touch()
    (store / "current").symlink_to("one")
    (world.root / ".env").symlink_to(store / "current" / ".env")
    old = [world.root / "config.yaml", *store.rglob("*"), store, world.root / ".env"]
    old[0].touch()

    def all_old() -> bool:
        for path in old:
            os.utime(path, (now - 60, now - 60), follow_symlinks=False)
        return not hermes_api.environment_written_since(world.root, now)
    assert all_old()
    (store / "current").unlink()
    (store / "current").symlink_to("two")
    assert hermes_api.environment_written_since(world.root, now) and all_old()
    (store / "two" / ".env").unlink()
    old.remove(store / "two" / ".env")
    assert hermes_api.environment_written_since(world.root, now) and all_old()


def test_from_outside_a_dotenv_taken_away_since_the_gateway_started_is_not_guessed(world, asked):  # noqa: F811
    started = (world.root / "config.yaml").stat().st_mtime + 5
    world.start = GatewayStart(os.getpid() + 1, started, ())
    os.utime(world.root, (started - 60, started - 60))                       # no .env, and none taken away since
    assert admission.ask(world.root, {"b": 1}).unknown is None
    os.utime(world.root, (started + 60, started + 60))
    assert "restart the gateway" in admission.ask(world.root, {"b": 1}).unknown


# ── the configuration lock ───────────────────────────────────────────────────────────────────────────

def _lock_is_free(root) -> bool:
    """For another writer, as ``/policy`` beside the timer."""
    free: list = []

    def take() -> None:
        with configuration_lock(root):
            free.append(True)
    thread = threading.Thread(target=take, daemon=True)
    thread.start()
    thread.join(2)
    return bool(free)


@pytest.mark.parametrize("who", ["the timer", "an operator", "uninstall"])
def test_no_other_writer_waits_while_hermes_is_asked(let_in, asked, monkeypatch, who):
    """A question takes seconds, and minutes where Hermes hangs; others give up on the lock after ten seconds."""
    seen: list = []

    def answers() -> Answer:
        seen.append((_lock_is_free(let_in.root), ledger.withdrawn(ledger.load(hermes_api.plugin_data_dir(let_in.root)))))
        return Answer()
    let_in.answer = answers
    if who == "the timer":
        (let_in.home("members") / "config.yaml").unlink()
        withdraw.run(let_in.root)
    elif who == "an operator":
        manage.pause(BOT, GUILD, by=OP, root=let_in.root)
    else:
        manage.uninstall(BOT, by=OP, root=let_in.root, force=True)
    assert seen and all(free for free, _withdrawn in seen), seen
    assert all(not withdrawn for _free, withdrawn in seen)                   # nothing is recorded before there is an answer
    assert ROLE not in roles(let_in)


def test_a_run_tells_what_it_wrote_before_hermes_was_asked(let_in, monkeypatch):
    """The member profiles are written before anything is decided; the round after the question finds them as they should be."""
    def ask(root, after) -> Answer:
        if not admission._ROUND.get().answers:
            raise admission.Unasked(root, after)
        return Answer()
    monkeypatch.setattr(admission, "ask", ask)
    monkeypatch.setattr(admission, "_asked", lambda root, after: (Answer(), "its digest"))
    doc = let_in.read("members")
    del doc["platform_toolsets"]
    let_in.write("members", doc)
    report = manage.pause(BOT, GUILD, by=OP, root=let_in.root)
    assert report.written == ["members", "default"], report
    assert [c.profile for c in report.changes].count("members") == 1, report.changes


def test_a_run_tells_of_the_working_directory_it_made_before_hermes_was_asked(let_in, monkeypatch):
    """Also where the profile's file needed no change. Red on 4.2.15."""
    def ask(root, after) -> Answer:
        if not admission._ROUND.get().answers:
            raise admission.Unasked(root, after)
        return Answer()
    monkeypatch.setattr(admission, "ask", ask)
    monkeypatch.setattr(admission, "_asked", lambda root, after: (Answer(), "its digest"))
    folder = Path(workspace.path(let_in.home("members")))
    shutil.rmtree(folder)
    report = manage.pause(BOT, GUILD, by=OP, root=let_in.root)
    assert folder.is_dir() and report.written == ["default"], report
    assert [(c.key, c.kind) for c in report.changes if c.profile == "members"] == [("workspace", "mkdir")], report.changes


def test_an_uninstall_refused_late_does_not_say_that_nothing_was_written(let_in, monkeypatch):
    """The question before the last write is another than the one before the first."""
    def ask(root, after) -> Answer:
        current = admission._ROUND.get()
        if current.done is None and guild(let_in)["state"] == "unbound":
            raise admission.Unasked(root, after)
        return Answer() if current.done is None else NO_ANSWER
    monkeypatch.setattr(admission, "ask", ask)
    monkeypatch.setattr(admission, "_asked", lambda root, after: (NO_ANSWER, "its digest"))
    _someone_writes(let_in, "default", allowed_roles=[ROLE], unauthorized_dm_behavior="ignore")    # nobody else gets in
    with pytest.raises(Refused) as refused:
        manage.uninstall(BOT, by=OP, root=let_in.root)
    assert "nothing was written" not in str(refused.value) and "out of the plugin's policy by now" in str(refused.value)


def test_a_hanging_process_holds_nobody_up(let_in, asked, monkeypatch):
    """As long as it may take, and then the role stays."""
    hung = threading.Event()
    let_in.answer = lambda: (hung.wait(20), NO_ANSWER)[1]
    (let_in.home("members") / "config.yaml").unlink()
    timer = threading.Thread(target=withdraw._check, args=(let_in.root,), daemon=True)
    timer.start()
    until = time.monotonic() + 10
    while not asked and time.monotonic() < until:
        time.sleep(0.01)
    assert asked and _lock_is_free(let_in.root) and timer.is_alive()
    hung.set()
    timer.join(10)
    assert ROLE in roles(let_in) and "not taken out" in let_in.told[0], let_in.told


def _someone_writes(world, profile, **discord) -> None:  # noqa: F811
    doc = world.read(profile)
    world.write(profile, {**doc, "discord": {**doc["discord"], **discord}})


def test_an_answer_counts_for_the_very_question_only(let_in, asked):
    """Someone writes config.yaml while Hermes is asked: by the new file everybody gets in."""
    def answers() -> Answer:
        if len(asked) == 1:
            _someone_writes(let_in, "default", allow_all_users=True)
            return Answer()
        return Answer(hermes_api.OPEN_TO_ALL, hermes_api.OPEN_TO_ALL)
    let_in.answer = answers
    with pytest.raises(Refused, match="everyone in"):
        manage.pause(BOT, GUILD, by=OP, root=let_in.root)
    assert ROLE in roles(let_in) and len(asked) == 2


def test_a_file_that_never_rests_is_no_answer(let_in, asked):
    let_in.answer = lambda: _someone_writes(let_in, "default", note=len(asked)) or Answer()
    with pytest.raises(Refused, match="each time Hermes was asked"):
        manage.pause(BOT, GUILD, by=OP, root=let_in.root)
    assert ROLE in roles(let_in) and len(asked) == admission.ROUNDS


# ── what the running gateway writes down ─────────────────────────────────────────────────────────────

HELD = hermes_api.Held(hermes_api.UNSCOPED, {"OPS": "1", "T0KEN": "secret"}, {"DISCORD_ALLOWED_USERS": "2"}, {})


@pytest.fixture
def gateway(world, monkeypatch):  # noqa: F811
    """A gateway that wrote down what it goes by (``world.held``), and the environment it was started with."""
    world.held, world.outside = [HELD], True
    world.started, world.files = {"OPS": "1", "DISCORD_ALLOWED_USERS": "3"}, {}
    monkeypatch.setattr(hermes_api, "held", lambda home, bound: list(world.held))
    monkeypatch.setattr(hermes_api, "started_with", lambda pid: dict(world.started))
    monkeypatch.setattr(hermes_api, "profile_files", lambda home: dict(world.files))
    monkeypatch.setattr(hermes_api, "process_started_at", lambda pid: 100.0)
    monkeypatch.setattr(running, "_inside", lambda root, start: start.pid in (None, os.getpid()) and not world.outside)
    (world.root / "config.yaml").write_text("discord: {allow_from: '${OPS}', token: '${T0KEN}'}\n", encoding="utf-8")
    running.record(world.root)
    world.start = GatewayStart(os.getpid(), 100.0, ())
    return world


def _known(gateway, names=("OPS",), start=None):
    return running.known(gateway.root, start or gateway.start, set(names))


def test_the_gateways_record_says_what_it_goes_by(gateway):
    has, = _known(gateway).held
    assert (has.how, has.dotenv, has.gates) == (HELD.how, HELD.dotenv, HELD.gates) and has.environment["OPS"] == "1"
    path = hermes_api.plugin_data_dir(gateway.root) / running.FILENAME
    text = path.read_text(encoding="utf-8")
    assert "secret" not in text and "T0KEN" not in text and path.stat().st_mode & 0o077 == 0
    before = path.stat().st_mtime_ns
    running.record(gateway.root)
    assert path.stat().st_mtime_ns == before                                 # written only where it differs


def test_the_gateway_itself_is_asked_by_what_it_has(gateway):
    gateway.outside = False
    gateway.held = [HELD, hermes_api.Held(hermes_api.SCOPED, {}, {}, {})]     # since its record
    for start in (gateway.start, GatewayStart(None, None, ())):
        assert _known(gateway, start=start).held == tuple(gateway.held)


def test_what_hermes_bound_for_the_bots_connection_is_what_its_adapter_reads(gateway, monkeypatch):
    """The handlers and the events of the bot run where it is connected, the timer does not."""
    asked: list = []
    monkeypatch.setattr(hermes_api, "bound_scope", lambda: "bound" if threading.current_thread() is here else None)
    monkeypatch.setattr(hermes_api, "held", lambda home, bound: asked.append(bound) or [])
    monkeypatch.setattr(running, "_BOUND", {})
    here = threading.current_thread()
    withdraw.nudge(gateway.root)
    timer = threading.Thread(target=running.record, args=(gateway.root,))
    timer.start()
    timer.join()
    assert asked == ["bound"]
    monkeypatch.setattr(running, "_BOUND", {})
    withdraw.start(gateway.root, interval=60)
    withdraw.stop(gateway.root)
    assert running._BOUND == {str(gateway.root): "bound"}


def test_an_adapter_goes_by_a_dotenv_only_as_the_gateway_found_it(gateway):
    """A home without one is as good, also when something else is written there."""
    def settled() -> bool:
        running.record(gateway.root)
        return _known(gateway).settled
    (gateway.root / "something").touch()
    assert settled()
    (gateway.root / ".env").touch()
    assert not settled()
    (gateway.root / ".env").unlink()
    assert settled()


def test_a_dotenv_written_between_the_start_and_the_first_look_settles_nothing(gateway, monkeypatch):
    (gateway.root / ".env").touch()
    monkeypatch.setattr(hermes_api, "process_started_at", lambda pid: 200.0)    # another gateway, long before the file
    running.record(gateway.root)
    assert not _known(gateway, start=GatewayStart(os.getpid(), 200.0, ())).settled


def test_a_dotenv_put_back_between_the_start_and_the_first_look_settles_nothing(gateway, changed_at, monkeypatch):
    (gateway.root / ".env").touch()
    os.utime(gateway.root / ".env", (60.0, 60.0))
    for at, settled in ((90.0, True), (150.0, False)):
        changed_at[".env"] = at
        (hermes_api.plugin_data_dir(gateway.root) / running.FILENAME).unlink()
        running.record(gateway.root)
        assert _known(gateway).settled is settled


# ── where Hermes names no gateway ────────────────────────────────────────────────────────────────────

@pytest.fixture
def unnamed(gateway, monkeypatch):
    """The command line, to which Hermes names none, beside the record of one that held its lock (``world.lock``) on this
    system (``world.system``), in which a process id can be one of another container (``world.containers``). Hermes' own file
    names the process ``world.state[0]``, and says whether it is over: ``world.state[1]``."""
    world = gateway
    world.pid, world.lock, world.system, world.runs, world.containers = None, (False, 7), "this start", False, True
    world.state = ((os.getpid(), "its start"), False)
    monkeypatch.setattr(hermes_api, "last_state", lambda home: world.state)
    monkeypatch.setattr(hermes_api, "process_mark", lambda pid: "its start")
    monkeypatch.setattr(hermes_api, "gateway_lock", lambda home: world.lock)
    monkeypatch.setattr(hermes_api, "own_gateway_lock", lambda home: 7)
    monkeypatch.setattr(hermes_api, "system_start", lambda: world.system)
    monkeypatch.setattr(hermes_api, "process_runs", lambda pid, started: world.runs)
    running.record(world.root)
    (world.root / "gateway.pid").touch()                                    # one has run here
    world.record = hermes_api.plugin_data_dir(world.root) / running.FILENAME
    return world


OVER = (None, True)                          # what Hermes' file says of a gateway that has ended
# what is there: the lock (does a process hold it, which file), the system, whether the process is to be seen, the record
MAY_RUN = {
    "its lock is held": dict(lock=(True, 7), record=None),
    "its lock cannot be looked at": dict(lock=(None, None), record=None),
    "its record, and its lock is held": dict(lock=(True, 7)),
    "its record, and its process": dict(runs=True),
    "its record, no process to be seen, and another file for the lock": dict(lock=(False, 8)),
    "its record, no process to be seen, and no lock": dict(lock=(False, None)),
    "its record, another process of its number, and another file for the lock": dict(lock=(False, 8), runs=None, containers=False),
    "its record, and the system was started anew": dict(system="another start"),
    "its record, and nothing says which system this is": dict(system=None),
    "its record, which cannot be read": dict(record="{"),
    "a record without what it needs": dict(record='{"pid": 1}'),
    "a record that is none": dict(record="[]"),
    "no record, and its state as of one that runs": dict(record=None),
    "no record and no lock, and its state as of one that runs": dict(record=None, lock=(False, None)),
    "no record, and a state that cannot be looked at": dict(record=None, state=(None, None)),
    "its record, and no lock, whatever its state": dict(lock=(False, None), state=OVER),
    "its record, and the system was started anew, whatever its state": dict(system="another start", state=OVER),
    "the record of one before, and the state of another process": dict(state=((1, "its start"), False)),
    "the record of one before, and the state of another process of its number": dict(state=((os.getpid(), "another"), False)),
}
IS_OVER = {
    "no record, and its state as of one that ended": dict(record=None, state=OVER),
    "no record and no lock, and its state as of one that ended": dict(record=None, lock=(False, None), state=OVER),
    "the record of one before, and the state of another that ended": dict(state=((1, "its start"), True)),
    "its record, and a state that says nothing of a process": dict(state=(None, False)),
    "its record, and a state that cannot be looked at": dict(state=(None, None)),
    "its record, and the lock it held is free": dict(),
    "its record, another process of its number, and the lock it held is free": dict(runs=None),
    "its record, and no process where there are no containers": dict(lock=(False, 8), containers=False),
}


def _there_is(world, monkeypatch, record="", **more) -> GatewayStart:
    for name, value in more.items():
        setattr(world, name, value)
    monkeypatch.setattr(hermes_api, "CONTAINERS", world.containers)
    if record is None:
        world.record.unlink()
    elif record:
        world.record.write_text(record, encoding="utf-8")
    return gateway_start(world.root)


@pytest.mark.parametrize("sign", list(MAY_RUN))
def test_no_name_from_hermes_does_not_mean_that_no_gateway_runs(unnamed, monkeypatch, sign):
    start = _there_is(unnamed, monkeypatch, **MAY_RUN[sign])
    assert start.pid is None and "where the gateway runs" in start.unnamed
    with pytest.raises(hermes_api.HermesUnavailable, match="where the gateway runs"):
        _known(unnamed, start=start)
    assert in_force(1.0, start) == (False, start.unnamed)


@pytest.mark.parametrize("sign", list(IS_OVER))
def test_no_gateway_runs_where_nothing_holds_its_lock_and_the_last_one_is_over(unnamed, monkeypatch, sign):
    start = _there_is(unnamed, monkeypatch, **IS_OVER[sign])
    monkeypatch.setenv("OPS", "1")                                          # as in the last gateway
    assert start == GatewayStart(None, None) and _known(unnamed, start=start).held == ()


@pytest.mark.parametrize("sign", ["its own record", "a record of it whose start is not known", "none", "the lock is the named one's",
                                  "it let its lock go", "no process where there are no containers"])
def test_the_gateway_hermes_names_is_the_only_one_where_no_other_may_run(unnamed, monkeypatch, sign):
    unnamed.pid = os.getpid() if "record" in sign else 5
    monkeypatch.setattr(hermes_api, "process_started_at", lambda pid: None if "not known" in sign else 100.0)
    more = {"its own record": dict(lock=(True, 8)), "a record of it whose start is not known": dict(lock=(True, 8)),
            "none": dict(record=None), "the lock is the named one's": dict(lock=(True, 7), system="another start"),
            "no process where there are no containers": dict(lock=(True, 8), containers=False)}.get(sign, {})
    assert _there_is(unnamed, monkeypatch, **more).pid == unnamed.pid


@pytest.mark.parametrize("sign", ["another file for the lock", "no lock", "a process that started at another time",
                                  "a record that cannot be read", "a folder that cannot be reached"])
def test_a_gateway_without_a_bot_does_not_hide_the_one_that_may_run(unnamed, monkeypatch, sign):
    """Hermes' dashboard starts one for its own sessions where nobody holds the lock that is there. Up to 4.2.15 the one Hermes
    names was the only one that counted."""
    unnamed.pid = os.getpid() if "another time" in sign else 5
    if "another time" in sign:
        monkeypatch.setattr(hermes_api, "process_started_at", lambda pid: 200.0)
    if "reached" in sign:
        monkeypatch.setattr(hermes_api, "plugin_data_dir", lambda home=None: (_ for _ in ()).throw(NotADirectoryError("x")))
    start = _there_is(unnamed, monkeypatch, lock=(False, None) if sign == "no lock" else (True, 8),
                      record="{" if "read" in sign else "")
    assert start.pid is None and f"beside {'process' if 'reached' in sign else 'the one Hermes names'}" in start.unnamed
    assert "where the gateway runs" in start.unnamed and ("delete" in start.unnamed) is ("reached" not in sign)
    with pytest.raises(hermes_api.HermesUnavailable, match="beside"):
        _known(unnamed, start=start)


def test_the_next_gateway_is_asked_with_what_the_last_was_started_with(gateway, monkeypatch):
    """A service or a container gives it that again; the command line has it not. Red on 4.2.15."""
    gateway.started = {"DISCORD_ALLOW_ALL_USERS": "true", "OPS": "1", "PATH": "/bin", "DISCORD_ALLOWED_ROLES": "5"}
    monkeypatch.setattr(hermes_api, "exported_from_config", lambda name, env: name == "DISCORD_ALLOWED_ROLES")    # by one before
    running.record(gateway.root)
    monkeypatch.setenv("OPS", "1")
    none = GatewayStart(None, None)
    assert _known(gateway, start=none) == running.Known(given={"DISCORD_ALLOW_ALL_USERS": "true"})
    monkeypatch.setenv("OPS", "2")                                          # config.yaml names it: allow_from: '${OPS}'
    with pytest.raises(hermes_api.HermesUnavailable, match="was started with OPS"):
        _known(gateway, start=none)
    gateway.files = {"OPS": "3"}                                            # .env has it now, and goes first
    assert _known(gateway, start=none).given == {"DISCORD_ALLOW_ALL_USERS": "true"}
    path = hermes_api.plugin_data_dir(gateway.root) / running.FILENAME
    told = json.loads(path.read_text(encoding="utf-8"))
    for without in (None, {}, "gone"):                                      # it could not read it, or a version before wrote it
        path.write_text(json.dumps({**told, "given": without}), encoding="utf-8")
        assert _known(gateway, start=none) == running.Known()
    path.unlink()
    assert _known(gateway, start=none) == running.Known()


def test_an_environment_a_gateway_cannot_read_of_itself_leaves_the_rest_of_its_record(gateway, monkeypatch):
    def refused(pid):
        raise hermes_api.HermesUnavailable("it is empty")
    monkeypatch.setattr(hermes_api, "started_with", refused)
    running.record(gateway.root)
    told = json.loads((hermes_api.plugin_data_dir(gateway.root) / running.FILENAME).read_text(encoding="utf-8"))
    assert told["given"] is None and told["held"]


@pytest.mark.parametrize("left", ["nothing", "gateway.lock", "gateway.pid", "gateway_state.json", "a server let in",
                                  "the timer's word", "a ledger that cannot be read"])
def test_only_where_nothing_was_ever_left_none_has_run_yet(unnamed, monkeypatch, left):
    """A home as Hermes sets it up is no gateway whose files were taken away, however new it is."""
    unnamed.state = (None, False)
    (unnamed.root / "gateway.pid").unlink()
    folder = hermes_api.plugin_data_dir(unnamed.root)
    if left.startswith("gateway"):
        (unnamed.root / left).touch()
    elif left != "nothing":
        ledger.save(folder, {**ledger.empty(), **({"let_in": [GUILD]} if "let in" in left else {ledger.RUNNING_CHECK: {}})})
    if "cannot be read" in left:
        (folder / ledger.FILENAME).write_text("{", encoding="utf-8")
    start = _there_is(unnamed, monkeypatch, record=None, lock=(False, None))
    assert (start == GatewayStart(None, None)) is (left == "nothing")
    assert left == "nothing" or "in a few minutes" in start.unnamed


def test_what_is_said_of_the_state_is_what_is_found(unnamed, monkeypatch):
    state = unnamed.root / hermes_api.STATE_FILE
    for there, says, found in ((None, None, "cannot be looked at"), (False, False, "is not there, and its folder changed"),
                               (True, False, "gateway_state.json changed a moment ago")):
        if there:
            state.touch()
        unnamed.state = (None, says)
        unnamed.record.unlink(missing_ok=True)
        assert found in gateway_start(unnamed.root).unnamed


def test_a_record_of_the_version_before_goes_by_the_number_of_the_process(unnamed, monkeypatch):
    told = json.loads(unnamed.record.read_text(encoding="utf-8"))
    del told["mark"]
    for state, over in (((os.getpid(), "whenever"), True), ((1, "whenever"), False)):
        start = _there_is(unnamed, monkeypatch, record=json.dumps(told), state=(state, False))
        assert (start == GatewayStart(None, None)) is over


STOPPED = {"pid": 5, "start_time": 77, "gateway_state": "stopped"}


@pytest.fixture
def state(world, changed_at, monkeypatch):  # noqa: F811
    """Hermes' file of a gateway, written by it ``age`` seconds ago and there since ``there`` seconds; Hermes grants 120."""
    now = time.time()
    monkeypatch.setitem(sys.modules, "gateway", ModuleType("gateway"))
    monkeypatch.setitem(sys.modules, "gateway.status", ModuleType("gateway.status"))
    sys.modules["gateway.status"].runtime_status_is_stale = \
        lambda record: now - datetime.fromisoformat(record["updated_at"]).timestamp() > 120

    def write(said, *, age: float, there=None, text=None) -> tuple:
        path = world.root / hermes_api.STATE_FILE
        at = datetime.fromtimestamp(now - age, timezone.utc).isoformat()
        path.write_text(json.dumps({**said, "updated_at": at}) if text is None else text, encoding="utf-8")
        os.utime(path, (now - age, now - age))
        changed_at[path.name] = now - (age if there is None else there)
        return hermes_api.last_state(world.root)
    write.now = now
    return write


def test_the_state_of_a_gateway_says_whether_it_is_over(world, state):  # noqa: F811
    who, runs = (5, 77), {**STOPPED, "gateway_state": "running"}
    assert state(runs, age=60) == (who, False) and state(runs, age=130) == (who, True)
    assert state(runs, age=130, there=3) == (who, False)                    # a copy put back: it has to stay as it is first
    assert state(STOPPED, age=3) == (who, True)
    assert state(STOPPED, age=30, there=3) == (who, False) and state(STOPPED, age=300, there=130) == (who, True)
    (world.root / "gateway.pid").touch()
    assert state(STOPPED, age=3) == (who, False) and state(STOPPED, age=130) == (who, True)


@pytest.mark.parametrize("text", ["", "{", "[]", "{}", '{"pid": 5}', '{"pid": 5, "gateway_state": "stopped", "updated_at": 7}'])
def test_a_state_that_says_nothing_goes_by_its_time(world, state, text):  # noqa: F811
    for age, over in ((3, False), (130, True)):
        process, ended = state({}, age=age, text=text)
        assert process in (None, (5, None)) and ended is over


def test_a_state_that_is_not_there_goes_by_the_time_of_its_folder(world, state, changed_at):  # noqa: F811
    """A gateway that runs would have written it anew by then."""
    os.utime(world.root, (state.now - 500,) * 2)
    for age, over in ((3, False), (130, True)):
        changed_at[world.root.name] = state.now - age
        assert hermes_api.last_state(world.root) == (None, over)


def test_a_state_that_cannot_be_looked_at_says_nothing(world, state, monkeypatch):  # noqa: F811
    def refused(path):
        raise PermissionError(13, "Permission denied")
    monkeypatch.setattr(hermes_api, "_file_times", refused)
    assert state(STOPPED, age=500) == (None, None)
    monkeypatch.undo()                                                       # no Hermes here at all
    assert hermes_api.last_state(world.root) == (None, None)


def test_what_cannot_be_looked_at_is_not_called_absent(tmp_path, monkeypatch):
    (tmp_path / "file").touch()
    assert hermes_api.absent(tmp_path / "none") and hermes_api.absent(tmp_path / "file" / "none")
    assert not hermes_api.absent(tmp_path / "file")

    def refused(path):
        raise PermissionError(13, "Permission denied")
    monkeypatch.setattr(os, "lstat", refused)
    assert not hermes_api.absent(tmp_path / "none")


def test_a_data_folder_that_cannot_be_reached_is_no_sign_of_no_gateway(unnamed, monkeypatch):
    def gone(home=None):
        raise NotADirectoryError("plugin-data")
    monkeypatch.setattr(hermes_api, "plugin_data_dir", gone)
    assert "NotADirectoryError" in running.unnamed(unnamed.root)


def test_what_a_gateway_starts_is_not_the_gateway(world, monkeypatch):  # noqa: F811
    """A command line in its terminal has Hermes' mark, too. The bot's connection is in the gateway alone."""
    monkeypatch.setenv("_HERMES_GATEWAY", "1")
    monkeypatch.setattr(running, "_BOUND", {})
    none = GatewayStart(None, None)
    assert not running._inside(world.root, none) and running._inside(world.root, GatewayStart(os.getpid(), 1.0))
    running.connected(world.root)
    assert running._inside(world.root, none) and not running._inside(world.root, GatewayStart(os.getpid() + 1, 1.0))


@pytest.mark.parametrize("said", [True, False, OSError("no locks here")])
def test_the_lock_of_a_gateway_is_asked_of_hermes(world, monkeypatch, said):  # noqa: F811
    asked: list = []

    def active(path):
        asked.append(path)
        if isinstance(said, Exception):
            raise said
        return said
    monkeypatch.setitem(sys.modules, "gateway", ModuleType("gateway"))
    monkeypatch.setitem(sys.modules, "gateway.status", ModuleType("gateway.status"))
    sys.modules["gateway.status"].is_gateway_runtime_lock_active = active
    assert hermes_api.gateway_lock(world.root) == (False, None) and not asked
    lock = world.root / "gateway.lock"
    lock.touch()
    assert hermes_api.gateway_lock(world.root) == (None if isinstance(said, Exception) else said, lock.stat().st_ino)
    assert asked == [lock]


def test_the_lock_of_a_gateway_is_the_file_it_holds(world):  # noqa: F811
    """Someone puts a copy in its place: that one is free, and says nothing of the gateway."""
    fcntl = pytest.importorskip("fcntl")
    lock = world.root / "gateway.lock"
    assert hermes_api.own_gateway_lock(world.root) is None
    with lock.open("w", encoding="utf-8") as held:
        assert hermes_api.own_gateway_lock(world.root) is None
        fcntl.flock(held, fcntl.LOCK_EX | fcntl.LOCK_NB)
        for _ in range(2):                                                  # asking leaves it held
            assert hermes_api.own_gateway_lock(world.root) == lock.stat().st_ino
        (world.root / "a copy").touch()
        os.replace(world.root / "a copy", lock)
        assert hermes_api.own_gateway_lock(world.root) is None


def test_whether_a_process_runs_is_told_only_where_it_is_known(monkeypatch):
    class NoSuchProcess(Exception):
        pass

    class Process:
        def __init__(self, pid) -> None:
            if pid == 1:
                raise NoSuchProcess
            if pid == 2:
                raise PermissionError
            self.pid = pid

        def status(self) -> str:
            return "zombie" if self.pid == 3 else "running"

        def create_time(self) -> float:
            return 100.4
    psutil = ModuleType("psutil")
    psutil.NoSuchProcess, psutil.STATUS_ZOMBIE, psutil.Process = NoSuchProcess, "zombie", Process
    monkeypatch.setitem(sys.modules, "psutil", psutil)
    assert [hermes_api.process_runs(pid, 100.0) for pid in (1, 2, 3, 4)] == [False, None, False, True]
    assert hermes_api.process_runs(4, 200.0) is None and hermes_api.process_runs(4, None) is None


def test_the_role_stays_while_a_gateway_may_run_that_hermes_does_not_name(let_in, monkeypatch):
    monkeypatch.setattr(hermes_api, "hermes_available", lambda: True)
    monkeypatch.setattr(admission, "_answers", lambda root, question: pytest.fail("asked"))
    monkeypatch.setattr(hermes_api, "gateway_lock", lambda home: (True, 7))
    let_in.pid = None
    with pytest.raises(Refused, match="gateway.lock.*where the gateway runs"):
        manage.pause(BOT, GUILD, by=OP, root=let_in.root)
    assert ROLE in roles(let_in)
    assert any("NOT KNOWN" in line and "gateway.lock" in line for line in cli._withdrawal_lines(let_in.root))


def test_members_may_still_be_routed_while_a_gateway_may_run(let_in, monkeypatch):
    """What the plugin wrote into a member profile stays, and the profile stays a member's."""
    let_in.pid = None
    monkeypatch.setattr(hermes_api, "last_state", lambda home: OVER)
    assert not manage.routed_member_profiles(let_in.root)
    monkeypatch.setattr(hermes_api, "gateway_lock", lambda home: (True, 7))
    assert "members" in manage.routed_member_profiles(let_in.root)


def test_the_record_of_another_gateway_says_nothing(gateway):
    for pid, started in ((os.getpid(), 200.0), (os.getpid() + 1, 100.0), (os.getpid(), None)):
        assert _known(gateway, start=GatewayStart(pid, started, ())) is None


@pytest.mark.parametrize("since", ["a file", "a name it does not know"])
def test_a_variable_that_is_another_in_the_gateway_is_not_guessed(gateway, since):
    if since == "a file":
        gateway.held = [hermes_api.Held(HELD.how, {"OPS": "what .env said once"}, {}, {})]
        running.record(gateway.root)
    with pytest.raises(hermes_api.HermesUnavailable, match="restart the gateway"):
        _known(gateway, ["OPS"] if since == "a file" else ["OPS", "NEW"])


def test_a_dotenv_the_gateway_has_not_looked_at_since_is_not_guessed(gateway):
    """It may have taken it, and something else before."""
    (gateway.root / ".env").touch()
    with pytest.raises(hermes_api.HermesUnavailable, match="a moment ago"):
        _known(gateway)
    running.record(gateway.root)
    assert _known(gateway).held


def test_without_a_record_that_holds_none_is_left(gateway, monkeypatch):
    def says_nothing(home, bound):
        raise hermes_api.HermesUnavailable("a name is gone")
    monkeypatch.setattr(hermes_api, "held", says_nothing)
    running.record(gateway.root)
    assert _known(gateway) is None


def test_a_folder_that_cannot_be_reached_does_not_end_the_timer(gateway, monkeypatch):
    def gone(home=None):
        raise NotADirectoryError("plugin-data")
    monkeypatch.setattr(hermes_api, "plugin_data_dir", gone)
    running.record(gateway.root)


def test_the_timer_keeps_the_record(let_in, monkeypatch):
    kept: list = []
    monkeypatch.setattr(running, "record", kept.append)
    withdraw._check(let_in.root)
    assert kept == [let_in.root]


def test_the_variables_people_get_in_by():
    files = [b"discord: {allow_from: ['${A}', x], token: '${NO}', extra: {allowed_roles: '${env:B}'}}\n"
             b"DISCORD_ALLOWED_USERS: '${C:-1}'\n", b"", b'{"platforms": [{"allow_all_users": "${D}"}]}']
    assert {"A", "B", "C", "D"} <= hermes_api.named_by_gates(files) and "NO" not in hermes_api.named_by_gates(files)
    assert "NO" in hermes_api.named_by_gates([b"a: [\n${NO}"])


def test_uninstall_names_what_the_apply_after_it_would_refuse(let_in, monkeypatch):
    """Also where it leaves the catch-all route and the admin lists as they are: the servers would be out in the policy by then
    and still let in by Hermes."""
    from dsp.managed.apply import Report
    from dsp.managed.reconcile import Change

    monkeypatch.setattr(admission, "ask", lambda root, doc: NO_ANSWER)
    plan = Report(changes=[Change("default", "discord.allowed_roles", "remove", before=[ROLE])])
    plan.default_doc = let_in.read("default")
    problems = manage.uninstall_problems(plan, let_in.root)
    assert len(problems) == 1 and "takes the member roles out" in problems[0] and "status 1" in problems[0], problems


SHUT = {"everyone": None, "roles": [ROLE]}
OPEN = {"everyone": "'*'", "roles": []}


@pytest.mark.parametrize("now, next_start, connected, anew", [(OPEN, SHUT, True, "'*'"), (OPEN, OPEN, True, None),
                                                              (OPEN, OPEN, False, "'*'")])
def test_each_gateway_is_an_answer_of_its_own(world, monkeypatch, now, next_start, connected, anew):  # noqa: F811
    """The running gateway lets everybody in already: that hides nobody new at the next start, and is nobody new itself, as
    long as its adapter goes by what lets them in."""
    told = iter([{"before": now, "after": OPEN}, {"before": next_start, "after": OPEN}])

    class Process:
        def __init__(self, bound, root, *, home, environment):
            assert environment["HOME"] == str(home) and environment["OPS"] == "3"
            assert (home / ".env").read_bytes() == b"DISCORD_ALLOWED_USERS='2'\n"

        def tell(self, order):
            assert order["has"] == {"DISCORD_ALLOWED_USERS": "2", "OPS": "3"} and order["running"] in (hermes_api.UNSCOPED, None)
            return checker.Told(next(told), 0.1)

        def end(self):
            pass
    monkeypatch.setattr(checker, "Process", Process)
    monkeypatch.setattr(checker, "limits", lambda root: None)
    views = [hermes_api.View({"OPS": "3", "X": "y"}, {"DISCORD_ALLOWED_USERS": "2"}, of, connected) for of in (hermes_api.UNSCOPED, None)]
    answer = admission._answers(world.root, admission._Question({}, frozenset({"OPS"}), views, ""))
    assert answer.anew == anew and answer.everyone == "'*'"
