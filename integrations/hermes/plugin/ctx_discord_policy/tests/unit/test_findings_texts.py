"""4.2.6: a finding names its cause and the remedy that fits it, and the dry run judges as the apply will (#738 points
3 and 4).

Point 3 (the review of 4.2.5, executed on main): the dry run, the preview of ``/policy`` and the choice of a member
profile judge the file an apply is about to write; 4.2.5 dropped a left-core feature the Discord row names there, also
where Hermes counts the profile as using it for a second reason, and passed what the apply's check of the written file
keeps out. Point 4 (executed on Hermes main): (a) a member profile whose ``config.yaml`` holds two keys of one mapping
that read as one text was named as a file missing or unreadable, plus "not in plugins.enabled", while Hermes reads the
file and the plugin is enabled there; (b), the copies of ``config.yaml`` Hermes never loads, is in
``test_whole_reads.py``; (c) ``.op.env`` with ``OP_SERVICE_ACCOUNT_TOKEN`` (Hermes' own 1Password path) was named without the operator's entry
that allows the name.
"""

from __future__ import annotations

import pytest
from unit.test_manage import BOT, GUILD, OP, ROLE, world  # noqa: F401  (fixture)

from dsp import hermes_api, manage
from dsp.managed import restricted


def test_two_keys_that_read_as_one_are_named_as_such_and_not_as_a_plugin_left_out(world):
    """(a) The check names the two keys and says Hermes reads the file; it does not add that the plugin is not
    enabled, which it cannot know from a file it does not take. Red on 4.2.5: "missing or cannot be read" and "not
    in its plugins.enabled"."""
    path = world.home("members") / "config.yaml"
    path.write_text(path.read_text(encoding="utf-8") + "x_collision:\n  1: a\n  '1': b\n", encoding="utf-8")
    problems = restricted.check("members", world.root).problems
    assert any("two keys of one mapping read as '1'" in p and "Hermes reads the file" in p for p in problems), problems
    assert not any("plugins.enabled" in p or "is missing" in p for p in problems), problems


def test_a_missing_config_is_still_named_with_the_plugin_left_out(world):
    """A member profile without ``config.yaml`` has no plugin list either: both findings stay. Holds on 4.2.5 too."""
    (world.home("members") / "config.yaml").unlink()
    problems = restricted.check("members", world.root).problems
    assert any("missing or cannot be read" in p for p in problems), problems
    assert any("not in its plugins.enabled" in p for p in problems), problems


def test_a_name_of_op_env_is_named_with_the_entry_that_allows_it(world):
    """(c) ``.op.env`` with ``OP_SERVICE_ACCOUNT_TOKEN`` (Hermes' 1Password path): the finding names the operator's
    entry, and the entry lets the profile pass. Red on 4.2.5: the entry was not named."""
    home = world.home("members")
    (home / ".op.env").write_text("OP_SERVICE_ACCOUNT_TOKEN=ops_x\n", encoding="utf-8")
    problems = restricted.check("members", world.root).problems
    assert any(p.startswith("its .op.env sets OP_SERVICE_ACCOUNT_TOKEN") and "env:OP_SERVICE_ACCOUNT_TOKEN" in p
               and "member_profile_keys" in p for p in problems), problems
    assert restricted.check("members", world.root, unlocked=("env:OP_SERVICE_ACCOUNT_TOKEN",)).ok


# ── point 3: the dry run judges as the apply will ──────────────────────────────────────────────────────────────

def _spotify(monkeypatch):
    """Hermes' left-core reading (stood in for): Spotify is in use where the home's Discord row names ``spotify`` or
    its ``auth.json`` holds a Spotify login."""
    def installs(home):
        config = hermes_api.read_config_plain(home) or {}
        row = (config.get("platform_toolsets") or {}).get("discord") or []
        login = (home / "auth.json").is_file() and "spotify" in (home / "auth.json").read_text(encoding="utf-8")
        return [("spotify", "Spotify")] if "spotify" in row or login else []
    monkeypatch.setattr(hermes_api, "left_core_installs", installs)


def _row(world, row):
    config = world.read("members")
    config["platform_toolsets"]["discord"] = row
    world.write("members", config)


@pytest.mark.parametrize("login", [False, True])
def test_the_dry_run_judges_the_discord_row_as_the_apply_will(world, monkeypatch, login):
    """Point 3: with the row alone, the dry run and the choice pass the profile (the apply repairs the row); with a
    login beside it they fail it, as the apply's check of the written file does. Red on 4.2.5: with the login both
    passed."""
    _spotify(monkeypatch)
    manage.activate(BOT, GUILD, by=OP, member_role=ROLE, members_profile="members", root=world.root)
    _row(world, ["spotify"])
    if login:
        (world.home("members") / "auth.json").write_text('{"providers": {"spotify": {"access_token": "t"}}}',
                                                         encoding="utf-8")
    report = manage.reconcile(BOT, root=world.root, dry_run=True)
    chosen = restricted.check("members", world.root, prepared=True)
    assert report.checks["members"].ok is not login, report.checks["members"].problems
    assert chosen.ok is not login, chosen.problems
    if login:
        spotify = [p for p in chosen.problems if "Spotify" in p]
        assert len(spotify) == 1 and spotify[0].endswith("for another reason"), chosen.problems
    on_disk = restricted.check("members", world.root).problems           # check-profile: the home as it is
    assert any("apply writes the plugin's own list there first" in p for p in on_disk) or login, on_disk
