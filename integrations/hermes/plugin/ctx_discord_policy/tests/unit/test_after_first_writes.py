"""What an apply says and records once it wrote a file, though it could not go on (#738, points 8, 9 and 10).

Since 4.2.5 an apply writes the member profiles before it decides anything. So

8. a success text must not claim what the run did not do (a member profile it could not write, the route into it);
9. whatever ends the run after that must say that these files were written;
10. an error of Hermes' writer is no proof that the file is as it was: the plugin's record drops what it claims there
   only where the bytes are the ones from before.
"""

from __future__ import annotations

import asyncio
import types

import pytest
from unit.test_manage import BOT, GUILD, OP, ROLE, roles, world  # noqa: F401  (fixture)

from dsp import hermes_api, manage
from dsp.managed import ledger
from dsp.managed import apply as apply_mod
from dsp.managed.apply import Refused


def _record(world, profile):
    return (ledger.load(hermes_api.plugin_data_dir(world.root)).get("files") or {}).get(profile) or {}


def _disabled(world, profile="members"):
    return (world.read(profile).get("skills") or {}).get("disabled") or []


def _let_in(world):
    manage.activate(BOT, GUILD, by=OP, member_role=ROLE, members_profile="members", root=world.root)
    world.restart()
    manage.finish(BOT, GUILD, by=OP, root=world.root)
    assert ROLE in roles(world)


def _new_skill(monkeypatch):
    """The next apply has something to write into the member profile."""
    monkeypatch.setattr(hermes_api, "skill_names", lambda home: frozenset({"fresh-skill"}))


# ── 9. whatever ends the run names the files it wrote ─────────────────────────────────────────────────────────

def _two_places(world, monkeypatch):
    config = world.read("default")
    config.setdefault("platforms", {}).setdefault("discord", {}).setdefault("extra", {})["allowed_roles"] = ["1"]
    config.setdefault("discord", {})["allowed_roles"] = ["2"]
    world.write("default", config)
    return "set in 2 places"


def _opening(world, monkeypatch):
    from dsp.store import ops

    config = world.read("default")
    config["allow_all_users"] = True
    config["discord"]["allowed_roles"] = [ROLE]          # no list is left once the plugin takes its role out
    config["discord"].pop("allow_from")
    world.write("default", config)
    ops.set_state(manage.store(world.root), BOT, GUILD, "paused", by=OP)       # the store only
    return "would leave Hermes' Discord allowlist without users and roles"


def _default_write_fails(world, monkeypatch):
    world.fail_write = {"default"}
    config = world.read("default")
    config["discord"]["group_allow_admin_from"] = []
    world.write("default", config)
    return "simulated failure"


def _record_fails(world, monkeypatch):
    """The record claims what the run is about to write in the member profiles, and cannot be saved after that."""
    real, saved = ledger.save, []

    def save(folder, data):
        if saved:
            raise ledger.LedgerError("simulated failure")
        saved.append(real(folder, data))
    monkeypatch.setattr(ledger, "save", save)
    config = world.read("default")
    config["discord"]["group_allow_admin_from"] = []
    world.write("default", config)
    return "simulated failure"


@pytest.mark.parametrize("case", [_two_places, _opening, _default_write_fails, _record_fails],
                         ids=lambda c: c.__name__.strip("_"))
def test_what_ends_a_run_after_the_member_profiles_are_written_names_them(world, monkeypatch, case):
    """Red on 4.2.8 in each case: the refusal, or the error, reads as if the run had written nothing."""
    _let_in(world)
    _new_skill(monkeypatch)
    words = case(world, monkeypatch)
    with pytest.raises((Refused, hermes_api.ConfigNotWritable, ledger.LedgerError)) as ended:
        manage.reconcile(BOT, root=world.root)
    assert _disabled(world) == ["fresh-skill"]                                          # written in step 1b
    texts = [str(ended.value)] + (["; ".join(ended.value.problems)] if isinstance(ended.value, Refused) else [])
    for text in texts:
        assert words in text and "written before that, and left so: the config.yaml of profile 'members'" in text, text


def test_a_run_that_wrote_nothing_says_nothing_of_it(world, monkeypatch):
    """The same refusal with every member profile as wished already: no note."""
    _let_in(world)
    _two_places(world, monkeypatch)
    with pytest.raises(Refused) as ended:
        manage.reconcile(BOT, root=world.root)
    assert "written before that" not in str(ended.value), str(ended.value)


