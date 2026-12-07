"""Child process of ``test_s3_core_contract.py``: ctx_checkpoint inside Hermes with access groups (the
core PR), through Hermes' own entry points. Not a pytest module.

Hermes binds its plugin registry, field registry and hook table at import, so every scenario runs in a
process of its own: ``HOME`` and ``HERMES_HOME`` point into a fresh directory (the default profile
``<root>/.hermes`` and the profile ``members`` under it), the plugin is copied into each profile's
``plugins/`` and loaded by Hermes' discovery, and ctx is the fake server of ``tests/fakes/ctx_server.py``
on 127.0.0.1 (no other network). What is real: discovery and ``register()``, the access-group table read
from config.yaml, admission (``GatewayRunner._handle_message``), the baseline check of a restricted
profile (``gateway.access_check``), the profile runtime and secret scope
(``gateway.run._async_profile_runtime_scope``), pre-agent setup (``run_preagent_setup`` → ``turn_prompt``
→ ``ainvoke_hook_callback``), the agent build (``run_agent.AIAgent`` → ``MemoryManager`` →
``initialize``), ``/background`` (``_run_background_task``) and the sub-agent build of ``delegate_task``
(``agent.subagents.spawn._build_child_agent``). Stubbed: the model client (``OpenAI``), tool schemas, the
session store and the steps of setup around the prompt (as Hermes' own tests of these paths stub them).

Usage: ``python -B s3_core_child.py <scenario> <root>``; the last line of the output is a JSON summary.
"""

from __future__ import annotations

import asyncio
import contextlib
import json
import os
import shutil
import sys
import threading
import time
from pathlib import Path
from types import SimpleNamespace
from typing import Any
from unittest.mock import AsyncMock, MagicMock, patch

TESTS = Path(__file__).resolve().parent
PLUGIN = TESTS.parent
GUILD = "100000000000000001"
OWNER, MEMBER = "200000000000000002", "300000000000000003"
CHAT = "700000000000000007"
K, M_SCOPE, B_SCOPE = "t:d1-k", "t:d1-members", "t:d2-k"
KEY_VAR = f"CTX_KEY_{GUILD}_MEMBERS"
MEMBER_KEY = "ctx_member_s3_secret_value_0001"
DEFAULT_KEY = "ctx_default_s3_secret_value_0002"  # the same variable name in the default profile's .env
PROFILE_KEY = "ctx_profile_s3_secret_value_0003"  # a default key (CTX_KEY) of the default profile
LABEL = f"hermes:discord:{GUILD}:members"
ACCESS_KEYS = ("scope_id", "access_group", "access_group_restricted", "access_fields", "restricted_profile")
UNSET = "<absent>"


def _yaml(data: Any) -> str:
    import hermes_yaml as yaml

    return yaml.safe_dump(data)


