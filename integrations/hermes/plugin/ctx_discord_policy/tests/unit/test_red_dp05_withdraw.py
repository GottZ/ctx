"""DP-05 (red until the wave lands): the plugin withdraws a server's admission by itself when its member
profile loses the second line (its ``config.yaml`` missing or unreadable, the plugin not installed or not enabled
there). Contract: ``dsp/managed/withdraw.py`` (``run``, ``lost_second_line``, ``skip``, ``notice``, ``nudge``,
``start``, ``stop``), ``apply.write_default`` (one write of the default profile from a fresh read, with a signature
comparison before Hermes' ``atomic_config_replace``), the ledger keys ``withdrawn`` and ``armed_after``
(``ledger.withdrawn``, ``ledger.armed``), the setting ``withdraw_on_lost_second_line`` (default on). ``skip`` is
decided by the running gateway, never by the ledger; the tests replace ``withdraw.skip``, ``withdraw.run`` and
``withdraw.nudge`` by module name, so callers reach them through the module.
"""

from __future__ import annotations

import threading
import time
from types import SimpleNamespace

import pytest
import yaml
from fakes.hermes_homes import install_plugin
from fakes.managed_world import member_profile_config
from unit.test_manage import BOT, CHAN, GUILD, OP, ROLE, admitted, free, roles, world  # noqa: F401  (fixture)

import dsp
from dsp import hermes_api, manage
from dsp.managed import apply as apply_mod
from dsp.managed import ledger, withdraw
from dsp.managed.reconcile import Change

pytestmark = pytest.mark.red("DP-05")


@pytest.fixture
def armed(world):
    """A server whose members are let in through a member profile that carries the plugin's copy, after an apply of
    this plugin version (its conversation channel let in too)."""
    install_plugin(world.home("members") / "plugins" / "ctx_discord_policy")
    admitted(world)
    manage.set_channels(BOT, GUILD, by=OP, conversation=[CHAN], root=world.root)
    assert ROLE in roles(world) and CHAN in free(world)
    return world


def _ledger(world) -> dict:
    return ledger.load(hermes_api.plugin_data_dir(world.root))


def test_a_member_profile_that_loses_its_config_is_withdrawn_by_the_next_check(armed):
    world = armed
    assert withdraw.run(world.root).withdrawn == []              # negative: an intact profile withdraws nothing
    (world.home("members") / "config.yaml").unlink()
    report = withdraw.run(world.root)
    assert ROLE not in roles(world) and CHAN not in free(world), "the server's admission stays in Hermes' allowlist"
    assert [w.guild_id for w in report.withdrawn] == [GUILD] and report.written
    assert GUILD in ledger.withdrawn(_ledger(world))
    # negative: only the plugin's own entries of that server go (the allowlist's foreign role stays)
    assert "999" in roles(world)
    # once the profile passes again, the next apply lets the members in again and the record goes
    world.make_profile("members", member_profile_config())
    manage.reconcile(BOT, root=world.root)
    assert ROLE in roles(world) and GUILD not in ledger.withdrawn(_ledger(world))


def test_the_operators_get_one_message_per_check_naming_every_server_withdrawn(armed):
    world = armed
    assert withdraw.notice(withdraw.WithdrawReport()) is None              # negative: nothing withdrawn, no text
    (world.home("members") / "config.yaml").unlink()
    text = withdraw.notice(withdraw.run(world.root))
    assert text and GUILD in text and "members" in text, text


def test_nothing_is_written_while_the_setting_is_off_or_hermes_is_package_managed(armed):
    world = armed
    (world.home("members") / "config.yaml").unlink()
    cfg = world.read("default")
    settings = cfg["plugins"]["entries"]["ctx_discord_policy"]["settings"]
    settings[withdraw.SETTING] = False
    world.write("default", cfg)
    assert withdraw.run(world.root).withdrawn == [] and ROLE in roles(world)
    settings[withdraw.SETTING] = True
    world.write("default", cfg)
    world.managed = "nix"
    report = withdraw.run(world.root)
    assert not report.written and ROLE in roles(world) and GUILD in report.skipped, report
    world.managed = None
    assert [w.guild_id for w in withdraw.run(world.root).withdrawn] == [GUILD]


def test_the_plugins_copy_missing_withdraws_and_an_ordinary_finding_does_not(armed):
    world = armed
    hooks = world.home("members") / "hooks" / "audit"
    hooks.mkdir(parents=True)
    (hooks / "HOOK.yaml").write_text("name: audit\n", encoding="utf-8")   # an ordinary finding of the check
    assert withdraw.lost_second_line("members", world.root) is None
    assert withdraw.run(world.root).withdrawn == [] and ROLE in roles(world)
    doc = world.read("members")
    doc["plugins"]["enabled"] = []                                        # the plugin's copy no longer runs there
    world.write("members", doc)
    assert withdraw.lost_second_line("members", world.root)
    withdraw.run(world.root)
    assert ROLE not in roles(world)


