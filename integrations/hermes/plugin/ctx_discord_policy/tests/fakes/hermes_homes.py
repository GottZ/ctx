"""Real Hermes plugin managers over temporary homes (contract tests only)."""

from __future__ import annotations

import json
import shutil
import sys
from datetime import datetime, timezone
from pathlib import Path

REPO = Path(__file__).resolve().parents[2]
PLUGIN = "ctx_discord_policy"


def install_plugin(target: Path) -> Path:
    """The plugin as ``hermes plugins install`` places it (runtime files; no tests); over a copy already there too."""
    target.mkdir(parents=True, exist_ok=True)
    for name in ("__init__.py", "plugin.yaml"):
        shutil.copy2(REPO / name, target / name)
    for folder in ("dsp", "dashboard"):
        if (REPO / folder).is_dir():
            shutil.copytree(REPO / folder, target / folder, ignore=shutil.ignore_patterns("__pycache__"),
                            dirs_exist_ok=True)
    return target


def gateway_ended(home: Path) -> None:
    """What Hermes' gateway leaves in ``home`` as it ends by itself, and the plugin's record of it: its service set nothing. A test
    that lets members in says that one ran, and has none: without a word of it, one may run all the same
    (``dsp.managed.running.unnamed``), and what the next one is started with is not known (``Known.unsure``)."""
    from dsp import hermes_api
    from dsp.managed import running

    (home / "gateway.lock").touch()
    folder = hermes_api.plugin_data_dir(home)
    folder.mkdir(parents=True, exist_ok=True)
    (folder / running.FILENAME).write_text(json.dumps({
        "pid": 2 ** 22 + 1, "started_at": 1.0, "mark": 1, "system": hermes_api.system_start(), "salt": "", "first": None, "last": {},
        "lock": (home / "gateway.lock").stat().st_ino, "held": [], "given": {"gates": {}, "named": {},
        "managed": {"named": "", "is": None}, "sources": {}}}), "utf-8")
    (home / "gateway_state.json").write_text(json.dumps({
        "pid": 1, "start_time": 1, "gateway_state": "stopped", "updated_at": datetime.now(timezone.utc).isoformat()}), "utf-8")


def link_plugin(home: Path, plugin_dir: Path) -> None:
    (home / "plugins").mkdir(parents=True, exist_ok=True)
    (home / "plugins" / PLUGIN).symlink_to(plugin_dir, target_is_directory=True)


def load_in(home: Path):
    from hermes_cli import plugins
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    token = set_hermes_home_override(str(home))
    try:
        manager = plugins.get_plugin_manager()
        manager.discover_and_load(force=True)
        return manager
    finally:
        reset_hermes_home_override(token)


def gateway_says(runner) -> None:
    """The running gateway's home channels, as every loaded copy of the plugin learns them from a message
    (``pre_gateway_dispatch``), for a test that has a turn without its message."""
    for name, module in list(sys.modules.items()):
        if name.endswith("dsp.turn.homes"):
            module.note(runner)


def edit_config(home: Path, edit) -> None:
    """``edit(document)`` on ``home``'s config.yaml, read and written by Hermes."""
    from hermes_cli.config import atomic_config_replace, read_user_config_raw
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    token = set_hermes_home_override(str(home))
    try:
        doc = read_user_config_raw(home / "config.yaml")
        edit(doc)
        atomic_config_replace(home / "config.yaml", doc)
    finally:
        reset_hermes_home_override(token)
