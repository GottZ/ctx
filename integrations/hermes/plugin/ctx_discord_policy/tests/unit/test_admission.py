"""Who gets in once the last role is off Hermes' list is asked of Hermes (``dsp.managed.admission``); what the plugin does
with the answer, and without one. That Hermes answers right is the contract suite's (``test_withdraw_never_opens.py``)."""

from __future__ import annotations

import os
import threading
import time

import pytest
from unit.test_manage import BOT, GUILD, OP, ROLE, activate, guild, roles, world  # noqa: F401  (fixture)

from dsp import cli, hermes_api, manage
from dsp.managed import admission, checker, ledger, running, withdraw
from dsp.managed.admission import Answer
from dsp.managed.apply import Refused, configuration_lock
from dsp.managed.liveness import GatewayStart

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

    def views(home, pid, has, names) -> list:
        asked.has = has
        return [hermes_api.View(dict(world.env_now), {}, None)]

    asked = type("Asked", (list,), {})()
    monkeypatch.setattr(hermes_api, "hermes_available", lambda: True)
    monkeypatch.setattr(hermes_api, "config_as_written", lambda home, doc: repr(doc).encode())
    monkeypatch.setattr(hermes_api, "views", views)
    monkeypatch.setattr(running, "known", lambda root, start, names: world.has)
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
    world.has = "what it wrote down"
    assert admission.ask(world.root, {"b": 1}).unknown is None and asked.has == "what it wrote down"


def test_a_link_that_leads_elsewhere_now_counts_as_changed(world):  # noqa: F811
    """``.env`` kept outside the home: the file it leads to can be an old one."""
    now = time.time()
    for name in ("old", "config.yaml"):
        (world.root / name).touch()
        os.utime(world.root / name, (now - 60, now - 60))
    (world.root / ".env").symlink_to(world.root / "old")
    assert hermes_api.environment_written_since(world.root, now)
    os.utime(world.root / ".env", (now - 60, now - 60), follow_symlinks=False)
    assert not hermes_api.environment_written_since(world.root, now)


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

@pytest.fixture
def gateway(world, monkeypatch):  # noqa: F811
    """A gateway that wrote down what it goes by (``world.has``), and the environment it was started with."""
    world.has = hermes_api.Launched(False, {"OPS": "1", "T0KEN": "secret"}, {"DISCORD_ALLOWED_USERS": "2"}, {})
    world.started, world.files = {"OPS": "1", "DISCORD_ALLOWED_USERS": "3"}, {}
    monkeypatch.setattr(hermes_api, "launched", lambda home: world.has)
    monkeypatch.setattr(hermes_api, "started_with", lambda pid: dict(world.started))
    monkeypatch.setattr(hermes_api, "profile_files", lambda home: dict(world.files))
    monkeypatch.setattr(hermes_api, "process_started_at", lambda pid: 100.0)
    (world.root / "config.yaml").write_text("discord: {allow_from: '${OPS}', token: '${T0KEN}'}\n", encoding="utf-8")
    running.record(world.root)
    monkeypatch.setattr(hermes_api, "in_gateway", lambda pid: pid in (None, os.getpid()) and not world.outside)
    world.start, world.outside = GatewayStart(os.getpid(), 100.0, ()), False
    return world


def test_the_gateways_record_says_what_it_goes_by(gateway):
    gateway.outside = True
    has = running.known(gateway.root, gateway.start, {"OPS"})
    assert (has.multiplexed, has.dotenv, has.gates) == (False, {"DISCORD_ALLOWED_USERS": "2"}, {})
    assert has.environment["OPS"] == "1"
    path = hermes_api.plugin_data_dir(gateway.root) / running.FILENAME
    text = path.read_text(encoding="utf-8")
    assert "secret" not in text and "T0KEN" not in text and path.stat().st_mode & 0o077 == 0
    before = path.stat().st_mtime_ns
    running.record(gateway.root)
    assert path.stat().st_mtime_ns == before                                 # written only where it differs


def test_the_gateway_itself_is_asked_by_what_it_has(gateway):
    gateway.has = hermes_api.Launched(False, {"OPS": "9"}, {}, {})             # since its record
    for start in (GatewayStart(os.getpid(), 100.0, ()), GatewayStart(None, None, ())):
        assert running.known(gateway.root, start, {"OPS"}).environment == {"OPS": "9"}


def test_an_adapter_goes_by_a_dotenv_only_as_the_gateway_found_it(gateway):
    """A home without one is as good, also when something else is written there."""
    def settled() -> bool:
        running.record(gateway.root)
        return running.known(gateway.root, gateway.start, {"OPS"}).settled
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
    assert not running.known(gateway.root, GatewayStart(os.getpid(), 200.0, ()), {"OPS"}).settled


def test_the_record_of_another_gateway_says_nothing(gateway):
    gateway.outside = True
    for pid, started in ((os.getpid(), 200.0), (os.getpid() + 1, 100.0), (os.getpid(), None)):
        assert running.known(gateway.root, GatewayStart(pid, started, ()), {"OPS"}) is None


@pytest.mark.parametrize("since", ["a file", "a name it does not know"])
def test_a_variable_that_is_another_in_the_gateway_is_not_guessed(gateway, since):
    gateway.outside = True
    names = {"OPS"}
    if since == "a file":
        gateway.has.environment["OPS"] = "what .env said once"
        running.record(gateway.root)
    else:
        names.add("NEW")
    with pytest.raises(hermes_api.HermesUnavailable, match="restart the gateway"):
        running.known(gateway.root, gateway.start, names)


def test_a_dotenv_the_gateway_has_not_looked_at_since_is_not_guessed(gateway):
    """A gateway of one profile takes it into its environment at any turn; one of several reads the file itself."""
    gateway.outside = True
    (gateway.root / ".env").touch()
    with pytest.raises(hermes_api.HermesUnavailable, match="a moment ago"):
        running.known(gateway.root, gateway.start, {"OPS"})
    running.record(gateway.root)
    assert running.known(gateway.root, gateway.start, {"OPS"})
    gateway.has = hermes_api.Launched(True, gateway.has.environment, {}, {})
    running.record(gateway.root)
    (gateway.root / ".env").write_text("A=b\n", encoding="utf-8")
    assert running.known(gateway.root, gateway.start, {"OPS"}).multiplexed


def test_without_a_record_that_holds_none_is_left(gateway, monkeypatch):
    gateway.outside = True
    def says_nothing(home):
        raise hermes_api.HermesUnavailable("a name is gone")
    monkeypatch.setattr(hermes_api, "launched", says_nothing)
    running.record(gateway.root)
    assert running.known(gateway.root, gateway.start, {"OPS"}) is None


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
            assert order["has"] == {"DISCORD_ALLOWED_USERS": "2", "OPS": "3"} and order["running"] in (True, None)
            return checker.Told(next(told), 0.1)

        def end(self):
            pass
    monkeypatch.setattr(checker, "Process", Process)
    monkeypatch.setattr(checker, "limits", lambda root: None)
    views = [hermes_api.View({"OPS": "3", "X": "y"}, {"DISCORD_ALLOWED_USERS": "2"}, of, connected) for of in (True, None)]
    answer = admission._answers(world.root, admission._Question({}, frozenset({"OPS"}), views, ""))
    assert answer.anew == anew and answer.everyone == "'*'"