class World:
    """The homes, the fake ctx server and the spies of one scenario."""

    def __init__(
        self,
        root: Path,
        *,
        members_fields: Any = "default",
        hook_timeout: float | None = None,
        latency: dict[str, float] | None = None,
        checkpoint_required: bool = False,
        members_extra: dict[str, Any] | None = None,
        default_ungoverned: str = "off",
        default_key: bool = False,
        member_recall: bool = False,
    ) -> None:
        sys.path.insert(0, str(TESTS))
        from fakes.ctx_server import FakeCtx

        self.root = root
        self.home = Path(os.environ["HERMES_HOME"])
        self.members = self.home / "profiles" / "members"
        self.members.mkdir(parents=True, exist_ok=True)
        self.fake = FakeCtx().start()
        self.fake.add_key(
            secret=MEMBER_KEY,
            tenant="t",
            home=M_SCOPE,
            allowed=(K,),
            scope_narrowing="required",
            label=LABEL,
            role="member",
        )
        self.fake.add_key(
            secret=DEFAULT_KEY,
            tenant="t",
            home=B_SCOPE,
            allowed=(),
            scope_narrowing="required",
            label=f"hermes:discord:{GUILD}:default",
            role="member",
        )
        self.ids = {
            "one": self.fake.add_block(K, "House rules", "Be kind to each other."),
            "foreign": self.fake.add_block(B_SCOPE, "Server B notes", "bravo-foreign-text"),
            "own": self.fake.add_block(M_SCOPE, "Member chatter", "said by a member"),
        }
        if latency:
            self.fake.latency.update(latency)
        fields = members_fields
        if fields == "default":
            fields = {
                "ctx_checkpoint": {
                    "key": KEY_VAR,
                    "tenant": "t",
                    "read": [K],
                    "write": M_SCOPE,
                    "base_blocks": [self.ids["one"], self.ids["foreign"], self.ids["own"]],
                }
            }
            if member_recall:
                fields["ctx_checkpoint"]["recall"] = True
        operators = {"name": "operators", "users": [OWNER], "profile": "default", "restricted": False, "admin": True}
        members = {"name": "members", "roles": [GUILD], "profile": "members", "prompt": "Be brief."}
        if fields is not None:
            members["fields"] = fields
        self.groups = [operators, members]
        root_config = {
            "gateway": {"multiplex_profiles": True, "access_groups": {"discord": {GUILD: {"groups": self.groups}}}},
            "memory": {"provider": "ctx_checkpoint", "ctx_checkpoint": {"ungoverned": default_ungoverned}},
        }
        # The restricted profile of Hermes' documented recipe (tests/gateway/test_access_check.py ``_recipe``),
        # with ctx_checkpoint as its memory provider and no default key (``ungoverned: off``).
        members_config: dict[str, Any] = {
            "platform_toolsets": {"discord": []},
            "platform_toolsets_exact": ["discord"],
            "context_references": {"enabled": False},
            "gateway": {"strict": True, "trust_recent_files": False, "media_delivery_caches": "none"},
            "discord": {"history_backfill": False},
            "terminal": {"cwd": str(self.members / "workspace")},
            "memory": {
                "provider": "ctx_checkpoint",
                "memory_enabled": False,
                "user_profile_enabled": False,
                "ctx_checkpoint": {"ungoverned": "off"},
            },
            "approvals": {"mode": "manual"},
        }
        if member_recall:
            # Recall for the restricted group: its field, the profile's permission and the memory features.
            members_config["memory"]["ctx_checkpoint"].update(
                {"restricted_allow": ["recall"], "memory": True, "prefetch_mode": "search"}
            )
        if hook_timeout is not None:
            members_config["plugins"] = {"hook_callback_timeout": hook_timeout}
        if checkpoint_required:
            members_config["compression"] = {"checkpoint_required": True}
            root_config["compression"] = {"checkpoint_required": True}
        for key, value in (members_extra or {}).items():
            members_config[key] = value
        # R6 refuses a working directory inside a git repository rooted outside the profile's home; a run
        # from a checkout lies in one. A marker makes the workspace its own root (a real ~/.hermes has none).
        (self.members / "workspace" / ".git").mkdir(parents=True, exist_ok=True)
        (self.home / "config.yaml").write_text(_yaml(root_config), encoding="utf-8")
        (self.members / "config.yaml").write_text(_yaml(members_config), encoding="utf-8")
        default_env = f"CTX_BASE_URL={self.fake.url}\n{KEY_VAR}={DEFAULT_KEY}\n"
        if default_key:
            # The profile's own connection: an unnarrowed key that ctx would answer.
            self.fake.add_key(secret=PROFILE_KEY, tenant="t", home="t:ops", allowed=(K,), role="member")
            default_env += f"CTX_KEY={PROFILE_KEY}\n"
        (self.home / ".env").write_text(default_env, encoding="utf-8")
        (self.members / ".env").write_text(f"CTX_BASE_URL={self.fake.url}\n{KEY_VAR}={MEMBER_KEY}\n", encoding="utf-8")
        for home in (self.home, self.members):
            shutil.copytree(
                PLUGIN, home / "plugins" / "ctx_checkpoint", ignore=shutil.ignore_patterns("tests", "__pycache__")
            )
        self.hook_calls: list[dict[str, Any]] = []
        self.inits: list[dict[str, Any]] = []
        self.patches: list[Any] = []
        self._spy()

    # -- spies (record, then call the real thing) ---------------------------------------------------

    def _spy(self) -> None:
        from agent.memory_manager import MemoryManager
        from hermes_cli.plugins import PluginManager

        calls, inits = self.hook_calls, self.inits
        real_ainvoke = PluginManager.ainvoke_hook_callback

        async def ainvoke(manager, hook, callback, **kwargs):
            started = time.monotonic()
            answered, result = await real_ainvoke(manager, hook, callback, **kwargs)
            calls.append(
                {
                    "hook": hook,
                    "callback": getattr(callback, "__module__", "?") + "." + getattr(callback, "__name__", "?"),
                    "restricted": kwargs.get("restricted", UNSET),
                    "kwargs": sorted(kwargs),
                    "profile": kwargs.get("profile"),
                    "group": kwargs.get("group"),
                    "fields": sorted(kwargs.get("fields") or {}),
                    "answered": answered,
                    "prompt": (result or {}).get("prompt") if isinstance(result, dict) else None,
                    "seconds": round(time.monotonic() - started, 3),
                }
            )
            return answered, result

        real_init = MemoryManager.initialize_for_agent

        def initialize_for_agent(manager, *args, **kwargs):
            out = real_init(manager, *args, **kwargs)
            record = {key: _plain(kwargs.get(key, UNSET)) for key in ACCESS_KEYS}
            record.update({key: kwargs.get(key, UNSET) for key in ("platform", "agent_context", "agent_identity")})
            record["thread"] = threading.current_thread().name
            record["decisions"] = [_decision(p) for p in getattr(manager, "providers", [])]
            inits.append(record)
            return out

        for target, attr, value in (
            (PluginManager, "ainvoke_hook_callback", ainvoke),
            (MemoryManager, "initialize_for_agent", initialize_for_agent),
        ):
            p = patch.object(target, attr, value)
            p.start()
            self.patches.append(p)

    # -- Hermes' surfaces ----------------------------------------------------------------------------

    def served(self):
        return [("default", self.home), ("members", self.members)]

    def discover(self) -> None:
        """Plugin discovery in each served profile, as a multiplexed gateway runs it at start."""
        from gateway.run import _profile_runtime_scope
        from hermes_cli.plugins import discover_plugins

        discover_plugins()
        with _profile_runtime_scope(self.members):
            discover_plugins()

    def runner(self):
        """A runner with the real admission path (as ``tests/gateway/test_access_groups_ingress.py``)."""
        from gateway.config import load_gateway_config
        from gateway.run import GatewayRunner

        runner = object.__new__(GatewayRunner)
        runner.config = load_gateway_config()
        runner.adapters, runner._profile_adapters = {}, {}
        runner.pairing_store = SimpleNamespace(is_approved=lambda *_a, **_kw: False)
        runner._primary_profile_name = "default"
        runner._startup_restore_in_progress = False
        runner._scale_to_zero_note_real_inbound = lambda: None
        runner._hm_pre_gateway_dispatch_hook = AsyncMock(side_effect=lambda event, source: event)
        runner._hm_estop_gate = lambda event, source, is_internal: "admitted"
        return runner

    def inbound(self, runner, user_id: str, roles=None):
        from gateway.config import Platform
        from gateway.platforms.base import BasePlatformAdapter

        class _Adapter(BasePlatformAdapter):
            pass

        _Adapter.__abstractmethods__ = frozenset()
        adapter = _Adapter.__new__(_Adapter)
        adapter.platform, adapter.gateway_runner = Platform.DISCORD, runner
        adapter.set_owner_profile(None)
        runner.adapters[Platform.DISCORD] = adapter
        return adapter.build_source(
            chat_id=CHAT,
            chat_type="group",
            user_id=user_id,
            guild_id=GUILD,
            sender_role_ids=frozenset(roles) if roles is not None else None,
        )

    async def admitted(self, runner, source) -> bool:
        from gateway.platforms.event import MessageEvent
        from gateway.run import GatewayRunner

        return await GatewayRunner._handle_message(runner, MessageEvent(text="hi", source=source)) == "admitted"

    async def setup_prompt(self, runner, source, session_key: str) -> list[str]:
        """``run_preagent_setup`` with resolve/prepare/pin stubbed (as Hermes' test of the pinned prompt):
        the prompt the turn pins."""
        from gateway.platforms.event import MessageEvent, MessageType
        from gateway.run_turn_setup_guard import run_preagent_setup

        pinned: list[str] = []
        runner.hooks = SimpleNamespace(emit=AsyncMock())
        runner._session_state = lambda _key: SimpleNamespace(turn=SimpleNamespace(setup_stop=None))
        runner._PreparedTurn = SimpleNamespace

        async def resolve(event, src):
            return src, SimpleNamespace(session_id=session_key.rsplit(":", 1)[-1]), session_key

        async def prepare(*_a):
            return SimpleNamespace(message_text="hello"), []

        def pin(key, channel_prompt, src, *, internal):
            pinned.append(channel_prompt)
            return channel_prompt, src

        runner._hmwa_resolve_session, runner._hmwa_prepare_turn = resolve, prepare
        runner._pinned_channel_inputs, runner._persist_prompt_pins = pin, AsyncMock()
        event = MessageEvent(
            text="hello", message_type=MessageType.TEXT, source=source, message_id="m1", channel_prompt="channel rules"
        )
        await run_preagent_setup(runner, event, source, session_key, 1)
        return pinned

    def build_agent(self, platform: str, **kw):
        from run_agent import AIAgent

        with (
            patch("tools.schemas.get_tool_definitions", return_value=[]),
            patch("tools.schemas.check_toolset_requirements", return_value={}),
            patch("agent.process_bootstrap.OpenAI"),
        ):
            return AIAgent(
                api_key="test-key-1234567890",
                base_url="http://127.0.0.1:9/v1",
                quiet_mode=True,
                skip_context_files=True,
                platform=platform,
                **kw,
            )

    def requests(self) -> dict[str, Any]:
        from fakes.ctx_server import digest

        seen = self.fake.requests()
        names = {digest(MEMBER_KEY): "member", digest(DEFAULT_KEY): "default", digest(PROFILE_KEY): "profile"}
        return {
            "keys": sorted({names.get(s.key_digest, s.key_digest) for s in seen}),
            "routes": sorted({f"{s.method} {s.path}{':' + s.action if s.action else ''}" for s in seen}),
            "narrowed": sorted({str(s.read_header) for s in seen}),
            "n": len(seen),
        }

    def status(self, home: Path) -> list[dict[str, Any]]:
        path = home / "ctx_state" / "access"
        out = []
        if not path.is_dir():
            return out
        for file in sorted(path.glob("*.json")):
            data = json.loads(file.read_text(encoding="utf-8"))
            out.append({"file": file.name, "state": data.get("state"), "base": data.get("base_blocks")})
        return out

    def close(self) -> None:
        for p in reversed(self.patches):
            p.stop()
        self.fake.stop()


