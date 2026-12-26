"""Taking the members of a lost member profile out never lets everybody in (``multiplexed_gateway.py``: a gateway's own
start, the plugin's timer, and who the connected adapter lets in before and after).

Hermes reads allow-all and the allowed channels only while no user and no role is on its list. The member role can be the
last entry, and what is left without it is for Hermes to say, not for a rule of the plugin: a role's name is no role to it,
``allowed_users`` counts only where ``allow_from`` is not set, a ``${VAR}`` reads what ``.env`` says now, and a user's name
counts for nobody while Discord does not know it. Up to 4.2.14 the plugin went by rules of its own. Each case takes a
gateway's start and two more processes; these are the ways to be wrong, not every setting."""

from __future__ import annotations

import json
import os
import time

import pytest
from fakes.hermes_homes import edit_config

from contract.test_withdraw_under_multiplexing import _administrator, gateway, root  # noqa: F401  (fixture)
from contract.test_without_plugin import CHANNEL, GUILD, OP


def _discord(root, beside=None, **keys) -> None:
    """``discord:`` of the bot profile: ``keys`` as given (None: not there), ``beside`` the member role in its list."""
    def edit(doc):
        for key, value in {"allow_from": None, **keys}.items():
            doc["discord"].pop(key, None)
            if value is not None:
                doc["discord"][key] = value
        if beside:
            doc["discord"]["allowed_roles"].append(beside)
    edit_config(root, edit)


# what is set beside the member role, .env as the gateway starts, .env as written since
OPENS = {
    "a role's name": (dict(beside="Moderators", allow_all_users=True), "", None),
    "allowed_users beside an empty allow_from": (dict(allow_from=[], allowed_users=[OP], allow_all_users=True), "", None),
    "allow-all from a ${VAR} set since the start": (dict(allow_all_users="${EVERYBODY}"), "", "EVERYBODY=true\n"),
    "allow-all taken out of .env since the start": (dict(beside="Moderators", allow_all_users=False),
                                                    "DISCORD_ALLOW_ALL_USERS=yes\n", ""),
    "allow-all from a ${VAR} taken out since the start": (dict(allow_all_users="${EVERYBODY}"), "EVERYBODY=true\n", ""),
    "the users' list taken out of .env since the start": (dict(allow_all_users=True), f"DISCORD_ALLOWED_USERS={OP}\n", ""),
    "a name in .env before the id in config.yaml": (dict(allow_from=[OP], allow_all_users=True),
                                                    "DISCORD_ALLOWED_USERS=nobody.knows\n", None),
    "a user's name": (dict(allow_from=["nobody.knows"], allow_all_users=True), "", None),
}


@pytest.mark.parametrize("beside", list(OPENS))
def test_the_last_role_stays_where_hermes_would_let_everybody_in_without_it(root, beside):  # noqa: F811
    keys, dotenv, since = OPENS[beside]
    _discord(root, **keys)
    (root / ".env").write_text(dotenv, encoding="utf-8")
    _stays(gateway(root, "lost", **({} if since is None else {"WRITTEN_SINCE_THE_START": since})))


def _stays(out: dict) -> None:
    assert out["before"] is True and out["stranger before"] is False
    assert out["stranger after"] is False and GUILD in out["roles"], out
    assert out["withdrawn"] == [] and out["let_in"] == [GUILD], out
    assert len(out["told"]) == 1 and "not taken out" in out["told"][0] and "everyone in" in out["told"][0], out["told"]


def test_the_last_role_stays_where_the_next_gateway_would_let_everybody_in_by_what_it_exports(root):  # noqa: F811
    """Hermes takes config.yaml's top-level values into its environment as it starts, never later."""
    _discord(root, beside="Moderators")
    _stays(gateway(root, "lost", CONFIG_SINCE_THE_START='{"DISCORD_ALLOW_ALL_USERS": true}'))


