"""Taking the members of a lost member profile out never lets everybody in (``multiplexed_gateway.py``: a gateway's own
start, the plugin's timer, and who the connected adapter lets in before and after).

Hermes reads allow-all and the allowed channels only while no user and no role is on its list. The member role can be the
last entry, and what is left without it is for Hermes to say, not for a rule of the plugin: a role's name is no role to it,
``allowed_users`` counts only where ``allow_from`` is not set, a ``${VAR}`` reads what ``.env`` says now, and a user's name
counts for nobody while Discord does not know it. Up to 4.2.14 the plugin went by rules of its own. Each case takes a
gateway's start and two more processes; these are the ways to be wrong, not every setting."""

from __future__ import annotations

import os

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
    _stays(gateway(root, "lost", TOP_LEVEL_SINCE_THE_START="DISCORD_ALLOW_ALL_USERS"))


def test_the_last_role_stays_where_the_administrator_empties_the_users_list(root, tmp_path):  # noqa: F811
    _discord(root, allow_from=[OP], allow_all_users=True)
    out = gateway(root, "lost", **_administrator(tmp_path / "managed", "discord:\n  allow_from: []\n"))
    assert out["stranger after"] is False and out["roles"] == [GUILD] and out["withdrawn"] == [], out


def test_members_whom_an_allowed_channel_lets_in_are_not_called_taken_out(root):  # noqa: F811
    _discord(root, beside="Moderators", allowed_channels=[CHANNEL])
    out = gateway(root, "lost")
    assert out["after"] is True and out["withdrawn"] == [] and "not taken out" in out["told"][0], out


def test_the_last_role_goes_where_a_user_is_left_on_the_list(root):  # noqa: F811
    """Allow-all counts for nobody then: the members are out, and nobody else is in. The user is in ``.env`` alone, and only
    since the gateway started."""
    _discord(root, allow_from="${OPERATORS}", allow_all_users=True)
    out = gateway(root, "lost", WRITTEN_SINCE_THE_START=f"OPERATORS={OP}\n")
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
