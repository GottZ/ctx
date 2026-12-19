"""4.2.6: what follows from 4.2.5's order of an apply, which writes the member profiles before it decides anything
(#738 points 8, 9 and 10).

8. An action's success text claimed what the run had not done (``/policy`` → Apply configuration hid the problems).
9. A refusal after the member profiles were written said nothing of them.
10. A write of Hermes' that raises after it replaced the file dropped the ledger's claim to what is on disk.
"""

from __future__ import annotations

import pytest
from unit.test_manage import BOT, GUILD, OP, ROLE, roles, world  # noqa: F401  (fixture)

from dsp import hermes_api, manage


def test_a_refusal_after_the_member_profiles_are_written_names_them(world, monkeypatch):
    """Point 9: a key of the default profile set in two places refuses the run after step 1b wrote the member
    profile; the refusal says the member profile was written and stays. Red on 4.2.5: it did not."""
    from dsp.managed.apply import Refused

    manage.activate(BOT, GUILD, by=OP, member_role=ROLE, members_profile="members", root=world.root)
    monkeypatch.setattr(hermes_api, "skill_names", lambda home: frozenset({"fresh-skill"}))
    config = world.read("default")
    config.setdefault("platforms", {}).setdefault("discord", {}).setdefault("extra", {})["allowed_roles"] = ["1"]
    config.setdefault("discord", {})["allowed_roles"] = ["2"]
    world.write("default", config)
    with pytest.raises(Refused) as refused:
        manage.reconcile(BOT, root=world.root)
    assert "fresh-skill" in (world.read("members").get("skills") or {}).get("disabled", [])      # written in step 1b
    text = "; ".join(refused.value.problems)
    assert "set in 2 places" in text and "the default profile is not written" in text, text
    assert "member profile 'members' was written before" in text, text


def test_a_write_that_raises_after_it_replaced_the_file_keeps_the_claim(world, monkeypatch):
    """Point 10: Hermes' writer copies the file in place where a rename cannot be used, and its cleanup can raise
    after that (``utils/files.py:_copy_fallback``, 0.23.2, 1.0.6 and main): the file holds the plugin's values, and the
    ledger keeps its claim to them, so ``release`` gives them back. A write that raises before it changed the file
    claims nothing (the test of 4.2.5 beside it). Red on 4.2.5: the claim was dropped."""
    from dsp.managed import ledger

    manage.activate(BOT, GUILD, by=OP, member_role=ROLE, members_profile="members", root=world.root)
    world.restart()
    manage.finish(BOT, GUILD, by=OP, root=world.root)
    monkeypatch.setattr(hermes_api, "skill_names", lambda home: frozenset({"fresh-skill"}))
    real = hermes_api.write_config_raw

    def write(home, document):
        real(home, document)
        if home == world.home("members"):
            raise hermes_api.ConfigNotWritable(f"{home}/config.yaml: [Errno 16] cleanup after the copy failed")
    monkeypatch.setattr(hermes_api, "write_config_raw", write)
    report = manage.reconcile(BOT, root=world.root)
    assert not report.checks["members"].ok and ROLE not in roles(world)
    assert "fresh-skill" in (world.read("members").get("skills") or {}).get("disabled", [])      # on disk
    record = (ledger.load(hermes_api.plugin_data_dir(world.root)).get("files") or {}).get("members") or {}
    assert "fresh-skill" in str(record.get("lists")), record


def test_apply_configuration_in_policy_names_what_the_run_did_not_do(monkeypatch):
    """Point 8, as a class: ``/policy`` → Apply configuration said "written" with every report, also one whose member
    profile could not be written (the run goes on past it since 4.2.5). Red on 4.2.5: the problems were not shown."""
    import asyncio
    import types

    from dsp.managed import apply as apply_mod
    from dsp.ui import panels

    shown: list[str] = []

    class Ctx:
        binding = types.SimpleNamespace(bot_id=BOT, root=None)

        async def run_config(self, setting, job, *, precheck, page):
            return apply_mod.Report(changes=[], problems=["profile 'members': config.yaml was not written as planned"])

        async def show_page(self, page, notice=""):
            shown.append(notice)

    asyncio.run(panels._cfg_apply(Ctx()))
    assert len(shown) == 1 and not shown[0].startswith("✅"), shown
    assert "Not done: profile 'members': config.yaml was not written as planned" in shown[0], shown