# ── 10. an error of the writer is no proof that nothing was written ─────────────────────────────────────────────

def _raising_after(monkeypatch, home, *, writes):
    """Hermes' writer for ``home``: it replaces the file (``writes``) or not, then raises."""
    real = hermes_api.write_config_raw

    def write(target, document):
        if target != home:
            return real(target, document)
        if writes:
            real(target, document)
        raise hermes_api.ConfigNotWritable(f"{home}/config.yaml: [Errno 16] Device or resource busy")
    monkeypatch.setattr(hermes_api, "write_config_raw", write)


@pytest.mark.parametrize("writes", [True, False], ids=["after it replaced the file", "before"])
def test_the_record_keeps_its_claim_unless_the_file_is_as_it_was(world, monkeypatch, writes):
    """Red on 4.2.8 where the file was replaced: the claim was dropped, so ``release`` would never have given back what is
    on disk, and the report still counted a change where there was none."""
    _let_in(world)
    _new_skill(monkeypatch)
    _raising_after(monkeypatch, world.home("members"), writes=writes)
    report = manage.reconcile(BOT, root=world.root)
    assert not report.checks["members"].ok and ROLE not in roles(world)
    assert _disabled(world) == (["fresh-skill"] if writes else [])
    assert ("fresh-skill" in str(_record(world, "members").get("lists"))) is writes, _record(world, "members")
    assert any(c.profile == "members" for c in report.changes) is writes, report.lines()


def test_a_record_of_a_file_that_was_not_there_claims_nothing_when_its_write_fails(world, monkeypatch):
    manage.set_general_profile(BOT, "members", by=OP, root=world.root)
    (world.home("fresh") / "config.yaml").unlink(missing_ok=True)
    before = apply_mod._signature(world.home("fresh"))
    assert before == "missing" and apply_mod._as_it_was(world.home("fresh"), before)
    world.write("fresh", {"model": {"default": "m"}})
    assert not apply_mod._as_it_was(world.home("fresh"), before)
    (world.home("fresh") / "config.yaml").unlink()
    (world.home("fresh") / "config.yaml").mkdir()
    before = apply_mod._signature(world.home("fresh"))
    assert before is None and not apply_mod._as_it_was(world.home("fresh"), before)     # not read, before nor after


@pytest.mark.parametrize("writes", [True, False], ids=["after it replaced the file", "before"])
def test_the_default_profiles_admission_counts_as_given_when_its_file_was_replaced(world, monkeypatch, writes):
    """The same for the file that lets members in: after a failed write that left it changed, the server counts as let
    in, so the timer that takes members out of a profile that lost the plugin watches it. Red on 4.2.8: it did not."""
    manage.activate(BOT, GUILD, by=OP, member_role=ROLE, members_profile="members", root=world.root)
    world.restart()
    _raising_after(monkeypatch, world.root, writes=writes)
    with pytest.raises(hermes_api.ConfigNotWritable):
        manage.finish(BOT, GUILD, by=OP, root=world.root)
    assert (ROLE in roles(world)) is writes
    led = ledger.load(hermes_api.plugin_data_dir(world.root))
    assert (GUILD in ledger.let_in(led)) is writes, led.get("let_in")


# ── 8. a success text claims only what was done ─────────────────────────────────────────────────────────────────

def test_apply_configuration_in_policy_names_what_the_run_did_not_do():
    """``/policy``, Apply configuration, said "written" with every report, also one whose member profile could not be
    written. Red on 4.2.8: the problems were not shown."""
    shown: list[str] = []

    class Ctx:
        binding = types.SimpleNamespace(bot_id=BOT, root=None)

        async def run_config(self, setting, job, *, precheck, page):
            return apply_mod.Report(problems=["profile 'members': config.yaml was not written as planned"])

        async def show_page(self, page, notice=""):
            shown.append(notice)
    from dsp.ui import panels

    asyncio.run(panels._cfg_apply(Ctx()))
    assert len(shown) == 1 and not shown[0].startswith("✅"), shown
    assert "Not done: profile 'members': config.yaml was not written as planned" in shown[0], shown
