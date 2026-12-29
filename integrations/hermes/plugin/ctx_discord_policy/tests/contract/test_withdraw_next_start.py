"""Whom the gateway that starts next lets in once the last role is out, where none runs with the bot: that is for what it is
started with to say, and a service or a container gives it an environment no command line sees. The last gateway wrote down what
it was started with. What that record does not say is not known, and "not known" never means that nobody would get in.

Each form of allow-all is one gateway's start and stop; then every state of its record, with a gateway of Hermes' dashboard beside
it and without one. What is asked is what a pause asks. What is right is what the next gateway does, started as the last one was."""

from __future__ import annotations

import json
import os
import shutil
from pathlib import Path

import pytest
from fakes import another_gateway
from fakes.hermes_homes import edit_config

from contract.test_withdraw_never_opens import RECORD, _discord
from contract.test_withdraw_under_multiplexing import ANOTHER_ROLE, _administrator, gateway, root  # noqa: F401  (fixture)
from contract.test_without_plugin import GUILD, OP

EVERYBODY = {"EVERYBODY": "true"}
# discord: in config.yaml, .env, the environment of the service, what is written once the gateway has stopped
FORMS = {
    "config.yaml": (dict(allow_all_users=True), "", {}, None),
    "the service": ({}, "", {"DISCORD_ALLOW_ALL_USERS": "true"}, None),
    "a ${NAME} of the service": (dict(allow_all_users="${EVERYBODY}"), "", EVERYBODY, None),
    "a ${NAME} of the service, named since": ({}, "", EVERYBODY, dict(allow_all_users="${EVERYBODY}")),
    "a ${NAME} of the service in .env": ({}, "DISCORD_ALLOW_ALL_USERS=${EVERYBODY}\n", EVERYBODY, None),
    "a ${NAME} of the service in .env, saved with a byte order mark": ({}, "\ufeffDISCORD_ALLOW_ALL_USERS=${EVERYBODY}\n", EVERYBODY, None),
    "a ${NAME} of the service in .env, which sets it for who has it not": (
        {}, "EVERYBODY=${EVERYBODY:-no}\nDISCORD_ALLOW_ALL_USERS=${EVERYBODY}\n", EVERYBODY, None),
    "a ${NAME} of the service in .env, by a name it sets twice": (
        {}, "A=${EVERYBODY}\nDISCORD_ALLOW_ALL_USERS=${A}\nA=no\n", EVERYBODY, None),
    "nowhere": ({}, "", {}, None),
}
SAYS = {"as it was written": lambda told: None, "null": lambda told: told.update(given=None), "nothing": lambda told: told.pop("given"),
        "none": None}
BY_WHOM = "everyone in by"
START = "tart the gateway: once its bot is connected"


def _asked(root: Path) -> str:  # noqa: F811
    """Why the member role is not to be taken out, "" where it may go."""
    from dsp import hermes_api
    from dsp.managed import admission

    doc = hermes_api.read_config_raw(root)
    doc["discord"]["allowed_roles"].remove(GUILD)
    return admission.ask(root, doc).opens or ""


def _next_start(root: Path, environment: dict) -> bool:  # noqa: F811
    """Whether the gateway that starts next lets a stranger in, once the role is out."""
    now = (root / "config.yaml").read_bytes()
    edit_config(root, lambda doc: doc["discord"]["allowed_roles"].remove(GUILD))
    kept = {name: (root / name).read_bytes() for name in (RECORD, "gateway_state.json")}
    stranger = gateway(root, "comes_in", **environment)["stranger"]
    (root / "config.yaml").write_bytes(now)
    for name, content in kept.items():
        (root / name).write_bytes(content)
    return stranger


def _ran(root: Path, environment: dict) -> None:  # noqa: F811
    """A gateway with the bot, started by its service, as long as it takes to write its record; then its process ends."""
    (root / "gateway.pid").unlink(missing_ok=True)          # of one whose process was ended: Hermes' start clears it away
    assert GUILD in gateway(root, "paused_outside", NOT_NAMED="1", **environment)["roles"]


