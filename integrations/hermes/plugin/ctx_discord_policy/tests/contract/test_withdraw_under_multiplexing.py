"""What the plugin reads from the environment holds in a gateway that serves several profiles, which is every gateway
with a member profile (``multiplexed_gateway.py``: Hermes' own start, in a process of its own).

There Hermes answers for an allowlist variable only inside a profile's scope. The plugin's timer has none (up to 4.2.13
it failed there, so a member profile that lost its second line kept its members), a hook runs in the scope of the profile
the message went to, and the scope of the bot's profile holds what Hermes itself exported from ``config.yaml``: the member
role the plugin wrote there is no ``DISCORD_ALLOWED_ROLES`` the operator set."""

from __future__ import annotations

import json
import os
import subprocess
import sys
from pathlib import Path

import pytest
from fakes.hermes_homes import edit_config, install_plugin

from contract.test_with_plugin import _enable, _store_activate
from contract.test_without_plugin import GUILD, OP, build_world

GATEWAY = Path(__file__).resolve().parent / "multiplexed_gateway.py"
PLACES = {"own thread", "bot's profile", "member profile"}
ANOTHER_ROLE = "930000000000000077"


@pytest.fixture
def root(hermes, tmp_path, monkeypatch) -> Path:
    world = build_world(hermes, tmp_path, monkeypatch)
    _store_activate(world)
    members = world.root / "profiles" / "members"
    install_plugin(members / "plugins" / "ctx_discord_policy")
    _enable(members)
    return world.root


def gateway(root: Path, case: str, **started_with: str) -> dict:
    # not what Hermes' loader left in this process: a gateway starts without it
    env = {k: v for k, v in os.environ.items() if not k.startswith(("DISCORD_", "GATEWAY_", "HERMES_BRIDGED_"))}
    done = subprocess.run([sys.executable, str(GATEWAY), str(root), case],
                          env={**env, "HERMES_HOME": str(root), **started_with}, capture_output=True, text=True, timeout=180, cwd=os.environ["HERMES_SRC"])
    assert done.returncode == 0, done.stderr[-3000:]
    out = json.loads(done.stdout.strip().splitlines()[-1])
    assert out.pop("multiplexes") is ("ALONE" not in started_with)
    return out


def test_the_timer_takes_the_members_of_a_lost_profile_out(root):
    out = gateway(root, "lost")
    assert out["before"] is True                                    # negative: let in while the profile was whole
    assert out["roles"] == [] and out["after"] is False, out
    assert out["operator"] is True
    assert out["withdrawn"] == [GUILD] and out["let_in"] == []
    assert len(out["told"]) == 1 and "I took the members of 1 server out" in out["told"][0], out["told"]
    assert any(line.strip().startswith(f"server {GUILD}: taken out") for line in out["status"]), out["status"]


def test_a_role_the_operator_set_in_the_environment_is_named_and_not_called_taken_out(root):
    (root / ".env").write_text(f"DISCORD_ALLOWED_ROLES={GUILD}\n", encoding="utf-8")
    out = gateway(root, "lost")
    assert out["withdrawn"] == [] and out["let_in"] == [GUILD], out
    assert len(out["told"]) == 1 and "DISCORD_ALLOWED_ROLES" in out["told"][0], out["told"]


def _administrator(folder: Path, text: str) -> dict:
    """The environment of a gateway whose administrator manages ``text`` of every profile's configuration."""
    folder.mkdir()
    (folder / "config.yaml").write_text(text, encoding="utf-8")
    return {"HERMES_MANAGED_DIR": str(folder)}


def test_a_role_the_administrator_sets_is_named_and_not_called_taken_out(root, tmp_path):
    """Hermes lays the administrator's list over the profile's: the role is let in whatever config.yaml says."""
    out = gateway(root, "lost", **_administrator(tmp_path / "managed", f"discord:\n  allowed_roles: ['{GUILD}']\n"))
    assert out["after"] is True and out["withdrawn"] == [] and out["let_in"] == [GUILD], out
    assert len(out["told"]) == 1 and "the administrator's configuration" in out["told"][0], out["told"]


