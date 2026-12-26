"""A Hermes-shaped file world for the configuration manager's unit tests (no Hermes needed).

Profiles are directories under ``root``; ``config.yaml`` is read and written with PyYAML, a profile's ``.env`` with
:func:`load_env_file` in the place of Hermes' reader. The suite in ``tests/contract`` repeats the decisive cases
against Hermes' real reader, writer and loader.
"""

from __future__ import annotations

import sys
import types
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Optional

import yaml


def load_env_file(env_path: Path) -> dict[str, str]:
    """In the place of Hermes' ``.env`` reader (``agent.secret_scope.load_env_file``, the only code that opens a
    profile's ``.env`` for the plugin): ``NAME=value`` lines, an ``export`` prefix, ``#`` comments, quotes around a
    value; invalid UTF-8 read as latin-1; ``{}`` for a file it cannot open, as Hermes answers."""
    try:
        raw = Path(env_path).read_bytes()
    except OSError:
        return {}
    try:
        text = raw.decode("utf-8-sig")
    except UnicodeDecodeError:
        text = raw.decode("latin-1")
    out: dict[str, str] = {}
    for line in text.splitlines():
        line = line.strip()
        if line.startswith("export "):
            line = line[len("export "):].lstrip()
        name, sep, value = line.partition("=")
        if sep and name.strip() and not name.startswith("#"):
            out[name.strip()] = value.strip().strip("\"'")
    return out


@dataclass
class World:
    root: Path
    env: dict[str, str] = field(default_factory=dict)
    pid: Optional[int] = 4242
    started_at: Optional[float] = 0.0
    clock: float = 1000.0
    managed: Optional[str] = None
    served: Optional[tuple] = ("default", "members", "members2", "fresh", "owner")
    standalone: Optional[str] = None
    gateway_env: dict[str, str] = field(default_factory=dict)
    fail_write: set[str] = field(default_factory=set)
    writes: list[str] = field(default_factory=list)

    def home(self, profile: str) -> Path:
        return self.root if profile == "default" else self.root / "profiles" / profile

    def make_profile(self, name: str, config: Optional[dict] = None, *, plugin: bool = False) -> Path:
        """A profile; a :func:`member_profile_config` is completed for this home the way the plugin prepares it.
        ``plugin``: the plugin installed into the home and enabled in ``config``, as ``hermes -p <name> plugins
        install … --enable`` leaves a profile Hermes made (a member profile requires it; a prepared one has it)."""
        home = self.home(name)
        home.mkdir(parents=True, exist_ok=True)
        if isinstance(config, MemberConfig):
            config = prepared_member_config(name, home, config)
        elif plugin:
            config = with_plugin(home, config)
        if config is not None:
            self.write(name, config)
        return home

    def write(self, profile: str, config: dict) -> None:
        path = self.home(profile) / "config.yaml"
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(yaml.safe_dump(config, sort_keys=False), encoding="utf-8")

    def read(self, profile: str) -> dict:
        path = self.home(profile) / "config.yaml"
        if not path.is_file():
            return {}
        return yaml.safe_load(path.read_text(encoding="utf-8")) or {}

    def text(self, profile: str) -> str:
        return (self.home(profile) / "config.yaml").read_text(encoding="utf-8")

    def tick(self, seconds: float = 10.0) -> float:
        self.clock += seconds
        return self.clock

    def restart(self) -> None:
        """The gateway restarts: a new process, started now."""
        self.pid = (self.pid or 4000) + 1
        self.started_at = self.tick(5.0)
        self.tick(5.0)

    def install(self, monkeypatch, api) -> None:
        world = self

        def read_config_raw(home):
            path = Path(home) / "config.yaml"
            if not path.is_file():
                return {}
            data = yaml.safe_load(path.read_text(encoding="utf-8"))
            if data is None:
                return {}
            if not isinstance(data, dict):
                raise api.ConfigNotWritable(f"{path}: not a mapping")
            return data

        def write_config_raw(home, document):
            if world.managed:
                raise api.ConfigNotWritable(f"managed by {world.managed}")
            name = "default" if Path(home) == world.root else Path(home).name
            if name in world.fail_write:
                raise api.ConfigNotWritable(f"{home}: simulated failure")
            (Path(home) / "config.yaml").write_text(yaml.safe_dump(document, sort_keys=False), encoding="utf-8")
            world.writes.append(name)

        def config_as_written(home, document):
            return yaml.safe_dump(document, sort_keys=False).encode("utf-8")

        def profile_exists(name, root=None):
            return name == "default" or (world.home(name).is_dir())

        monkeypatch.setattr(api, "default_root", lambda: world.root)
        monkeypatch.setattr(api, "read_config_raw", read_config_raw)
        monkeypatch.setattr(api, "write_config_raw", write_config_raw)
        monkeypatch.setattr(api, "config_as_written", config_as_written)
        monkeypatch.setattr(api, "profile_exists", profile_exists)
        monkeypatch.setattr(api, "env_values", lambda home, keys: {k: world.env[k] for k in keys if k in world.env})
        monkeypatch.setattr(api, "managed_system", lambda: world.managed)
        monkeypatch.setattr(api, "live_gateway_pid", lambda home: world.pid)
        monkeypatch.setattr(api, "gateway_record", lambda home: None if world.pid is None else {
            "pid": world.pid, "served_profiles": list(world.served) if world.served is not None else None,
            "multiplex_standalone_reason": world.standalone})
        monkeypatch.setattr(api, "process_environ", lambda pid, keys: {k: v for k, v in world.gateway_env.items()
                                                                        if k in keys})
        monkeypatch.setattr(api, "process_started_at", lambda pid: world.started_at)
        monkeypatch.setattr(api, "now", lambda: world.clock)
        monkeypatch.setattr(api, "project_root", lambda: None)
        # Asked only where a test makes Hermes available: a Hermes that knows no toolset beside the plugin's
        # (its resolver, where a test stubs it, says what it turns on).
        monkeypatch.setattr(api, "toolset_names", lambda: frozenset())
        # Hermes' .env reader where the plugin imports it (dsp.hermes_api.dotenv_values); only that module is put in
        # place, so every other Hermes import still finds no Hermes.
        reader = types.ModuleType("agent.secret_scope")
        reader.load_env_file = load_env_file
        monkeypatch.setitem(sys.modules, "agent.secret_scope", reader)

    def now(self) -> float:
        return self.clock