def _plain(value: Any) -> Any:
    try:
        return json.loads(json.dumps(value))
    except TypeError:
        return repr(value)


def _decision(provider: Any) -> Any:
    decision = getattr(provider, "_decision", None)
    if decision is None:
        return None
    context = getattr(decision, "context", None)
    return {
        "kind": decision.kind,
        "reason": decision.reason,
        "strict": decision.strict,
        "group": getattr(context, "group", None),
        "scope_id": getattr(context, "scope_id", None),
        "platform": getattr(context, "platform", None),
    }


def _plugin_access_module():
    """The plugin's ``memory.access`` as Hermes loaded it (synthetic package name)."""
    found = [m for name, m in sys.modules.items() if name.endswith(".memory.access") and hasattr(m, "current_access")]
    return found[0] if found else None


def _ctx_of(access) -> Any:
    if access is None:
        return None
    return {
        "platform": access.platform,
        "scope_id": access.scope_id,
        "group": access.group,
        "profile": access.profile,
        "restricted": access.restricted,
        "fields": sorted(access.fields),
    }


@contextlib.contextmanager
def _served(world: World):
    with patch("hermes_cli.profiles.profiles_to_serve", return_value=world.served()):
        yield


# -- scenarios ---------------------------------------------------------------------------------------


def scenario_load(world: World) -> dict[str, Any]:
    """1: discovery registers the fields (V3) and the hook (V4) from each profile; V8 is true."""
    from hermes_cli import access_fields, plugins

    world.discover()
    hooks = {}
    from gateway.run import _profile_runtime_scope

    for name, home in world.served():
        with _profile_runtime_scope(home):
            hooks[name] = [
                getattr(cb, "__name__", "?") + "@" + getattr(cb, "__module__", "?").rsplit(".", 2)[-2]
                for cb in plugins.get_plugin_manager().iter_hook_callbacks("access_group_fields")
            ]
    access = _plugin_access_module()
    return {
        "schema": sorted(access_fields._schemas.get("ctx_checkpoint", {})),
        "holders": sorted(Path(str(h)).name for h in access_fields._holders.get("ctx_checkpoint", {})),
        "hooks": hooks,
        "access_supported": access.access_supported() if access else None,
    }