# The gateway that runs goes by the environment it has, not by what the files say since. How the bot's profile is set as the
# gateway starts, its environment then, what is written since; ``ALONE``: it serves one profile.
ALONE = {"ALONE": "1", "GATEWAY_MULTIPLEX_PROFILES": "false"}
USERS = {"DISCORD_ALLOWED_USERS": OP}
HAS = {
    "a user at the top of config.yaml": (dict(allow_all_users=True), {}, dict(config=USERS)),
    "a user at the top of config.yaml, with an allowed channel": (dict(allowed_channels=[CHANNEL]), {}, dict(config=USERS)),
    "a user in .env": (dict(allow_all_users=True), {}, dict(dotenv=f"DISCORD_ALLOWED_USERS={OP}\n")),
    "a user in .env, in a gateway of one profile": (dict(allow_all_users=True), ALONE,
                                                    dict(dotenv=f"DISCORD_ALLOWED_USERS={OP}\n")),
    "a user in config.yaml, after an empty list in the environment": (
        dict(allow_all_users=True), {"DISCORD_ALLOWED_USERS": " , "}, dict(config={"discord": {"allow_from": [OP]}})),
    "a user in a ${VAR}, in a gateway of one profile": (
        dict(allow_from="${OPERATORS}", allow_all_users=True), {**ALONE, "OPERATORS": ","}, dict(dotenv=f"OPERATORS={OP}\n")),
    "everybody in .env": (dict(allow_all_users=False), dict(CONNECTED_AGAIN_WITH=""), dict(dotenv="DISCORD_ALLOWED_USERS=*\n")),
    "nothing in .env, after an empty list there as the bot was connected again": (
        dict(allow_from=[OP], allow_all_users=True), dict(CONNECTED_AGAIN_WITH="DISCORD_ALLOWED_USERS=','\n"), dict(dotenv="")),
    "a user in a ${VAR}, after an empty one as the bot was connected again": (
        dict(allow_from="${OPERATORS}", allow_all_users=True), dict(CONNECTED_AGAIN_WITH="OPERATORS=','\n", OPERATORS=OP),
        dict(dotenv=f"OPERATORS={OP}\n")),
}
BOTH = f"DISCORD_ALLOWED_USERS={OP}\nDISCORD_ALLOW_ALL_USERS=true\n"
LATER = {        # shut in the running gateway as it is, and in one that starts by the files alone: .env as it starts, and since
    "the next turn of a gateway of one profile": (dict(allow_from=[OP]), ALONE, "DISCORD_ALLOWED_USERS=','\n",
                                                  "DISCORD_ALLOW_ALL_USERS=true\n"),
    "the gateway it starts itself": (dict(allow_from=["nobody.knows"]), {}, BOTH, ""),
}


def _since(written) -> dict:
    return {**({"CONFIG_SINCE_THE_START": json.dumps(written["config"])} if "config" in written else {}),
            **({"WRITTEN_SINCE_THE_START": written["dotenv"]} if "dotenv" in written else {})}


@pytest.mark.parametrize("since", list(HAS))
def test_the_running_gateway_is_asked_by_what_it_has(root, since):  # noqa: F811
    """Up to the first version of this check the last role went for each: by the files of now someone is on the list."""
    keys, environment, written = HAS[since]
    _discord(root, **keys)
    out = gateway(root, "lost", **environment, **_since(written))
    assert out["before"] is True and out["stranger before"] is False
    assert GUILD in out["roles"] and out["stranger after"] is False, out
    assert out["withdrawn"] == [] and len(out["told"]) == 1 and "not taken out" in out["told"][0], out


@pytest.mark.parametrize("later", list(LATER))
def test_what_the_running_gateway_keeps_counts_for_what_comes_of_it(root, later):  # noqa: F811
    """At a turn, a gateway of one profile takes ``.env`` over what it has; one it starts gets what it has."""
    keys, environment, dotenv, since = LATER[later]
    _discord(root, **keys)
    (root / ".env").write_text(dotenv, encoding="utf-8")
    out = gateway(root, "lost", **environment, WRITTEN_SINCE_THE_START=since)
    assert GUILD in out["roles"] and out["withdrawn"] == [] and "everyone in" in out["told"][0], out