class MemberConfig(dict):
    """The top-level keys a test puts over a prepared member profile (see :func:`member_profile_config`)."""


def member_profile_config(**overrides: Any) -> MemberConfig:
    """A member profile's config.yaml as the plugin prepares it, the plugin enabled, then ``overrides`` (whole
    top-level keys). :meth:`World.make_profile` completes it for the profile's home."""
    return MemberConfig(overrides)


def with_plugin(home: Path, config: Optional[dict]) -> dict:
    """``config`` (a copy) with the plugin installed into ``home`` and named in ``plugins.enabled``."""
    from fakes.hermes_homes import PLUGIN, install_plugin

    install_plugin(Path(home) / "plugins" / PLUGIN)
    config = dict(config or {})
    section = dict(config.get("plugins") or {})
    section["enabled"] = list(dict.fromkeys([*(section.get("enabled") or []), PLUGIN]))
    config["plugins"] = section
    return config


def prepared_member_config(name: str, home: Path, overrides: dict) -> dict:
    """The production path: the plugin installed into the profile's home (as ``hermes -p <profile> plugins install``
    places it, which the member-profile check requires), its own wish for a member profile (``member_wish``)
    reconciled into a file that enables the plugin, and the working directory created by ``workspace.create``; then
    ``overrides``."""
    from dsp.managed import workspace
    from dsp.managed.desired import member_wish
    from dsp.managed.reconcile import reconcile

    config = with_plugin(home, None)
    reconcile(config, {"lists": {}, "scalars": {}}, member_wish(name, home))
    workspace.create(home)
    config.update(overrides)
    return config