async def _governed_turn(world: World, user: str, roles, session_key: str) -> dict[str, Any]:
    from gateway import access_groups
    from gateway.run import _async_profile_runtime_scope

    runner = world.runner()
    source = world.inbound(runner, user, roles=roles)
    out: dict[str, Any] = {}
    with patch("gateway.run._gateway_runner_ref", lambda: runner):
        out["admitted"] = await world.admitted(runner, source)
        out["source_profile"] = source.profile
        home = world.members if source.profile == "members" else world.home
        async with _async_profile_runtime_scope(home):
            with _turn_env(runner, source, session_key):
                out["core_access"] = _ctx_of(access_groups.current_access())
                out["pinned"] = await world.setup_prompt(runner, source, session_key)
                agent = world.build_agent(
                    "discord", session_id=session_key.rsplit(":", 1)[-1], gateway_session_key=session_key, user_id=user
                )
                out["provider_loaded"] = agent._memory_manager is not None
                with contextlib.suppress(Exception):
                    agent.close()
    return out


@contextlib.contextmanager
def _turn_env(runner, source, session_key: str):
    """The turn's session variables as the gateway binds them (``GatewayRunner._set_session_env``,
    which also binds the access source ``current_access()`` reads)."""
    context = SimpleNamespace(
        source=source,
        actor_user_id=source.user_id,
        actor_user_name="",
        turn_event=None,
        session_key=session_key,
        session_id=session_key.rsplit(":", 1)[-1],
    )
    tokens = runner._set_session_env(context)
    try:
        yield
    finally:
        runner._clear_session_env(tokens)


