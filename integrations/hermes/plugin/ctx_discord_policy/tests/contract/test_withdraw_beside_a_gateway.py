"""What the command line knows of a gateway beside it, and of one that has stopped, before it takes the last member role out
(``test_withdraw_never_opens.py`` has why that must not go; ``test_withdraw_next_start.py`` what the next one is started with).
Split off so that no part of the suite nears its time limit (``parts.json``)."""

from __future__ import annotations

import json
import time

import pytest

from contract.test_withdraw_never_opens import HAS, RECORD, _discord, _since
from contract.test_withdraw_under_multiplexing import ANOTHER_ROLE, _administrator, gateway, root  # noqa: F401  (fixture)
from contract.test_without_plugin import GUILD, OP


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
    """An older version of the plugin ran in it. It ended by itself, or its process was ended: a while ago, or just now. The role
    that is not the last one goes then; of the last one, ``test_withdraw_next_start.py``."""
    _discord(root, allow_all_users=True)
    assert GUILD in gateway(root, "paused_outside", NOT_NAMED="1")["roles"]
    _discord(root, beside=ANOTHER_ROLE, allow_all_users=True)
    out = gateway(root, "once_it_is_over", NO_RECORD="1", **ended)
    assert out["said"].startswith("paused" if ended else "refused:") and (GUILD in out["roles"]) is not bool(ended), out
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


@pytest.mark.parametrize("ended", ["by itself", "with the machine"])
def test_a_gateway_that_stopped_is_over_also_after_the_machine_was_started_anew(root, ended):  # noqa: F811
    """What it wrote as it stopped says so; of one that went down with the machine, nothing does until one is started."""
    _discord(root)
    assert GUILD in gateway(root, "paused_outside", NOT_NAMED="1", **({"STOPS": "1"} if "itself" in ended else {}))["roles"]
    record = json.loads((root / RECORD).read_text(encoding="utf-8"))
    (root / RECORD).write_text(json.dumps({**record, "system": "another start"}), encoding="utf-8")
    out = gateway(root, "once_it_is_over")
    assert out["said"].startswith("paused" if "itself" in ended else "refused:"), out
    assert "itself" in ended or "start the gateway" in out["said"] and "by hand" in out["said"], out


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
