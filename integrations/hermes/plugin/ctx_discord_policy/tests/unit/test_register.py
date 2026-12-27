"""What ``dsp.register`` hands Hermes in each profile, and what the Discord platform handler installs."""

from __future__ import annotations

from types import SimpleNamespace

import pytest

BOT = "900000000000000001"
READ_METHODS = ["directory.guilds", "directory.guild", "members.search", "users.resolve"]


class FakeCtx:
    """The ``PluginContext`` registrars the plugin calls, recording what it registers."""

    def __init__(self, profile: str):
        self.profile_name = profile
        self.plugin_id = "ctx_discord_policy"
        self.hooks, self.tools, self.cli, self.platforms, self.rpc = [], [], [], {}, {}

    def register_hook(self, name, callback, **_):
        self.hooks.append(name)

    def register_middleware(self, kind, callback):
        self.hooks.append(kind)

    def register_tool(self, *, name, **_):
        self.tools.append(name)

    def register_cli_command(self, name, *_args, **_):
        self.cli.append(name)

    def register_platform_handler(self, platform, factory):
        self.platforms[platform] = factory

    def register_rpc(self, name, handler):
        self.rpc[name] = handler


@pytest.fixture
def reg(anchor, monkeypatch):
    # Without Hermes (unit suite) the profile is told by the homes Hermes would report.
    monkeypatch.setattr(anchor.mod("hermes_api"), "current_home", lambda: anchor.home)
    monkeypatch.setattr(anchor.mod("hermes_api"), "default_root", lambda: anchor.home)
    return anchor.mod("register")


def test_the_default_profile_registers_the_platform_handler_and_the_four_read_methods(reg, anchor):
    ctx = FakeCtx("default")
    reg.register(ctx)
    assert list(ctx.rpc) == READ_METHODS
    assert list(ctx.platforms) == ["discord"] and callable(ctx.platforms["discord"])
    assert "pre_gateway_dispatch" in ctx.hooks and ctx.cli == ["ctx-discord-policy"]
    assert ctx.tools == [anchor.mod("tools").HISTORY_TOOL]


def test_a_member_profile_registers_neither_the_platform_handler_nor_rpc(reg, anchor, monkeypatch):
    """Every hook, ``pre_gateway_dispatch`` too: Hermes asks the plugins of the profile a message is routed to."""
    member_home = anchor.home / "profiles" / "members"
    member_home.mkdir(parents=True)
    monkeypatch.setattr(anchor.mod("hermes_api"), "current_home", lambda: member_home)
    ctx = FakeCtx("members")
    reg.register(ctx)
    assert ctx.rpc == {} and ctx.platforms == {}
    assert {"pre_llm_call", "pre_tool_call", "transform_llm_output", "pre_gateway_dispatch"} <= set(ctx.hooks)


def test_the_platform_handler_installs_every_part_with_the_bot_id_and_one_failure_spares_the_rest(reg, anchor,
                                                                                                monkeypatch):
    calls = []

    def recorder(name, fail=False):
        def install(*args):
            calls.append((name, args))
            if fail:
                raise RuntimeError("boom")
        return install

    monkeypatch.setattr(anchor.mod("manage"), "record_bot", recorder("bot"))
    monkeypatch.setattr(anchor.mod("discord_side.listener"), "install", recorder("listener", fail=True))
    monkeypatch.setattr(anchor.mod("snapshot"), "install", recorder("snapshot"))
    monkeypatch.setattr(anchor.mod("ui.commands"), "install", recorder("policy"))
    monkeypatch.setattr(anchor.mod("managed.withdraw"), "start", recorder("withdrawal timer"))
    monkeypatch.setattr(anchor.mod("managed.withdraw"), "nudge", recorder("withdrawal check"))
    instance = anchor.mod("instance").Instance(plugin_id="ctx_discord_policy", profile="default",
                                               home=anchor.home, root=anchor.home)
    native = SimpleNamespace(application_id=int(BOT))
    reg.platform_handler(instance)(native, object())
    assert calls == [("bot", (BOT, anchor.home)), ("listener", (native, BOT, anchor.home)),
                     ("snapshot", (native, BOT, anchor.home)), ("policy", (native, BOT, anchor.home)),
                     ("withdrawal timer", (anchor.home,)), ("withdrawal check", (anchor.home,))]


def test_the_platform_handler_installs_nothing_for_a_bot_without_an_id(reg, anchor, monkeypatch):
    calls = []
    monkeypatch.setattr(anchor.mod("snapshot"), "install", lambda *a: calls.append(a))
    instance = anchor.mod("instance").Instance(plugin_id="ctx_discord_policy", profile="default",
                                               home=anchor.home, root=anchor.home)
    reg.platform_handler(instance)(SimpleNamespace(application_id=None, user=None), object())
    assert calls == []