def scenario_gateway(world: World) -> dict[str, Any]:
    """2, 3, 5: a governed member turn and an operator turn through admission, setup and agent build;
    then a CLI build in the default profile."""
    from gateway.run import _profile_runtime_scope

    with _served(world):
        world.discover()
        member = asyncio.run(_governed_turn(world, MEMBER, {GUILD}, "agent:members:discord:group:s-member"))
        member["hook_calls"] = list(world.hook_calls)
        member["inits"] = list(world.inits)
        member["status"] = world.status(world.members)
        member["requests"] = world.requests()
        world.hook_calls.clear()
        world.inits.clear()
        operator = asyncio.run(_governed_turn(world, OWNER, None, "agent:main:discord:group:s-owner"))
        operator["hook_calls"] = list(world.hook_calls)
        operator["inits"] = list(world.inits)
        world.inits.clear()
        with _profile_runtime_scope(world.home):
            agent = world.build_agent("cli", session_id="s-cli")
            with contextlib.suppress(Exception):
                agent.close()
        cli = {"inits": list(world.inits)}
    return {"member": member, "operator": operator, "cli": cli}


def scenario_timeout(world: World) -> dict[str, Any]:
    """3: a ctx server that hangs; the plugin's budget ends before the core's hook timeout, the core
    keeps the group's prompt, and the next session asks the plugin again (no timeout suppression)."""
    from gateway.run import _async_profile_runtime_scope

    out: dict[str, Any] = {}
    with _served(world):
        world.discover()
        runner = world.runner()
        source = world.inbound(runner, MEMBER, roles={GUILD})

        async def turns():
            with patch("gateway.run._gateway_runner_ref", lambda: runner):
                out["admitted"] = await world.admitted(runner, source)
                async with _async_profile_runtime_scope(world.members):
                    for n in (1, 2):
                        key = f"agent:members:discord:group:s-{n}"
                        with _turn_env(runner, source, key):
                            started = time.monotonic()
                            pinned = await world.setup_prompt(runner, source, key)
                            out[f"turn{n}"] = {"pinned": pinned, "seconds": round(time.monotonic() - started, 3)}

        asyncio.run(turns())
    out["hook_calls"] = list(world.hook_calls)
    out["status"] = world.status(world.members)
    return out


def scenario_background(world: World) -> dict[str, Any]:
    """4 (H-2/VB-3): ``/background`` from a member's chat builds its agent with the group's access
    context; the provider's background worker (queue_prefetch, sync_turn) carries the turn context."""
    from gateway.hooks import HookRegistry
    from gateway.run import _async_profile_runtime_scope

    seen: dict[str, Any] = {"run_thread": [], "worker": []}

    def run_conversation(agent, *args, **kwargs):
        access = _plugin_access_module()
        seen["run_thread"].append(
            {
                "thread": threading.current_thread().name,
                "plugin_current_access": _ctx_of(access.current_access() if access else None),
            }
        )
        manager = agent._memory_manager
        if manager is not None:
            for provider in manager.providers:
                real = provider.queue_prefetch

                def queue_prefetch(query, *a, _real=real, **kw):
                    seen["worker"].append(
                        {
                            "thread": threading.current_thread().name,
                            "plugin_current_access": _ctx_of(access.current_access()),
                        }
                    )
                    return _real(query, *a, **kw)

                provider.queue_prefetch = queue_prefetch
            manager.queue_prefetch_all("what are the house rules?")
            manager._drain_sync_executor() if hasattr(manager, "_drain_sync_executor") else None
        return {"final_response": "done", "messages": []}

    with _served(world):
        world.discover()
        runner = world.runner()
        source = world.inbound(runner, MEMBER, roles={GUILD})
        runner._running_agents, runner._background_tasks = {}, set()
        runner._session_db = runner._reasoning_config = runner._fallback_model = None
        runner._provider_routing, runner.hooks = {}, HookRegistry()
        runner.session_store = MagicMock(**{"get_model_override.return_value": None})
        adapter = MagicMock(extract_media=lambda text: ([], text), extract_images=lambda text: ([], text))
        adapter.send = AsyncMock()
        from gateway.config import Platform

        runner.adapters[Platform.DISCORD] = adapter
        # Delivery is not under test: the admitted source names profile ``members``, which has no adapter of
        # its own in this runner; the reply goes to the stub.
        runner._delivery_adapter_for = lambda _source: adapter

        async def go():
            with patch("gateway.run._gateway_runner_ref", lambda: runner):
                seen["admitted"] = await world.admitted(runner, source)
                async with _async_profile_runtime_scope(world.members):
                    with (
                        patch(
                            "gateway.run._resolve_runtime_agent_kwargs",
                            return_value={"api_key": "test-key-1234567890", "base_url": "http://127.0.0.1:9/v1"},
                        ),
                        patch("gateway.run._load_gateway_config", return_value={}),
                        patch("tools.schemas.get_tool_definitions", return_value=[]),
                        patch("tools.schemas.check_toolset_requirements", return_value={}),
                        patch("agent.process_bootstrap.OpenAI"),
                        patch("run_agent.AIAgent.run_conversation", run_conversation),
                    ):
                        await runner._run_background_task("say hello", source, "bg_s3")

        asyncio.run(go())
    seen["inits"] = list(world.inits)
    seen["sent"] = [
        str(c.args[1])[:200] if len(c.args) > 1 else str(c.kwargs)[:200] for c in adapter.send.await_args_list
    ]
    return seen