def test_a_gateway_that_would_be_another_than_the_one_that_runs_gives_no_answer(root, tmp_path):  # noqa: F811
    """The administrator's ``.env`` names a user since the gateway started, which one of several profiles reads itself and one
    of one profile has not."""
    from dsp import hermes_api
    from dsp.managed import admission

    managed = _administrator(tmp_path / "managed", "")
    (tmp_path / "managed" / ".env").write_text(f"DISCORD_ALLOWED_USERS={OP}\n", encoding="utf-8")
    _discord(root, allow_all_users=True)
    now = hermes_api.config_path(root).read_bytes()
    doc = hermes_api.read_config_raw(root)
    doc["discord"]["allowed_roles"].remove(GUILD)
    files = {hermes_api.NOW: now, hermes_api.THEN: hermes_api.config_as_written(root, doc)}
    environment = {**{k: v for k, v in os.environ.items() if not hermes_api.is_gate(k)}, **managed}
    for gates, why in (({}, "DISCORD_ALLOWED_USERS would read otherwise"), ({"DISCORD_ALLOWED_USERS": OP}, None)):
        view = hermes_api.View(environment, gates, hermes_api.ALONE)
        answer = admission._answers(root, admission._Question(files, frozenset(), [view], ""))
        assert why in answer.unknown if why else answer == admission.Answer(), answer


@pytest.mark.parametrize("since", list(HAS)[:5])
def test_the_command_line_knows_what_the_running_gateway_has(root, since):  # noqa: F811
    keys, environment, written = HAS[since]
    _discord(root, **keys)
    out = gateway(root, "paused_outside", **environment, **_since(written))
    assert out["before"]["stranger"] is False and out["after"]["stranger"] is False, out
    assert GUILD in out["roles"] and out["said"].startswith("refused:") and "everyone in" in out["said"], out


@pytest.mark.parametrize("record", [True, False])
def test_the_command_line_takes_the_last_role_out_where_a_user_is_left(root, record):  # noqa: F811
    """config.yaml was written since the gateway started, as by every apply that let members in. Without the gateway's own
    word (an older version of the plugin runs in it) nobody outside knows what it goes by."""
    _discord(root, allow_from=[OP], allow_all_users=True)
    out = gateway(root, "paused_outside", CONFIG_SINCE_THE_START='{"timezone": "UTC"}', **({} if record else {"NO_RECORD": "1"}))
    assert (out["roles"] == []) is record and out["after"]["stranger"] is False and out["after"]["operator"] is True, out
    assert out["said"].startswith("paused") if record else "restart the gateway" in out["said"], out


@pytest.mark.parametrize("since", ["a user at the top of config.yaml", "a user in .env"])
def test_a_gateway_hermes_does_not_name_counts_as_one_that_runs(root, since):  # noqa: F811
    """As from another container on the same folder, where the number of its process says nothing."""
    keys, environment, written = HAS[since]
    _discord(root, **keys)
    out = gateway(root, "paused_outside", NOT_NAMED="1", **environment, **_since(written))
    assert out["before"]["stranger"] is False and out["after"]["stranger"] is False, out
    assert GUILD in out["roles"] and out["said"].startswith("refused:") and "gateway.lock" in out["said"], out
    assert "where the gateway runs" in out["said"], out


RECORD = "plugin-data/ctx_discord_policy/running-gateway.json"
LOCK, NUMBER, STATE = "gateway.lock", "gateway.pid", "gateway_state.json"
GONE = {
    "its lock and its record": dict(TAKEN_AWAY=f"{LOCK} {RECORD}"),
    "its lock, its record and its state": dict(TAKEN_AWAY=f"{LOCK} {RECORD} {STATE}"),
    "everything": dict(TAKEN_AWAY=f"{LOCK} {RECORD} {STATE} {NUMBER}"),
    "its record, and its lock for a copy": dict(TAKEN_AWAY=RECORD, PUT_BACK=LOCK),
    "its lock, its record and its number, and its state for that of one that stopped": dict(
        TAKEN_AWAY=f"{LOCK} {RECORD} {NUMBER}", PUT_BACK=STATE),
}