def _open_without_a_list(root: Path, value) -> None:
    """Everybody is let in as soon as neither a user nor a role is on a list."""
    def edit(doc):
        doc["discord"].pop("allow_from")
        if value is not None:
            doc["discord"]["allow_all_users"] = value
    edit_config(root, edit)


@pytest.mark.parametrize("where", ["config.yaml", "a ${VAR}", "the administrator"])
def test_the_last_role_stays_where_everybody_would_be_let_in_without_it(root, tmp_path, where):
    _open_without_a_list(root, {"config.yaml": True, "a ${VAR}": "${EVERYBODY}"}.get(where))
    env = {}
    if where == "a ${VAR}":
        (root / ".env").write_text("EVERYBODY=true\n", encoding="utf-8")
    elif where == "the administrator":
        env = _administrator(tmp_path / "managed", "discord:\n  allow_all_users: true\n")
    out = gateway(root, "lost", **env)
    assert out["roles"] == [GUILD] and out["withdrawn"] == [], out
    assert len(out["told"]) == 1 and "lets everyone in" in out["told"][0], out["told"]


def test_pausing_the_last_server_from_the_gateway_does_not_let_everybody_in(root):
    """Red on 4.2.13: the role Hermes had exported counted as one that stays on the list."""
    _open_without_a_list(root, True)
    out = gateway(root, "paused")
    assert out["roles"] == [GUILD] and "let everyone in" in out["said"], out


def test_a_variable_reads_the_same_wherever_the_plugin_asks(root):
    (root / ".env").write_text(f"DISCORD_ALLOWED_ROLES={ANOTHER_ROLE}\n", encoding="utf-8")
    (root / "profiles" / "members" / ".env").write_text("DISCORD_ALLOWED_ROLES=1\nDISCORD_ALLOWED_USERS=2\n",
                                                        encoding="utf-8")
    out = gateway(root, "reads")
    assert set(out) == PLACES
    for place, values in out.items():
        assert values == {"bot's": {"DISCORD_ALLOWED_ROLES": ANOTHER_ROLE},
                          "members'": {"DISCORD_ALLOWED_ROLES": "1", "DISCORD_ALLOWED_USERS": "2"}}, place


def test_what_hermes_exported_from_the_configuration_is_no_variable_the_operator_set(root):
    """A gateway started with ``DISCORD_ALLOW_BOTS`` (a container's or a service's environment) by one that had exported
    the member role from config.yaml: the first is the operator's, for the bot's profile alone. The role is once the
    operator writes it into ``.env``."""
    from gateway.bridged_env import BRIDGED_ENV_MARKER_PREFIX, bridged_env_digest

    out = gateway(root, "started_with", DISCORD_ALLOW_BOTS="all", DISCORD_ALLOWED_ROLES=GUILD,
                  **{BRIDGED_ENV_MARKER_PREFIX + "DISCORD_ALLOWED_ROLES": bridged_env_digest(GUILD)})
    assert out["here"] == {place: {"bot's": {"DISCORD_ALLOW_BOTS": "all"}, "members'": {}} for place in PLACES}
    assert out["from outside"] == {"DISCORD_ALLOW_BOTS": "all"}
    assert out["written since"] == {"DISCORD_ALLOW_BOTS": "all", "DISCORD_ALLOWED_ROLES": GUILD}


def test_an_apply_inside_the_gateway_keeps_the_members_it_let_in(root):
    edit_config(root, lambda doc: doc.setdefault("plugins", {}).update(
        entries={"ctx_discord_policy": {"settings": {"operators": [OP]}}}))
    assert gateway(root, "applies") == {"admitted": [GUILD], "pending": {}}