def scenario_delegate(world: World) -> dict[str, Any]:
    """4 (H-2/VB-3): ``delegate_task``'s child built inside a member's turn (``checkpoint_required``, so
    the child loads the provider as a fork) sees the group; and a fork of a CLI session: what the plugin
    reads as the parent's platform (``HERMES_SESSION_PLATFORM``, the agent whose turn builds the fork)."""
    from agent.subagents.spawn import _build_child_agent
    from gateway.run import _async_profile_runtime_scope, _profile_runtime_scope

    out: dict[str, Any] = {}

    def child_of(parent, label, *, in_parent_turn=True):
        # delegate_task builds the child inside the parent's turn, which binds the parent
        # (agent/turn_facade.py: bind_subagent_parent; the tool executor copies the context).
        from agent.subagent_lifecycle import bind_subagent_parent

        world.inits.clear()
        with (
            bind_subagent_parent(parent) if in_parent_turn else contextlib.nullcontext(),
            patch("tools.schemas.get_tool_definitions", return_value=[]),
            patch("tools.schemas.check_toolset_requirements", return_value={}),
            patch("agent.process_bootstrap.OpenAI"),
        ):
            child = _build_child_agent(0, "summarize", None, None, None, 3, 1, parent)
        access = _plugin_access_module()
        out[label] = {
            "inits": list(world.inits),
            "plugin_current_access": _ctx_of(access.current_access() if access else None),
            "parent_platform": access.session_parent_platform() if access else UNSET,
            "env_has_session_platform": "HERMES_SESSION_PLATFORM" in os.environ,
        }
        with contextlib.suppress(Exception):
            child.close()

    with _served(world):
        world.discover()
        runner = world.runner()
        source = world.inbound(runner, MEMBER, roles={GUILD})

        async def turn():
            key = "agent:members:discord:group:s-d"
            with patch("gateway.run._gateway_runner_ref", lambda: runner):
                out["admitted"] = await world.admitted(runner, source)
                async with _async_profile_runtime_scope(world.members):
                    with _turn_env(runner, source, key):
                        parent = world.build_agent("discord", session_id="s-d", user_id=MEMBER, gateway_session_key=key)
                        out["parent_inits"] = list(world.inits)
                        child_of(parent, "gateway_fork")

        asyncio.run(turn())
        import hermes_yaml as yaml

        for mode in ("off", "local", "auto"):
            cfg = world.home / "config.yaml"
            data = yaml.safe_load(cfg.read_text(encoding="utf-8"))
            data["memory"]["ctx_checkpoint"]["ungoverned"] = mode
            cfg.write_text(_yaml(data), encoding="utf-8")
            with _profile_runtime_scope(world.home):
                world.inits.clear()
                parent = world.build_agent("cli", session_id=f"s-cli-{mode}")
                out[f"cli_parent_inits_{mode}"] = list(world.inits)
                child_of(parent, f"cli_fork_{mode}")
                if mode == "local":  # the same child built outside the parent's turn: no proven parent
                    child_of(parent, "cli_fork_local_outside_turn", in_parent_turn=False)
                with contextlib.suppress(Exception):
                    parent.close()
    return out