@pytest.mark.parametrize("form", list(FORMS))
def test_the_last_role_goes_only_where_the_next_start_is_known_to_let_nobody_in(root, form):  # noqa: F811
    keys, dotenv, environment, since = FORMS[form]
    _discord(root, **keys)
    (root / ".env").write_text(dotenv, encoding="utf-8")
    _ran(root, environment)
    if since:
        _discord(root, **since)
    opens, record = _next_start(root, environment), json.loads((root / RECORD).read_text(encoding="utf-8"))
    assert opens is (form != "nowhere")
    states = {}
    for dashboard in (False, True):
        other = another_gateway.start(root, "--sessions-only") if dashboard else None
        for says, change in SAYS.items():
            if dashboard and says in ("null", "nothing"):   # read in the same way as without one
                continue
            told = json.loads(json.dumps(record))
            if change is None:
                (root / RECORD).unlink()
                if other is None:                           # as it leaves Hermes' files where it is stopped
                    from gateway.status import write_runtime_status

                    write_runtime_status(gateway_state="stopped")
                    (root / "gateway.pid").unlink(missing_ok=True)
            else:
                change(told)
                (root / RECORD).write_text(json.dumps(told), encoding="utf-8")
            states[dashboard, says] = _asked(root)
        if other is not None:
            other.kill()
            other.wait()
    print(json.dumps({f"{form} | {says} | {'dashboard' if dashboard else 'alone'}": said[:160] for (dashboard, says), said in states.items()}))
    here = "was started with EVERYBODY" if "NAME" in form else BY_WHOM
    for (dashboard, says), said in states.items():
        if says == "as it was written" and since is None:
            assert (here in said) if opens else said == "", (dashboard, says, said)
        else:
            assert (BY_WHOM if form == "config.yaml" else START) in said, (dashboard, says, said)
    if form == "config.yaml":
        return
    _ran(root, environment)                                 # the way out each of them names: from then on it is known
    assert (here in _asked(root)) if opens else _asked(root) == ""
    if "NAME" in form:                                      # and the one of this
        assert BY_WHOM in gateway(root, "once_it_is_over", **environment)["said"]


@pytest.mark.parametrize("folder", ["of its service", "of its service, and nobody gets in by it", "that is another one here",
                                    "that is not there here", "that cannot be looked at here", "that only this process has"])
def test_the_administrators_folder_the_last_gateway_went_by_counts(root, tmp_path, monkeypatch, folder):  # noqa: F811
    """Only the service names it, or only the gateway may look at it. Hermes calls both none, on the command line."""
    _discord(root)
    (tmp_path / "above").mkdir()
    named = _administrator(tmp_path / "above" / "managed", "{}\n" if "nobody" in folder or "only this" in folder
                           else "discord:\n  allow_all_users: true\n")
    _ran(root, {} if "only this" in folder else named)
    managed = Path(named["HERMES_MANAGED_DIR"])
    if "only this" in folder:
        (managed / "config.yaml").write_text(f"discord:\n  allow_from: ['{OP}']\n", encoding="utf-8")
        _discord(root, allow_all_users=True)
        monkeypatch.setenv("HERMES_MANAGED_DIR", str(managed))
    if "here" in folder:
        managed.rename(tmp_path / "elsewhere")
        if "another" in folder:
            shutil.copytree(tmp_path / "elsewhere", managed)
        elif "looked at" in folder:
            (tmp_path / "elsewhere").rename(managed)
            managed.parent.chmod(0)
            if os.access(managed, os.F_OK):
                pytest.skip("this user may look at everything")
    said = _asked(root)
    managed.parent.chmod(0o755)
    if "nobody" in folder:
        assert said == ""
    else:
        assert ("as its user" if "here" in folder else BY_WHOM) in said, said


@pytest.mark.parametrize("left", ["another role", "a user", "nobody"])
def test_without_a_record_only_the_last_role_stays_until_a_gateway_ran_or_it_goes_by_hand(root, left):  # noqa: F811
    """As after an update from a version that wrote none, with the gateway stopped. Another role keeps everybody else out,
    whatever the next one is started with; a user does not, whom its environment or an administrator can take off the list."""
    _discord(root, **({"allow_from": [OP]} if left == "a user" else {}), beside=ANOTHER_ROLE if left == "another role" else None)
    _ran(root, {})
    out = gateway(root, "once_it_is_over", NO_RECORD="1", STOPPED="1")
    if left == "another role":
        assert out["said"].startswith("paused") and out["roles"] == [ANOTHER_ROLE], out
        return
    assert out["roles"] == [GUILD] and "left no record" in out["said"] and START in out["said"] and "by hand" in out["said"], out
    if left == "a user":
        _ran(root, {})
    else:
        edit_config(root, lambda doc: doc["discord"].update(allowed_roles=[]))
    out = gateway(root, "once_it_is_over")
    assert out["said"].startswith("paused") and out["roles"] == [], out