@pytest.mark.parametrize("gone", list(GONE))
def test_a_gateway_whose_files_were_taken_away_counts_as_one_that_may_run(root, gone):  # noqa: F811
    """Up to 4.2.15 a lock and a record that are not there said that none runs. A gateway writes the rest again in a while."""
    keys, environment, written = HAS["a user at the top of config.yaml"]
    _discord(root, **keys)
    out = gateway(root, "paused_outside", NOT_NAMED="1", **GONE[gone], **environment, **_since(written))
    assert out["before"]["stranger"] is False and out["after"]["stranger"] is False, out
    assert GUILD in out["roles"] and out["said"].startswith("refused:") and "not known whether a gateway runs" in out["said"], out
    assert STATE in out["said"] and "in a few minutes" in out["said"], out


def test_a_gateway_that_runs_writes_its_state_again_in_the_time_hermes_grants_it(root):  # noqa: F811
    """What :func:`dsp.hermes_api.last_state` rests on, also where the file was taken away."""
    out = gateway(root, "keeps_house")
    assert out["written"] == [True, True, True] and 0 < 2 * out["every"] <= out["within"], out


@pytest.mark.parametrize("ended", [dict(STOPPED="1"), dict(MINUTES_LATER="3"), dict()])
def test_without_a_record_the_gateway_is_over_once_its_state_says_so_or_stays_as_it_is(root, ended):  # noqa: F811
    """An older version of the plugin ran in it. It ended by itself, or its process was ended: a while ago, or just now."""
    _discord(root, allow_all_users=True)
    assert GUILD in gateway(root, "paused_outside", NOT_NAMED="1")["roles"]
    _discord(root, allow_from=[OP], allow_all_users=True)
    out = gateway(root, "once_it_is_over", NO_RECORD="1", **ended)
    assert out["said"].startswith("paused" if ended else "refused:") and (out["roles"] == []) is bool(ended), out
    assert ended or "in a few minutes" in out["said"], out


@pytest.mark.parametrize("beside", ["nobody", "a user"])
def test_what_the_last_gateway_was_started_with_counts_for_the_next(root, beside):  # noqa: F811
    """Its service or container sets it, and the shell of the command line does not."""
    _discord(root)
    assert GUILD in gateway(root, "paused_outside", NOT_NAMED="1", DISCORD_ALLOW_ALL_USERS="true")["roles"]
    _discord(root, allow_from=[OP] if beside == "a user" else None)
    out = gateway(root, "once_it_is_over")
    assert (out["roles"] == []) is (beside == "a user") and out["said"].startswith("paused" if beside == "a user" else "refused:"), out
    assert beside == "a user" or "everyone in by allow_all_users" in out["said"], out


def test_a_gateway_for_the_dashboards_sessions_does_not_hide_the_bots(root):  # noqa: F811
    """Somebody took the lock away; Hermes' dashboard finds none, and starts a gateway of its own, without the bot."""
    keys, environment, written = HAS["a user at the top of config.yaml"]
    _discord(root, **keys)
    out = gateway(root, "paused_outside", NOT_NAMED="1", TAKEN_AWAY=LOCK, WITHOUT_A_BOT="1", **environment, **_since(written))
    assert out["before"]["stranger"] is False and out["after"]["stranger"] is False, out
    assert GUILD in out["roles"] and "beside the one Hermes names" in out["said"], out


def test_once_the_gateway_is_over_the_command_line_goes_on(root):  # noqa: F811
    """It leaves its record and the file of its lock."""
    _discord(root, allow_all_users=True)
    assert GUILD in gateway(root, "paused_outside", NOT_NAMED="1")["roles"]
    _discord(root, allow_from=[OP], allow_all_users=True)
    from dsp import hermes_api
    from dsp.managed import running

    assert (hermes_api.plugin_data_dir(root) / running.FILENAME).exists() and (root / "gateway.lock").exists()
    out = gateway(root, "once_it_is_over")
    assert out["said"].startswith("paused") and out["roles"] == [], out


