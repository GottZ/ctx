"""The Hermes surface of the access-groups core PR (NousResearch/hermes-agent#164604, head
``0b613f2fdf``) over the pinned Hermes the CI runs (``26cd2e6d83``, without the PR), through
``monkeypatch`` only. Forms as the PR's code has them:

- V8b: ``register_access_fields`` on the class ``hermes_cli.plugins.PluginContext``
  (``hermes_cli/plugins_context.py:825``); a memory provider's ``ctx`` is the collector, which
  answers ``register_access_fields`` itself (``plugins/memory/__init__.py:562-564``) and every other
  ``register_*`` through ``__getattr__`` (``FakeCollector``).
- V8a/V6a: a module ``gateway.access_groups`` with ``AccessContext(platform, scope_id, group,
  profile, restricted: bool, admin=False, fields)`` and ``fields_for`` (``gateway/access_groups.py:131-148``)
  and ``current_access()`` read from a ContextVar, so copied contexts (threads, ``/background``)
  see it and a cron run sees ``None`` (``:949-980``).
- V4: ``ainvoke_hook_callback`` (``hermes_cli/plugins_dispatch.py:684-729``): an ``async def``
  callback is awaited on the loop under ``asyncio.wait_for(timeout)`` and cancelled when it passes;
  any other runs on a daemon thread of its own; a raise or a timeout is ``(False, None)``. The
  kwargs of ``gateway/access_prompt.py:46-60`` (``hook_kwargs``), ``fields`` deep-copied per call.
- Secrets: ``agent.secret_scope.get_secret`` reads a ContextVar mapping and counts reads.
- V5: ``initialize`` always gets ``scope_id``, ``access_group``, ``access_group_restricted``,
  ``access_fields`` and ``restricted_profile`` (``agent/agent_init_memory_provider.py:180-201``);
  ``truth_filter=True`` simulates a host that passes only true values (VB-2).
"""

from __future__ import annotations

import asyncio
import contextvars
import copy
import importlib
import importlib.util
import inspect
import sys
import threading
import types
from collections import Counter
from collections.abc import Callable, Iterator, Mapping
from contextlib import contextmanager
from dataclasses import dataclass, field
from pathlib import Path
from types import MappingProxyType
from typing import Any

PLUGIN_DIR = Path(__file__).resolve().parents[2]
_EMPTY: Mapping[str, Any] = MappingProxyType({})
OBSERVER_SCHEMA_VERSION = 1


def load_plugin(name: str) -> types.ModuleType:
    """The plugin package under a name of its own (as ``tests/test_provider_contract.py`` does)."""
    if name in sys.modules:
        return sys.modules[name]
    spec = importlib.util.spec_from_file_location(
        name, PLUGIN_DIR / "__init__.py", submodule_search_locations=[str(PLUGIN_DIR)]
    )
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    sys.modules[name] = module
    spec.loader.exec_module(module)
    return module


def plugin_module(package: types.ModuleType, sub: str) -> types.ModuleType:
    """A submodule of a loaded plugin copy (``memory.access`` ...)."""
    return importlib.import_module(f"{package.__name__}.{sub}")


# -- V6a ---------------------------------------------------------------------------------------


@dataclass(frozen=True)
class AccessContext:
    """The core's form (``gateway/access_groups.py:131-148``)."""

    platform: str
    scope_id: str
    group: str
    profile: str | None
    restricted: bool
    admin: bool = False
    fields: Mapping[str, Mapping[str, Any]] = field(default=_EMPTY, compare=False)

    def fields_for(self, plugin_id: str) -> Mapping[str, Any]:
        return self.fields.get(plugin_id) or _EMPTY


_CURRENT: contextvars.ContextVar[AccessContext | None] = contextvars.ContextVar("fake_current_access", default=None)


def make_access(
    *,
    platform: str = "discord",
    scope_id: str = "111",
    group: str = "members",
    profile: str | None = "members",
    restricted: bool = True,
    admin: bool = False,
    fields: Mapping[str, Any] | None = None,
    namespace: str = "ctx_checkpoint",
) -> AccessContext:
    spaces = {namespace: MappingProxyType(copy.deepcopy(dict(fields)))} if fields else {}
    return AccessContext(platform, str(scope_id), group, profile, restricted, admin, MappingProxyType(spaces))


@contextmanager
def turn(access: AccessContext | None) -> Iterator[None]:
    """Run the block as a gateway turn whose ``current_access()`` is *access*."""
    token = _CURRENT.set(access)
    try:
        yield
    finally:
        _CURRENT.reset(token)