def scenario_r7(world: World) -> dict[str, Any]:
    """6: the core's baseline check of the restricted profile ``members`` (R7 among R2–R8), for the
    group with fields, without, with ``enabled: false``, and with an invalid field value."""
    from gateway import access_check
    from gateway.access_groups import parse_server

    with _served(world):
        world.discover()
        out = {}
        variants = {
            "fields": world.groups[1].get("fields"),
            "none": None,
            "enabled_false": {"ctx_checkpoint": {"enabled": False}},
            "wrong_type": {"ctx_checkpoint": {"enabled": "no"}},
        }
        for label, fields in variants.items():
            group = dict(world.groups[1])
            if fields is None:
                group.pop("fields", None)
            else:
                group["fields"] = fields
            parsed = parse_server("discord", GUILD, {"groups": [world.groups[0], group]})
            if parsed.error:
                out[label] = {"parse_error": parsed.error}
                continue
            resolved = [g for g in parsed.groups if g.name == "members"]
            result = access_check.check_restricted_profile(
                world.members, platform="discord", groups=resolved, receiving_bot_profile=False
            )
            out[label] = {"ok": result.ok, "findings": list(result.findings)}
    return out


def scenario_available(world: World) -> dict[str, Any]:
    """7 (H-1): a profile without a default key (no CTX_KEY/CTX_API_KEY in its .env, no MCP entry) and
    ``ungoverned: off`` or ``local``: Hermes' agent build keeps the provider."""
    from gateway.run import _profile_runtime_scope

    out = {}
    with _served(world):
        world.discover()
        for mode in ("off", "local", "profile"):
            cfg = world.members / "config.yaml"
            import hermes_yaml as yaml

            data = yaml.safe_load(cfg.read_text(encoding="utf-8"))
            data["memory"]["ctx_checkpoint"]["ungoverned"] = mode
            cfg.write_text(_yaml(data), encoding="utf-8")
            world.inits.clear()
            with _profile_runtime_scope(world.members):
                agent = world.build_agent("cli", session_id=f"s-{mode}")
                out[mode] = {"provider_kept": agent._memory_manager is not None, "inits": list(world.inits)}
                with contextlib.suppress(Exception):
                    agent.close()
    return out


def _member_turn_markers(world: World, runner, source, key: str) -> dict[str, Any]:
    """One member turn in two phases: setup (the base-block hook) and the agent build (``initialize``,
    then a prefetch); ctx's requests are counted per phase."""
    from gateway.run import _async_profile_runtime_scope

    out: dict[str, Any] = {}

    async def turn():
        with patch("gateway.run._gateway_runner_ref", lambda: runner):
            async with _async_profile_runtime_scope(world.members):
                with _turn_env(runner, source, key):
                    world.fake.reset_counters()
                    out["pinned"] = await world.setup_prompt(runner, source, key)
                    out["hook_requests"] = world.requests()
                    world.fake.reset_counters()
                    world.inits.clear()
                    started = time.monotonic()
                    agent = world.build_agent(
                        "discord", session_id=key.rsplit(":", 1)[-1], gateway_session_key=key, user_id=MEMBER
                    )
                    out["build_seconds"] = round(time.monotonic() - started, 3)
                    manager = agent._memory_manager
                    out["prefetch"] = manager.prefetch_all("what are the house rules?") if manager else None
                    out["tools"] = sorted(
                        schema.get("name", "?")
                        for provider in (manager.providers if manager else [])
                        for schema in (provider.get_tool_schemas() or [])
                    )
                    out["inits"] = list(world.inits)
                    out["build_requests"] = world.requests()
                    with contextlib.suppress(Exception):
                        agent.close()

    asyncio.run(turn())
    return out


def scenario_markers(world: World) -> dict[str, Any]:
    """New (fba2ac70): a session of a governed group is served only once its markers are on disk. The
    write is made impossible for root by a lock another holder keeps (``flock`` on the markers' lock file,
    the plugin's ``_markers_lock`` waits and gives up): the first member session is refused; once the
    lock is free, the next session binds and the markers are on disk."""
    import fcntl

    state = world.members / "ctx_state"
    state.mkdir(parents=True, exist_ok=True)
    out: dict[str, Any] = {}
    with _served(world):
        world.discover()
        access = _plugin_access_module()
        markers = world.members / access.MARKERS_FILE
        runner = world.runner()
        source = world.inbound(runner, MEMBER, roles={GUILD})

        async def admit():
            with patch("gateway.run._gateway_runner_ref", lambda: runner):
                return await world.admitted(runner, source)

        out["admitted"] = asyncio.run(admit())
        holder = os.open(str(state / access._MARKERS_LOCK_FILE), os.O_RDWR | os.O_CREAT, 0o600)
        try:
            fcntl.flock(holder, fcntl.LOCK_EX)
            out["locked"] = _member_turn_markers(world, runner, source, "agent:members:discord:group:s-m1")
            out["locked"]["markers_file"] = markers.exists()
            out["locked"]["status"] = world.status(world.members)
        finally:
            os.close(holder)
        out["free"] = _member_turn_markers(world, runner, source, "agent:members:discord:group:s-m2")
        out["free"]["markers"] = json.loads(markers.read_text(encoding="utf-8")) if markers.exists() else None
        out["free"]["status"] = world.status(world.members)
    return out


