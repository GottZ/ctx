"""A5 against Hermes changing its Discord allowlist during the widened admission call: the change stays.

A5 puts a copy of ``_allowed_user_ids`` plus the author on the adapter for one ``_discord_message_admission``
call. Hermes can change its list meanwhile in two ways:

* since 0.23.2 it re-reads ``DISCORD_ALLOWED_USERS`` (``discord.allow_from``) inside that call when the
  profile's config.yaml changed (``_refresh_live_gates``), assigns a new set and records that it has seen the
  edit (tests skipped on a Hermes without live allowlists);
* a pairing revoke (``gateway.pairing._sync_live_adapter_allowlist_remove``) runs ``intersection_update`` on
  the set the adapter holds, from the worker thread of the dashboard's revoke route.

The allowlist path is Hermes' own: the adapter is built from ``load_gateway_config()`` of a real config.yaml,
its lists are derived the way ``connect()`` derives them (set by hand on a Hermes without
``_derive_connect_gates``), the edit is a rewrite of that file and Hermes' change detection picks it up in the
next admission. Stand-ins: the runner (``GatewayRunner.__new__`` with fixed profile resolution), the Discord
client and the messages; the revoke is called where the admission reads the pairing store, the point where
another thread gets to run; Hermes' racy-write digest is kept off (see the fixture).
"""

from __future__ import annotations

import itertools
import os
import sys
import time
from types import SimpleNamespace

import pytest
from fakes.hermes_homes import ANCHOR, PLUGIN, Homes, _evict, load_in

GUILD, OTHER_GUILD, CHANNEL, OTHER_CHANNEL = ("900000000000000100", "900000000000000101", "900000000000000200",
                                              "900000000000000201")
BOT, OPERATOR, MEMBER = "900000000000000300", "900000000000000400", "900000000000000500"
KEPT, REMOVED, ADDED = "900000000000000910", "900000000000000920", "900000000000000930"
GATE_VARS = ("DISCORD_ALLOWED_USERS", "DISCORD_ALLOWED_ROLES", "DISCORD_ALLOW_ALL_USERS", "GATEWAY_ALLOW_ALL_USERS",
             "GATEWAY_ALLOWED_USERS")
_WRITES = itertools.count()


def write_config(home, allow_from) -> None:
    """The profile's config.yaml: the policy's operator and Hermes' Discord allowlist."""
    users = ", ".join(f'"{uid}"' for uid in allow_from)
    path = home / "config.yaml"
    path.write_text(
        f"plugins:\n  enabled: [{PLUGIN}]\n  entries:\n    {PLUGIN}:\n      settings:\n"
        f"        operators: [\"{OPERATOR}\"]\n"
        f"platforms:\n  discord:\n    enabled: true\n"
        f"discord:\n  allow_from: [{users}]\n", encoding="utf-8")
    # Distinct, settled mtimes: Hermes' change detection compares the file's stat signature.
    stamp = time.time_ns() - 10_000_000_000 + next(_WRITES) * 1_000_000
    os.utime(path, ns=(stamp, stamp))


@pytest.fixture
def live(hermes, tmp_path, monkeypatch):
    from plugins.platforms.discord.adapter import DiscordAdapter

    _evict(ANCHOR)
    monkeypatch.setenv("HERMES_HOME", str(tmp_path / "root"))
    for var in GATE_VARS:  # set first, so teardown also removes what Hermes' config load bridges in
        for name in (var, f"HERMES_BRIDGED_{var}"):
            monkeypatch.setenv(name, "")
            monkeypatch.delenv(name)
    from gateway import config_loader

    if hasattr(config_loader, "_BRIDGED_ALLOW_ALL_USERS"):
        monkeypatch.setattr(config_loader, "_BRIDGED_ALLOW_ALL_USERS", False)
    try:
        from utils import files
    except ImportError:  # a Hermes without live allowlists
        files = None
    if hasattr(files, "mtime_is_racy"):
        # Hermes adds a content digest to the config version while the file is younger than its racy-write
        # window and drops it later, which reads as one more edit when the window closes mid-test. Every write
        # here has its own mtime and size, so the stat alone tells the edits apart: keep the version stat-only.
        monkeypatch.setattr(files, "mtime_is_racy", lambda _mtime_ns: False)
    homes = Homes(tmp_path)
    write_config(homes.root, [KEPT, REMOVED])
    import discord
    from gateway.config import GatewayConfig, Platform, load_gateway_config
    from gateway.run import GatewayRunner

    saved = {(cls, name): cls.__dict__.get(name) for cls in (GatewayRunner, DiscordAdapter)
             for name in ("_handle_message", "_is_user_authorized", "_discord_message_admission")}
    load_in(homes.root)
    runner = GatewayRunner.__new__(GatewayRunner)
    runner.config = GatewayConfig(multiplex_profiles=False, profile_routes=[], group_sessions_per_user=True,
                                  thread_sessions_per_user=False)
    runner._resolve_profile_home_for_source = lambda source: homes.root
    runner._profile_name_for_source = lambda source, adapter_profile=None: None
    adapter = DiscordAdapter(load_gateway_config().platforms[Platform.DISCORD])
    adapter.gateway_runner = runner
    bot_user = SimpleNamespace(id=int(BOT), bot=True)
    adapter._client = SimpleNamespace(user=bot_user, application_id=int(BOT))
    if callable(getattr(adapter, "_derive_connect_gates", None)):
        adapter._derive_connect_gates()  # connect()'s gate: the lists, and the config version they came from
    else:
        adapter._allowed_user_ids, adapter._allowed_role_ids = {KEPT, REMOVED}, set()
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    token = set_hermes_home_override(str(homes.root))
    try:
        sys.modules[f"{ANCHOR}.adapt.interventions"].discord_platform_handler(
            SimpleNamespace(application_id=int(BOT)), adapter)
    finally:
        reset_hermes_home_override(token)
    runtime = sys.modules[f"{ANCHOR}.runtime"].RUNTIME
    sys.modules[f"{ANCHOR}.store.ops"].bind(runtime.bots.for_bot(BOT).store, BOT, GUILD, by="cli")
    mids = itertools.count(7700)

    def admit(author_id, guild_id=GUILD):
        """One addressed message through the wrapped admission, as the adapter's on_message calls it."""
        channel_id = CHANNEL if guild_id == GUILD else OTHER_CHANNEL
        guild = SimpleNamespace(id=int(guild_id), name="g")
        message = SimpleNamespace(
            id=next(mids), author=SimpleNamespace(id=int(author_id), bot=False, display_name="m", name="m"),
            guild=guild, channel=SimpleNamespace(id=int(channel_id), type=0, parent_id=None, name="c", guild=guild),
            type=discord.MessageType.default, mentions=[bot_user], content=f"<@{BOT}> hello", reference=None,
            attachments=[], message_snapshots=[], created_at=None)
        return adapter._discord_message_admission(message, claim=True)

    yield SimpleNamespace(adapter=adapter, runner=runner, home=homes.root, admit=admit, runtime=runtime)
    for (cls, name), value in saved.items():
        if value is None:
            if name in cls.__dict__:
                delattr(cls, name)
        else:
            setattr(cls, name, value)
    _evict(ANCHOR)