# -- secrets -----------------------------------------------------------------------------------


class SecretScope:
    """``agent.secret_scope.get_secret`` over a ContextVar mapping, with a read counter."""

    def __init__(self, base: Mapping[str, str] | None = None) -> None:
        self.var: contextvars.ContextVar[Mapping[str, str]] = contextvars.ContextVar(
            "fake_secret_scope", default=MappingProxyType(dict(base or {}))
        )
        self.reads: Counter[str] = Counter()
        self._lock = threading.Lock()

    def get_secret(self, name: str, default: str | None = None) -> str | None:
        with self._lock:
            self.reads[name] += 1
        return self.var.get().get(name, default)

    def set_base(self, values: Mapping[str, str]) -> None:
        self.var.set(MappingProxyType(dict(values)))

    @contextmanager
    def scoped(self, values: Mapping[str, str]) -> Iterator[None]:
        token = self.var.set(MappingProxyType(dict(values)))
        try:
            yield
        finally:
            self.var.reset(token)

    def total_reads(self) -> int:
        return sum(self.reads.values())


# -- the collector a memory provider's register(ctx) gets ---------------------------------------


class FakeCollector:
    """What ``register(ctx)`` of a memory plugin is handed: records every ``register_*`` call.
    ``register_access_fields`` exists on the instance only when the host has V8 (the real collector
    answers it itself, and only forwards it while the provider is active)."""

    def __init__(self, *, v8: bool, active: bool = True) -> None:
        self.calls: list[tuple[str, tuple[Any, ...], dict[str, Any]]] = []
        self.hooks: dict[str, list[Callable[..., Any]]] = {}
        self.providers: list[Any] = []
        self.access_fields: list[Mapping[str, Any]] = []
        self._v8 = v8
        self._active = active

    def register_memory_provider(self, provider: Any) -> None:
        self.calls.append(("register_memory_provider", (provider,), {}))
        self.providers.append(provider)

    def register_hook(self, name: str, callback: Callable[..., Any], **kwargs: Any) -> None:
        self.calls.append(("register_hook", (name, callback), kwargs))
        self.hooks.setdefault(name, []).append(callback)

    def register_access_fields(self, schema: Mapping[str, Any]) -> Any:
        self.calls.append(("register_access_fields", (schema,), {}))
        if not self._v8:
            raise AttributeError("register_access_fields")  # a pre-PR host's collector forwards nothing
        if self._active:
            self.access_fields.append(schema)
        return None

    def __getattr__(self, name: str) -> Any:
        if name.startswith("register_"):

            def record(*args: Any, **kwargs: Any) -> None:
                self.calls.append((name, args, kwargs))

            return record
        raise AttributeError(name)

    def called(self, name: str) -> int:
        return sum(1 for call in self.calls if call[0] == name)


# -- V5 ----------------------------------------------------------------------------------------


def v5_kwargs(
    *,
    scope_id: str | None = None,
    group: str | None = None,
    group_restricted: bool = False,
    fields: Mapping[str, Any] | None = None,
    restricted_profile: bool = False,
    truth_filter: bool = False,
) -> dict[str, Any]:
    """The five access kwargs of every ``initialize`` (all of them; ``truth_filter``: only true ones)."""
    out: dict[str, Any] = {
        "scope_id": scope_id,
        "access_group": group,
        "access_group_restricted": bool(group_restricted) if group else False,
        "access_fields": copy.deepcopy(dict(fields or {})),
        "restricted_profile": bool(restricted_profile),
    }
    if truth_filter:
        out = {k: v for k, v in out.items() if v}
    return out


# -- V4 ----------------------------------------------------------------------------------------


def hook_kwargs(
    *,
    platform: str = "discord",
    scope_id: str = "111",
    group: str = "members",
    restricted: bool = True,
    profile: str = "members",
    fields: Mapping[str, Mapping[str, Any]] | None = None,
    session_key: str = "agent:main:discord:group:111:222",
    user_id: str = "333",
) -> dict[str, Any]:
    """The hook's kwargs as ``gateway/access_prompt.py:_payload`` builds them."""
    return {
        "platform": platform,
        "scope_id": str(scope_id),
        "group": group,
        "restricted": bool(restricted),
        "profile": profile,
        "fields": copy.deepcopy(dict(fields or {})),
        "session_key": session_key,
        "user_id": user_id,
        "telemetry_schema_version": OBSERVER_SCHEMA_VERSION,
    }


