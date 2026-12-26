"""Real Hermes plugin managers over temporary homes (contract tests only)."""

from __future__ import annotations

import json
import shutil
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
    """What Hermes' gateway leaves in ``home`` as it ends by itself. A test that lets members in says that one ran, and has none:
    without a word of it, one may run all the same (``dsp.managed.running.unnamed``)."""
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
