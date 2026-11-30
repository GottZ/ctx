"""The configuration manager's writes through Hermes' own writer: foreign entries keep their bytes, the way
back gives the file back, a managed install gets nothing written, a key in two places is refused."""

from __future__ import annotations

import time

import pytest

OP, GUILD, ROLE = "910000000000000001", "920000000000000001", "940000000000000001"

ORIGINAL = """\
# the operator's own notes stay where they are
model:
  default: test-model   # trailing comment
discord:
  allow_from: ['910000000000000001']
  allowed_roles:
    - '940000000000000099'    # a role the operator added by hand
  typing_indicator: true
approvals:
  smart:
    reviewers: 2
profile_routes:
  - name: theirs
    platform: telegram
    chat_id: '5'
    profile: members
platforms:
  discord:
    enabled: true
"""


@pytest.fixture
def root(hermes, tmp_path, monkeypatch):
    root = tmp_path / "root"
    root.mkdir()
    monkeypatch.setenv("HERMES_HOME", str(root))
    for name in ("DISCORD_ALLOWED_ROLES", "DISCORD_HISTORY_BACKFILL", "GATEWAY_MULTIPLEX_PROFILES"):
        monkeypatch.delenv(name, raising=False)
    (root / "config.yaml").write_text(ORIGINAL, encoding="utf-8")
    from hermes_cli.profiles import create_profile

    create_profile("members", no_alias=True, no_skills=True, seed_model=False)
    return root


def _desired(state="active"):
    from dsp.capabilities import Capabilities
    from dsp.managed.desired import Desired, Server

    servers = (Server(GUILD, state, "members", member_roles=(ROLE,)),) if state else ()
    return Desired(operators=(OP,), general_profile="members", servers=servers, caps=Capabilities())


def _start(after: bool):
    from dsp.managed.liveness import GatewayStart

    return GatewayStart(7, time.time() + (60 if after else -60), ("default", "members"))


def test_foreign_entries_keep_their_bytes_and_the_way_back_restores_the_file(root):
    from dsp.managed.apply import apply

    apply(_desired(), root=root, start=_start(False))
    report = apply(_desired(), root=root, start=_start(True))
    assert report.admitted == [GUILD]
    written = (root / "config.yaml").read_text(encoding="utf-8")
    for line in ("# the operator's own notes stay where they are", "default: test-model   # trailing comment",
                 "- '940000000000000099'    # a role the operator added by hand", "  - name: theirs"):
        assert line in written, line
    apply(_desired(state=None), root=root, start=_start(True))          # every server out
    assert (root / "config.yaml").read_text(encoding="utf-8") == ORIGINAL


def test_a_managed_install_gets_nothing_written(root, monkeypatch):
    from hermes_cli import config as hc

    from dsp.managed.apply import Refused, apply

    monkeypatch.setattr(hc, "is_managed", lambda: True)
    with pytest.raises(Refused, match="managed"):
        apply(_desired(), root=root, start=_start(False))
    assert (root / "config.yaml").read_text(encoding="utf-8") == ORIGINAL


def test_a_discord_key_in_two_places_is_refused(root):
    from dsp.managed.apply import Refused, apply

    (root / "config.yaml").write_text(ORIGINAL.replace("    enabled: true\n", "    enabled: true\n    extra:\n"
                                                        "      allowed_roles: ['940000000000000098']\n"),
                                      encoding="utf-8")
    before = (root / "config.yaml").read_text(encoding="utf-8")
    with pytest.raises(Refused, match="2 places"):
        apply(_desired(), root=root, start=_start(False))
    assert (root / "config.yaml").read_text(encoding="utf-8") == before
