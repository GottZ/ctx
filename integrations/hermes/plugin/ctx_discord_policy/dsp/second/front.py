"""The front of a member profile: a Hermes profile whose every file the plugin writes, and nobody else.

It holds the relay's address and key and the plugin itself. It has no model, no provider key and no login, so a turn that
came to run here for whatever reason would have nothing to run with. The address stands in ``config.yaml`` and in ``.env``
(Hermes takes either): with one of the files gone the message still goes to the relay, and there it gets no answer.

:func:`problems` compares what is there with what the plugin writes, byte for byte: no rule about contents, nothing of it
is parsed. A front that differs lets nobody in until an apply has written it again (:func:`write`).
"""

from __future__ import annotations

import json
import os
import shutil
import stat
from pathlib import Path
from typing import Any

from .. import hermes_api
from ..managed import allowed, workspace
from ..managed.desired import PLUGIN
from . import profiles

HEAD = "# Written by the plugin ctx_discord_policy, for nobody else to edit: "
# What Hermes would take a model's login or a second configuration from. The plugin writes none of them.
NOT_HERE = ("auth.json", ".op.env", "gateway.json")


def home(profile: str, root: Any) -> Path:
    return hermes_api.profile_home(profiles.front_name(profile), Path(root))


def wanted(profile: str, root: Any, record: profiles.Record) -> dict[str, bytes]:
    """The front's files. ``record`` has a port and a key for ``profile``."""
    config: dict[str, Any] = {}
    for key, value in allowed.required_values(workspace.path(home(profile, root))).items():
        *above, last = key.split(".")
        at = config
        for part in above:
            at = at.setdefault(part, {})
        at[last] = value
    config.setdefault("plugins", {})["enabled"] = [PLUGIN]
    config.setdefault("gateway", {})["proxy_url"] = profiles.url(record)
    head = f"{HEAD}members' turns of profile {profile} pass through here.\n"
    return {"config.yaml": (head + json.dumps(config, indent=1) + "\n").encode(),
            ".env": (head + f"GATEWAY_PROXY_URL={profiles.url(record)}\n"
                            f"GATEWAY_PROXY_KEY={record.keys[profile]}\n").encode()}


def is_one(folder: Path) -> bool:
    """Whether the profile at ``folder`` is a front the plugin made, for whichever profile and whether or not it is
    switched on now."""
    if not folder.name.endswith(profiles.SUFFIX):
        return False
    try:
        return hermes_api.read_small(folder / "config.yaml").startswith(HEAD.encode())
    except (OSError, ValueError):
        return False


def problems(profile: str, root: Any) -> list[str]:
    """Why members of ``profile`` may not be let in through its front now."""
    folder, again = home(profile, root), "an operator's apply writes it again"
    try:
        record = profiles.load(root)
    except profiles.RecordError as exc:
        return [str(exc)]
    if not record.port or profile not in record.keys:
        return [f"its front {folder.name!r} has not been set up; an operator's apply does that"]
    try:
        found = os.lstat(folder)
        if not stat.S_ISDIR(found.st_mode):
            return [f"{folder} is no folder of its own; remove it, then {again}"]
        if os.name == "posix" and (found.st_uid != os.geteuid() or found.st_mode & 0o077):
            return [f"{folder} belongs to somebody else or is open to others; {again}"]
        for name, content in wanted(profile, root, record).items():
            try:
                same = hermes_api.read_small(folder / name) == content
            except (OSError, ValueError):
                same = False
            if not same:
                return [f"{folder / name} is not what the plugin wrote there (missing or changed); {again}"]
        for name in NOT_HERE:
            if os.path.lexists(folder / name):
                return [f"{folder / name} is there, and the plugin did not write it: a front has no login and no other "
                        "configuration; move it away"]
        if not _plugin_there(folder, root):
            return [f"{folder / 'plugins' / PLUGIN} is not the plugin as the bot's profile has it; {again}"]
    except OSError as exc:
        return [f"its front cannot be looked at ({hermes_api.shown(exc)}); {again}"]
    return []


def unlike(profile: str, root: Any) -> list[str]:
    """The paths :func:`write` would write."""
    folder = home(profile, root)
    out = []
    try:
        record = profiles.load(root)
        if profile in record.keys and record.port:
            files = wanted(profile, root, record)
        else:
            files = {"config.yaml": b"", ".env": b""}
        for name, content in files.items():
            try:
                same = hermes_api.read_small(folder / name) == content
            except (OSError, ValueError):
                same = False
            if not same:
                out.append(name)
    except profiles.RecordError:
        return ["config.yaml", ".env"]
    if not _plugin_there(folder, root):
        out.append(f"plugins/{PLUGIN}")
    return out


def write(profile: str, root: Any) -> list[str]:
    """Create the front, or make it again what the plugin wants; the paths it wrote. Raises ``OSError`` or ``ValueError``,
    and :class:`.profiles.RecordError`. A profile of that name the plugin did not make is left alone."""
    folder = home(profile, root)
    if os.path.lexists(folder) and not is_one(folder) and any(_listed(folder)):
        raise ValueError(f"there is a profile {folder.name!r} that this plugin did not make, and members of {profile!r} "
                         "need one of that name; rename or remove it")
    record = profiles.ensure(root, (profile,))
    folder.mkdir(parents=True, exist_ok=True, mode=0o700)
    if os.name == "posix":
        os.chmod(folder, 0o700)
    changed = unlike(profile, root)
    # The configuration first: it is what tells a front from anybody's profile, also after a run that ends here.
    for name, content in wanted(profile, root, record).items():
        if name in changed:
            _put(folder / name, content)
    if workspace.inspect(folder)[0] == workspace.MISSING:
        workspace.create(folder)
    if not _plugin_there(folder, root):
        _place_plugin(folder / "plugins" / PLUGIN, _source(root))
    return changed


def _listed(folder: Path) -> list[str]:
    try:
        return os.listdir(folder)
    except NotADirectoryError:
        return [folder.name]


def _put(file: Path, content: bytes) -> None:
    fresh = file.with_name(file.name + ".new")
    fresh.unlink(missing_ok=True)
    handle = os.open(fresh, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    with os.fdopen(handle, "wb") as out:
        out.write(content)
    os.replace(fresh, file)


def _source(root: Any) -> Path:
    """The plugin as the bot's profile has it installed; where that is not under the Hermes root, this code's folder."""
    installed = Path(root) / "plugins" / PLUGIN
    return installed if (installed / "plugin.yaml").is_file() else Path(__file__).resolve().parents[2]


def _plugin_there(folder: Path, root: Any) -> bool:
    place, source = folder / "plugins" / PLUGIN, _source(root)
    try:
        return place.resolve(strict=True) == source.resolve() or (os.name != "posix" and hermes_api.read_small(
            place / "plugin.yaml") == hermes_api.read_small(source / "plugin.yaml"))
    except (OSError, ValueError, RuntimeError):         # RuntimeError: a loop of links, on Python 3.12 and older
        return False


def _place_plugin(place: Path, source: Path) -> None:
    """A link to the bot profile's copy: one install, one version, and no update that forgets the front."""
    place.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    if place.is_symlink() or place.is_file():
        place.unlink()
    elif place.is_dir():
        shutil.rmtree(place)
    try:
        place.symlink_to(source.resolve(), target_is_directory=True)
    except OSError:
        if os.name == "posix":
            raise
        # Windows without the right to make links
        shutil.copytree(source, place, ignore=shutil.ignore_patterns("__pycache__", "tests"))