@dataclass
class HookOutcome:
    answered: bool
    result: Any
    error: BaseException | None = None


async def ainvoke_hook_callback(callback: Callable[..., Any], *, timeout: float = 30.0, **kwargs: Any) -> HookOutcome:
    """One callback the way the core's dispatcher runs it (see the module text)."""
    kwargs = dict(kwargs, fields=copy.deepcopy(kwargs.get("fields") or {}))
    kwargs.setdefault("telemetry_schema_version", OBSERVER_SCHEMA_VERSION)
    try:
        if inspect.iscoroutinefunction(callback):
            try:
                return HookOutcome(True, await asyncio.wait_for(callback(**kwargs), timeout))
            except TimeoutError as exc:
                return HookOutcome(False, None, exc)
        loop = asyncio.get_running_loop()
        done: asyncio.Future[Any] = loop.create_future()
        ctx = contextvars.copy_context()

        def run() -> None:
            try:
                value = ctx.run(callback, **kwargs)
            except BaseException as exc:  # reported as the callback's failure
                loop.call_soon_threadsafe(_settle, done, None, exc)
            else:
                loop.call_soon_threadsafe(_settle, done, value, None)

        threading.Thread(target=run, name="hermes-hook-access_group_fields", daemon=True).start()
        return HookOutcome(True, await done)
    except asyncio.CancelledError as exc:
        task = asyncio.current_task()
        if task is not None and task.cancelling():
            raise
        return HookOutcome(False, None, exc)
    except BaseException as exc:
        return HookOutcome(False, None, exc)


def _settle(future: asyncio.Future[Any], value: Any, exc: BaseException | None) -> None:
    if future.done():
        return
    if exc is not None:
        future.set_exception(exc)
    else:
        future.set_result(value)


# -- installation ------------------------------------------------------------------------------


@dataclass
class Host:
    """The installed surface; ``v8`` says whether the class carries ``register_access_fields``."""

    v8: bool
    secrets: SecretScope
    module: types.ModuleType

    def collector(self, *, active: bool = True) -> FakeCollector:
        return FakeCollector(v8=self.v8, active=active)


def install(monkeypatch: Any, *, v8: bool = True, secrets: Mapping[str, str] | None = None) -> Host:
    """Patch the pinned Hermes with the PR's surface (``v8=False``: the pinned Hermes as it is, but
    with the fake secret scope)."""
    import agent.secret_scope as secret_scope
    import hermes_cli.plugins as plugins

    scope = SecretScope(secrets)
    monkeypatch.setattr(secret_scope, "get_secret", scope.get_secret)
    module = types.ModuleType("gateway.access_groups")
    module.AccessContext = AccessContext  # type: ignore[attr-defined]
    module.current_access = _CURRENT.get  # type: ignore[attr-defined]
    if v8:

        def register_access_fields(self: Any, schema: Mapping[str, Any]) -> None:
            return None

        monkeypatch.setattr(plugins.PluginContext, "register_access_fields", register_access_fields, raising=False)
        monkeypatch.setitem(sys.modules, "gateway.access_groups", module)
        import gateway

        monkeypatch.setattr(gateway, "access_groups", module, raising=False)
    else:
        monkeypatch.delattr(plugins.PluginContext, "register_access_fields", raising=False)
        monkeypatch.delitem(sys.modules, "gateway.access_groups", raising=False)
    return Host(v8=v8, secrets=scope, module=module)


# -- the core's field schema rules (hermes_cli/access_fields.py), for schema checks --------------

FIELD_TYPES = frozenset({"str", "int", "float", "bool", "list", "env_name"})
SPEC_KEYS = frozenset({"type", "description", "default"})
MAX_FIELDS = 16
FIELD_NAME = r"^[a-z][a-z0-9_]{0,63}$"
ENV_NAME = r"^[A-Z][A-Z0-9_]{0,63}$"


__all__ = [
    "ENV_NAME",
    "FIELD_NAME",
    "FIELD_TYPES",
    "MAX_FIELDS",
    "SPEC_KEYS",
    "AccessContext",
    "FakeCollector",
    "HookOutcome",
    "Host",
    "SecretScope",
    "ainvoke_hook_callback",
    "hook_kwargs",
    "install",
    "load_plugin",
    "make_access",
    "plugin_module",
    "turn",
    "v5_kwargs",
]