def test_nothing_is_withdrawn_before_an_apply_of_this_version_has_completed(armed):
    world = armed
    led = _ledger(world)
    led[ledger.ARMED_AFTER] = {"version": "0.0.0", "at": 1.0}             # the last apply was an older version's
    ledger.save(hermes_api.plugin_data_dir(world.root), led)
    config = world.home("members") / "config.yaml"
    kept = config.read_text(encoding="utf-8")
    config.unlink()
    report = withdraw.run(world.root)
    assert report.withdrawn == [] and not report.armed and ROLE in roles(world)
    config.write_text(kept, encoding="utf-8")
    manage.reconcile(BOT, root=world.root)                                # an apply of this version completes
    assert ledger.armed(_ledger(world), dsp.__version__)
    config.unlink()
    assert [w.guild_id for w in withdraw.run(world.root).withdrawn] == [GUILD]


def test_a_server_the_running_gateway_governs_is_left_to_it_and_the_ledger_does_not_decide(armed, monkeypatch):
    world = armed
    (world.home("members") / "config.yaml").unlink()
    monkeypatch.setattr(withdraw, "skip", lambda guild_id, root=None: True)
    report = withdraw.run(world.root)
    assert report.withdrawn == [] and GUILD in report.skipped and ROLE in roles(world)
    # a server the ledger records as moved to Hermes' access groups while the running gateway does not govern it
    # (an old gateway, or not restarted yet) is withdrawn all the same
    led = _ledger(world)
    led["native"] = {GUILD: {"at": 1.0, "by": OP, "state_before": "active"}}
    ledger.save(hermes_api.plugin_data_dir(world.root), led)
    monkeypatch.setattr(withdraw, "skip", lambda guild_id, root=None: False)
    withdraw.run(world.root)
    assert ROLE not in roles(world)


def test_the_default_profiles_writer_does_not_write_back_over_a_change_made_since_its_read(world, monkeypatch):
    read = hermes_api.read_config_raw
    reads = []

    def read_then_someone_writes(home):
        doc = read(home)
        reads.append(str(home))
        if len(reads) == 1:                     # `hermes config set` lands between the writer's read and its replace
            other = read(home)
            other.setdefault("display", {})["skin"] = "mono"
            (world.root / "config.yaml").write_text(yaml.safe_dump(other), encoding="utf-8")
        return doc

    monkeypatch.setattr(hermes_api, "read_config_raw", read_then_someone_writes)

    def edit(doc):
        doc.setdefault("discord", {})["allowed_roles"] = []
        return [Change("default", "discord.allowed_roles", "remove", before=["999"])]

    result = apply_mod.write_default(world.root, edit)
    final = world.read("default")
    assert (final.get("display") or {}).get("skin") == "mono", "the change made since the read was written back over"
    assert final["discord"]["allowed_roles"] == [] and result.written and result.attempts == 2
    # negative: with nothing in between, one read and one write
    monkeypatch.setattr(hermes_api, "read_config_raw", read)
    assert apply_mod.write_default(world.root, lambda doc: []).written is False


def test_the_bot_connecting_asks_for_a_check(world, monkeypatch):
    """A trigger: the platform handler, when the default profile's bot connects."""
    from dsp import register
    from dsp.instance import Instance

    asked = []
    monkeypatch.setattr(withdraw, "nudge", lambda root=None, guild_id=None: asked.append((str(root), guild_id)))
    monkeypatch.setattr(manage, "record_bot", lambda *a: None)
    monkeypatch.setattr("dsp.discord_side.listener.install", lambda *a: None)
    monkeypatch.setattr("dsp.snapshot.install", lambda *a: None)
    monkeypatch.setattr("dsp.ui.commands.install", lambda *a: None)
    started = []
    monkeypatch.setattr(withdraw, "start", lambda root=None, interval=None: started.append(str(root)))
    instance = Instance(plugin_id="ctx_discord_policy", profile="default", home=world.root, root=world.root)
    register.platform_handler(instance)(SimpleNamespace(application_id=int(BOT)), object())
    assert asked and asked[0][0] == str(world.root), asked
    assert started == [str(world.root)], started                         # the bot profile's timer


def test_the_timer_checks_without_any_message_and_off_the_calling_thread(world, monkeypatch):
    calls = []
    monkeypatch.setattr(withdraw, "run", lambda root=None, **kw: calls.append(threading.current_thread()) or
                        withdraw.WithdrawReport())
    withdraw.start(world.root, interval=0.05)
    try:
        deadline = time.monotonic() + 2.0
        while len(calls) < 2 and time.monotonic() < deadline:
            time.sleep(0.02)
        withdraw.start(world.root, interval=0.05)                            # a second start keeps the one timer
    finally:
        withdraw.stop(world.root)
    assert len(calls) >= 2, f"{len(calls)} checks in two seconds at an interval of 0.05 s"
    assert all(t is not threading.current_thread() for t in calls)