def needs_live_allowlists():
    from plugins.platforms.discord.adapter import DiscordAdapter

    if not callable(getattr(DiscordAdapter, "_refresh_live_gates", None)):
        pytest.skip("this Hermes reads its Discord allowlist only at connect (live allowlists: Hermes 0.23.2+)")


def _status(runtime):
    return {name: runtime.status.get(name).outcome.value for name in ("A5", "A6", "A7")}


def test_without_an_edit_the_widening_is_undone_to_the_same_list(live):
    a = live.adapter
    assert _status(live.runtime) == {"A5": "wrapped", "A6": "wrapped", "A7": "wrapped"}
    before = a._allowed_user_ids
    assert before == {KEPT, REMOVED}
    assert live.admit(MEMBER) == (True, False)               # a member outside the allowlist, let in by A5
    assert a._allowed_user_ids is before and MEMBER not in before


def test_a_removal_read_during_a_widened_admission_stays(live, hermes):
    needs_live_allowlists()
    a = live.adapter
    write_config(live.home, [KEPT])                          # the operator removes REMOVED
    triggering = live.admit(MEMBER)                          # the first admission after the edit re-reads it
    after = a._allowed_user_ids
    removed_elsewhere = live.admit(REMOVED, OTHER_GUILD)     # a server the policy does not run: Hermes' rules
    member_elsewhere = live.admit(MEMBER, OTHER_GUILD)
    next_member = live.admit(MEMBER)                          # no further edit: A5 widens Hermes' new list
    hermes.write_report("live-allowlist-removal", {
        "allowlist_after_edit": sorted(after), "triggering_member_admission": list(triggering),
        "removed_user_in_unknown_server": list(removed_elsewhere), "next_member_admission": list(next_member)})
    assert after == {KEPT}, "Hermes' re-read of the edited allowlist was undone"
    assert removed_elsewhere[0] is False
    assert member_elsewhere[0] is False                      # the widening never reaches Hermes' new list
    assert next_member == (True, False)
    assert a._allowed_user_ids is after and MEMBER not in after


def test_an_addition_read_during_a_widened_admission_stays(live):
    needs_live_allowlists()
    a = live.adapter
    write_config(live.home, [KEPT, REMOVED, ADDED])          # the operator adds ADDED
    live.admit(MEMBER)
    assert a._allowed_user_ids == {KEPT, REMOVED, ADDED}, "Hermes' re-read of the edited allowlist was undone"
    assert live.admit(ADDED, OTHER_GUILD)[0] is True
    assert MEMBER not in a._allowed_user_ids


def test_a_pairing_revoke_during_a_widened_admission_stays(live, monkeypatch):
    from gateway import pairing, run
    from gateway.config import Platform

    a = live.adapter
    before = a._allowed_user_ids
    live.runner.adapters = {Platform.DISCORD: a}
    monkeypatch.setattr(run, "_gateway_runner_ref", lambda: live.runner)   # the running gateway, for pairing
    pairing_store = a._is_pairing_approved_user
    seen = []

    def approved(user_id):
        if not seen:
            seen.append(a._allowed_user_ids is not before)        # A5's set is on the adapter right now
            pairing._sync_live_adapter_allowlist_remove("discord", REMOVED)
        return pairing_store(user_id)

    monkeypatch.setattr(a, "_is_pairing_approved_user", approved)
    assert live.admit(MEMBER) == (True, False)
    assert seen == [True], "the revoke did not land during the widened call"
    assert before == {KEPT}, "the revoke was undone"
    assert a._allowed_user_ids is before
    assert live.admit(REMOVED, OTHER_GUILD)[0] is False