@pytest.mark.parametrize("since", ["nothing", "an older .env put back", "a user at the top of the administrator's config.yaml"])
def test_without_its_record_a_gateway_is_asked_by_files_that_are_older(root, tmp_path, since):  # noqa: F811
    from dsp import hermes_api

    _discord(root, allow_from=[OP] if since == "nothing" else None, allow_all_users=True)
    (root / ".env").write_text("", encoding="utf-8")
    managed = _administrator(tmp_path / "managed", "{}\n")
    time.sleep(2 * hermes_api.MARGIN)                        # they were there when it started
    written = {"an older .env put back": {"PUT_BACK_SINCE_THE_START": f"DISCORD_ALLOWED_USERS={OP}\n"},
               "a user at the top of the administrator's config.yaml": {
                   "ADMINISTRATOR_SINCE_THE_START": f"DISCORD_ALLOWED_USERS: '{OP}'\n"}}.get(since, {})
    out = gateway(root, "paused_outside", NO_RECORD="1", **managed, **written)
    assert out["before"]["stranger"] is False and out["after"]["stranger"] is False, out
    assert out["roles"] == ([] if since == "nothing" else [GUILD]), out
    assert out["said"].startswith("paused") if since == "nothing" else "restart the gateway" in out["said"], out


def test_a_user_named_0_is_one_on_the_list(root):  # noqa: F811
    """The one Hermes is asked about is on no list, whatever is."""
    _discord(root, allow_from=["0"], allow_all_users=True)
    out = gateway(root, "lost")
    assert out["roles"] == [] and out["withdrawn"] == [GUILD] and "taken out" in out["told"][0], out
    assert "not taken out" not in out["told"][0], out["told"]


def test_the_last_role_stays_where_the_administrator_empties_the_users_list(root, tmp_path):  # noqa: F811
    _discord(root, allow_from=[OP], allow_all_users=True)
    out = gateway(root, "lost", **_administrator(tmp_path / "managed", "discord:\n  allow_from: []\n"))
    assert out["stranger after"] is False and out["roles"] == [GUILD] and out["withdrawn"] == [], out


def test_members_whom_an_allowed_channel_lets_in_are_not_called_taken_out(root):  # noqa: F811
    _discord(root, beside="Moderators", allowed_channels=[CHANNEL])
    out = gateway(root, "lost")
    assert out["after"] is True and out["withdrawn"] == [] and "not taken out" in out["told"][0], out


def test_the_last_role_goes_where_a_user_is_left_on_the_list(root):  # noqa: F811
    """Allow-all counts for nobody then: the members are out, and nobody else is in. The user is in ``.env`` alone."""
    _discord(root, allow_from="${OPERATORS}", allow_all_users=True)
    (root / ".env").write_text(f"OPERATORS={OP}\n", encoding="utf-8")
    out = gateway(root, "lost")
    assert out["roles"] == [] and out["withdrawn"] == [GUILD] and out["operator"] is True, out
    assert out["after"] is False and out["stranger after"] is False, out


def test_a_gateway_of_one_profile_is_asked_the_same(root):  # noqa: F811
    """Such a gateway writes the names Discord knew back into its environment; the next start reads ``.env`` again, which goes
    before config.yaml."""
    from dsp import hermes_api
    from dsp.managed import admission

    _discord(root, allow_from=[OP], allow_all_users=True)
    edit_config(root, lambda doc: doc.update(multiplex_profiles=False))
    (root / ".env").write_text("DISCORD_ALLOWED_USERS=nobody.knows\n", encoding="utf-8")
    doc = hermes_api.read_config_raw(root)
    doc["discord"]["allowed_roles"].remove(GUILD)
    assert admission.ask(root, doc).anew == hermes_api.OPEN_TO_ALL


def test_asking_hermes_leaves_the_home_and_the_environment_as_they_are(root):  # noqa: F811
    """Hermes' loader writes what it reads into the environment of its process, and copies of the file beside it."""
    from dsp import hermes_api
    from dsp.managed import admission

    def seen() -> tuple:
        own = root / "plugin-data"
        files = {str(p): p.stat().st_mtime_ns if p.is_file() else None for p in root.rglob("*") if own not in p.parents}
        return files, dict(os.environ), list(own.glob("*/as-written-*"))

    _discord(root, beside="Moderators", allow_all_users=True)
    doc = hermes_api.read_config_raw(root)
    doc["discord"]["allowed_roles"].remove(GUILD)
    before = seen()
    answer = admission.ask(root, doc)
    assert seen() == before
    assert answer.anew == hermes_api.OPEN_TO_ALL and "everyone in" in answer.opens, answer
