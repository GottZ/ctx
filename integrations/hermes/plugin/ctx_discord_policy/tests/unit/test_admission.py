"""Who gets in once the last role is off Hermes' list is asked of Hermes (``dsp.managed.admission``); what the plugin does
with the answer, and without one. That Hermes answers right is the contract suite's (``test_withdraw_never_opens.py``)."""

from __future__ import annotations

import os
import time

import pytest
from unit.test_manage import BOT, GUILD, OP, ROLE, activate, guild, roles, world  # noqa: F401  (fixture)

from dsp import cli, hermes_api, manage
from dsp.managed import admission, checker, ledger, withdraw
from dsp.managed.admission import Answer
from dsp.managed.apply import Refused
from dsp.managed.liveness import GatewayStart

LISTED = Answer(roles=frozenset({ROLE}), listed=True)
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
    monkeypatch.setattr(admission, "ask", lambda root, doc: Answer(everyone="'*'", listed=True))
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
    """``admission.ask`` with Hermes there, its process counted instead of started."""
    asked: list = []
    world.env_now, world.answer = {"A": "1"}, Answer()

    def answers(*question) -> Answer:
        asked.append(question)
        return world.answer

    monkeypatch.setattr(hermes_api, "hermes_available", lambda: True)
    monkeypatch.setattr(hermes_api, "config_as_written", lambda home, doc: repr(doc).encode())
    monkeypatch.setattr(hermes_api, "gateway_environments", lambda home, pid: [(dict(world.env_now), b"")])
    monkeypatch.setattr(admission, "_answers", answers)
    monkeypatch.setattr("dsp.managed.liveness.gateway_start", lambda root: GatewayStart(None, None, ()))
    monkeypatch.setattr(admission, "_LAST", {})
    return asked


def test_the_same_question_is_asked_once(world, asked):  # noqa: F811
    """The timer comes back every 30 seconds while a server cannot be taken out."""
    for _ in range(3):
        assert admission.ask(world.root, {"a": 1}) == world.answer
    assert len(asked) == 1
    admission.ask(world.root, {"a": 2})
    world.env_now["A"] = "2"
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
    def unreadable(home, pid):
        raise hermes_api.HermesUnavailable("the environment of the gateway cannot be read")
    monkeypatch.setattr(hermes_api, "gateway_environments", unreadable)
    answer = admission.ask(world.root, {})
    assert "cannot be read" in answer.unknown and "everyone in" in answer.opens and not asked


@pytest.mark.parametrize("name", [".env", "config.yaml"])
def test_from_outside_what_the_running_gateway_started_with_is_not_guessed(world, asked, monkeypatch, name):  # noqa: F811
    """What was taken out of ``.env``, or of config.yaml's top-level values, still counts in the gateway that started with
    it."""
    started = time.time()
    monkeypatch.setattr("dsp.managed.liveness.gateway_start", lambda root: GatewayStart(os.getpid() + 1, started, ()))
    for path in (world.root / ".env", world.root / "config.yaml"):
        path.touch()
        os.utime(path, (started - 60, started - 60))
    assert admission.ask(world.root, {"b": 1}).unknown is None              # older than the gateway
    os.utime(world.root / name, (started + 60, started + 60))
    assert "restart the gateway" in admission.ask(world.root, {"b": 2}).unknown
    os.utime(world.root / name, (started - 60, started - 60))
    monkeypatch.setattr("dsp.managed.liveness.gateway_start", lambda root: GatewayStart(os.getpid() + 2, started, ()))
    assert admission.ask(world.root, {"b": 2}).unknown is None              # another gateway is another question
    world.answer = LISTED                                                    # a user is left on the list: it decides
    assert admission.ask(world.root, {"b": 3}).unknown is None


def test_from_outside_a_dotenv_taken_away_since_the_gateway_started_is_not_guessed(world, asked, monkeypatch):  # noqa: F811
    started = time.time()
    monkeypatch.setattr("dsp.managed.liveness.gateway_start", lambda root: GatewayStart(os.getpid() + 1, started, ()))
    for path in (world.root / "config.yaml", world.root):                    # no .env, and none taken away since
        os.utime(path, (started - 60, started - 60))
    assert admission.ask(world.root, {"b": 1}).unknown is None
    os.utime(world.root, (started + 60, started + 60))
    assert "restart the gateway" in admission.ask(world.root, {"b": 2}).unknown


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


SHUT = {"everyone": None, "roles": [ROLE], "listed": True}
OPEN = {"everyone": "'*'", "roles": [], "listed": True}


@pytest.mark.parametrize("next_start, anew", [(SHUT, "'*'"), (OPEN, None)])
def test_the_two_environments_are_two_answers(world, monkeypatch, next_start, anew):  # noqa: F811
    """The running gateway lets everybody in already: that hides nobody new at the next start, and is nobody new itself."""
    told = iter([{"before": OPEN, "after": [OPEN, OPEN]}, {"before": next_start, "after": [OPEN, OPEN]}])

    class Process:
        def __init__(self, bound, root, *, home, environment):
            assert environment["HOME"] == str(home) and (home / ".env").read_bytes() == b"x"

        def tell(self, order):
            return checker.Told(next(told), 0.1)

        def end(self):
            pass
    monkeypatch.setattr(checker, "Process", Process)
    monkeypatch.setattr(checker, "limits", lambda root: None)
    answer = admission._answers(world.root, {}, [({}, b"x"), ({}, b"x")])
    assert answer.anew == anew and answer.everyone == "'*'"