def scenario_markers_file(world: World) -> dict[str, Any]:
    """The other root-proof way to make the markers unwritable: ``ctx_state`` is a file. The read-back
    then fails as well and counts as both markers set (``read_markers``)."""
    (world.members / "ctx_state").write_text("not a directory\n", encoding="utf-8")
    out: dict[str, Any] = {}
    with _served(world):
        world.discover()
        access = _plugin_access_module()
        runner = world.runner()
        source = world.inbound(runner, MEMBER, roles={GUILD})

        async def admit():
            with patch("gateway.run._gateway_runner_ref", lambda: runner):
                return await world.admitted(runner, source)

        out["admitted"] = asyncio.run(admit())
        out["turn"] = _member_turn_markers(world, runner, source, "agent:members:discord:group:s-f1")
        read = access.read_markers(str(world.members))
        out["read_markers"] = {"restricted_seen": read.restricted_seen, "governed_seen": read.governed_seen}
    return out


def scenario_hygiene(world: World) -> dict[str, Any]:
    """New (5fc7db57): the gateway's hygiene agent (``_hmwa_hygiene_build_agent``, built without a platform:
    Hermes passes ``cli`` to ``initialize``) of a session without an access group, in a profile with
    ``ungoverned: local``, ``compression.checkpoint_required`` and a default key: ``off``, no request. Built
    inside the turn's session variables, as ``_hmwa_prepare_turn`` binds them before its hygiene (and, as a
    contrast, outside them)."""
    from gateway.config import Platform
    from gateway.run import _async_profile_runtime_scope

    out: dict[str, Any] = {}
    with _served(world):
        world.discover()
        runner = world.runner()
        runner.session_store = runner._session_db_pinned = None  # no store (persistence None): an empty prompt
        adapter = world.inbound(runner, OWNER)  # registers the adapter; the source below is a direct message
        del adapter
        dm = runner.adapters[Platform.DISCORD].build_source(
            chat_id="800000000000000008", chat_type="dm", user_id=OWNER, guild_id=None
        )
        other = runner.adapters[Platform.DISCORD].build_source(
            chat_id=CHAT, chat_type="group", user_id=OWNER, guild_id="100000000000000009"
        )
        runtime = {"api_key": "test-key-1234567890", "base_url": "http://127.0.0.1:9/v1"}

        async def hygiene(label, source, *, bound=True):
            key = f"agent:main:discord:{source.chat_type}:{source.chat_id}"
            entry = SimpleNamespace(session_id=f"s-hyg-{label}")
            world.inits.clear()
            world.fake.reset_counters()
            with patch("gateway.run._gateway_runner_ref", lambda: runner):
                async with _async_profile_runtime_scope(world.home):
                    with _turn_env(runner, source, key) if bound else contextlib.nullcontext():
                        with (
                            patch("tools.schemas.get_tool_definitions", return_value=[]),
                            patch("tools.schemas.check_toolset_requirements", return_value={}),
                            patch("agent.process_bootstrap.OpenAI"),
                        ):
                            agent, _db = await runner._hmwa_hygiene_build_agent("m", dict(runtime), entry)
            out[label] = {
                "agent_platform": agent.platform,
                "provider_loaded": agent._memory_manager is not None,
                "inits": list(world.inits),
                "requests": world.requests(),
            }
            with contextlib.suppress(Exception):
                agent.close()

        async def run():
            await hygiene("dm", dm)
            await hygiene("ungoverned_server", other)
            await hygiene("dm_unbound", dm, bound=False)

        asyncio.run(run())
    return out


SCENARIOS = {
    "load": (scenario_load, {}),
    "gateway": (scenario_gateway, {}),
    "timeout": (scenario_timeout, {"hook_timeout": 3.0, "latency": {"/api/whoami": 20.0}}),
    "background": (scenario_background, {}),
    "delegate": (scenario_delegate, {"checkpoint_required": True}),
    "r7": (scenario_r7, {}),
    "available": (scenario_available, {}),
    "markers": (scenario_markers, {"member_recall": True}),
    "markers_file": (scenario_markers_file, {"member_recall": True}),
    "hygiene": (scenario_hygiene, {"checkpoint_required": True, "default_ungoverned": "local", "default_key": True}),
}


def main() -> int:
    name, root = sys.argv[1], Path(sys.argv[2])
    fn, options = SCENARIOS[name]
    world = World(root, **options)
    try:
        result = fn(world)
    finally:
        world.close()
    print(json.dumps({"scenario": name, "result": result}, sort_keys=True, default=repr), flush=True)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
