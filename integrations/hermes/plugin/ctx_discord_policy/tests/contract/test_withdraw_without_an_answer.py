"""Where Hermes gives no answer to who would get in, the last role stays, whatever kept it from answering.

Each case is one of the ways a question to Hermes can fail: the process hangs, dies, says something else, Hermes has another
shape than the plugin knows, there is no room for the folder of the question. The check runs as in the gateway: the bot is
connected in this process (``running.connected``). Else it is not known here whether a gateway runs, the check ends before
Hermes is asked, and every case passes without having tested anything (:func:`_stays` says so)."""

from __future__ import annotations

import errno
import tempfile

import pytest

from contract.test_withdraw_never_opens import _discord
from contract.test_withdraw_under_multiplexing import root  # noqa: F401  (fixture)
from contract.test_without_plugin import GUILD, OP

LIMIT = 15          # seconds the check of a member profile may take here (``member_check_seconds``): what a hang costs
SAID = {            # what the process of the question does instead of running the plugin's code
    "it hangs": "import time; time.sleep(999)",
    "it ends": "import os; os._exit(3)",
    "it is killed": "import os; os.kill(os.getpid(), 9)",
    "it says no JSON": "print('xx', flush=True)",
    "it says a number": "print(5, flush=True)",
    "it says nothing": """print('{"answer": null}', flush=True)""",
    "it says an empty answer": """print('{"answer": {}}', flush=True)""",
    "it says a list": """print('{"answer": []}', flush=True)""",
}
WITHOUT = {         # what this Hermes has no more
    "the gateway's loader": "import gateway.run as g; del g.load_gateway_config_for_runner",
    "the adapter's rule": "from plugins.platforms.discord import adapter as g; del g.DiscordAdapter._is_allowed_user",
    "the adapter's following of the file": "from plugins.platforms.discord import adapter_live_gates as g; "
                                           "g.DiscordLiveGatesMixin._refresh_live_gates = lambda self: None",
}
MAIN = "from dsp.managed.worker import main"


@pytest.fixture
def asked(root, monkeypatch):  # noqa: F811
    """The member profile is lost, and only a user on the list is left beside the last role: with an answer the role goes. The
    list of the questions Hermes was asked."""
    from dsp.managed import admission, running
    from fakes.hermes_homes import edit_config

    _discord(root, allow_from=[OP])
    edit_config(root, lambda doc: doc.setdefault("plugins", {}).setdefault("entries", {}).setdefault(
        "ctx_discord_policy", {}).setdefault("settings", {}).update(member_check_seconds=LIMIT))
    (root / "profiles" / "members" / "config.yaml").unlink()
    monkeypatch.setattr(running, "_BOUND", {})
    monkeypatch.setattr(admission, "_LAST", {})
    running.connected(root)
    questions, answers = [], admission._answers
    monkeypatch.setattr(admission, "_answers", lambda home, question: questions.append(question) or answers(home, question))
    return questions


def _stays(root, asked: list) -> str:  # noqa: F811
    from dsp import cli, hermes_api
    from dsp.managed import ledger, withdraw

    told: list[str] = []
    withdraw.set_messenger(root, told.append)
    try:
        withdraw._check(root)
    finally:
        withdraw.set_messenger(root, None)
    assert asked, f"Hermes was not asked: {told}"
    led = ledger.load(hermes_api.plugin_data_dir(root))
    assert GUILD in map(str, hermes_api.read_config_raw(root)["discord"]["allowed_roles"]) and not ledger.withdrawn(led), told
    assert len(told) == 1 and "not taken out" in told[0] and "cannot be said whether Hermes" in told[0], told
    assert not list(hermes_api.plugin_data_dir(root).glob("as-written-*"))
    assert ledger.check_trouble(led)["left"].keys() == {GUILD}
    return told[0]


@pytest.mark.parametrize("how", list(SAID))
def test_the_last_role_stays_where_the_process_of_the_question_fails(root, asked, monkeypatch, how):  # noqa: F811
    from dsp.managed import checker

    monkeypatch.setattr(checker, "_BOOT", SAID[how])
    _stays(root, asked)


@pytest.mark.parametrize("what", list(WITHOUT))
def test_the_last_role_stays_where_hermes_has_another_shape(root, asked, monkeypatch, what):  # noqa: F811
    from dsp.managed import checker

    assert checker._BOOT.count(MAIN) == 1
    monkeypatch.setattr(checker, "_BOOT", checker._BOOT.replace(MAIN, f"{WITHOUT[what]}\n{MAIN}"))
    _stays(root, asked)


def test_the_last_role_stays_where_there_is_no_room_for_the_question(root, asked, monkeypatch):  # noqa: F811
    folder = tempfile.mkdtemp

    def full(*args, **kwargs):
        if asked:                                      # what is to be asked was written down before
            raise OSError(errno.ENOSPC, "No space left on device")
        return folder(*args, **kwargs)
    monkeypatch.setattr(tempfile, "mkdtemp", full)
    assert "No space left" in _stays(root, asked)


def test_the_last_role_stays_where_hermes_cannot_load_the_file_as_it_would_be(root, asked, monkeypatch):  # noqa: F811
    from dsp import hermes_api

    monkeypatch.setattr(hermes_api, "config_as_written", lambda home, document: b"discord: [unclosed")
    _stays(root, asked)


def test_with_an_answer_the_last_role_goes(root, asked):  # noqa: F811
    """The same home, and nothing in the way: what the others show is not that this home keeps its role anyhow."""
    from dsp import hermes_api
    from dsp.managed import withdraw

    withdraw._check(root)
    assert asked and not hermes_api.read_config_raw(root)["discord"].get("allowed_roles")
