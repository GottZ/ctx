"""The front of a member profile: a Hermes profile whose every file the plugin writes, and nobody else.

It holds the relay's address and key and the plugin itself, no provider key and no login. That is not enough: Hermes gives
a profile without a key those of the default profile's logins. So the front names a model all the same, at an address of the
relay's where there is none, and turns off what Hermes would ask a model for beside the turn (:data:`NOTHING_HERE`). The
relay's address stands in ``config.yaml`` and in ``.env`` (Hermes takes either): with one of the files gone the message still
goes to the relay, and there it gets no answer.

:func:`problems` compares what is there with what the plugin writes, byte for byte: no rule about contents, nothing of it
is parsed. A front that differs lets nobody through until it is written again (:func:`write`): by an apply, and by the
gateway itself when the bot connects and every half minute after that (:func:`mend`), as ``hermes update`` rewrites the
configuration of every profile.

The files are not enough while nothing is loaded: Hermes reads them for every turn, so with both gone a turn would run in the
gateway as in any profile without a configuration. The plugin's copy in the front ends such a turn, and once loaded it stays,
whatever becomes of the files. So it is loaded before a message can come (:func:`load`), not with the first one; and where
Hermes loads the front's plugins anew, the copy that goes writes the files first (:func:`last_look`), so another one comes.
"""

from __future__ import annotations

import json
import logging
import os
import shutil
import stat
import threading
from pathlib import Path
from typing import Any, Optional

from .. import hermes_api
from ..managed import allowed, withdraw, workspace
from ..managed.desired import PLUGIN
from . import profiles

logger = logging.getLogger("ctx_discord_policy")

OPEN = ("The profile that members of {profile} are led to has lost its config.yaml and its .env, they cannot be written again, "
        "and the plugin is not loaded there. Until that is mended, Hermes answers those members in this gateway, with a login of "
        "the default profile and with tools that run commands and read files on this machine. Stop the gateway, then see to it "
        "that its user can write in {folder}.")
_OPEN: set[str] = set()                             # fronts the operators were told about, until one is closed again
_MENDING = threading.Lock()

HEAD = "# Written by the plugin ctx_discord_policy, for nobody else to edit: "
MARKER = Path(workspace.DIRNAME) / "front"           # a file that says whose the folder is, whatever became of the others
NO_MODEL = "none-in-this-profile"
# What Hermes asks a model for by itself, beside a turn: none of it happens in a front.
NOTHING_HERE: dict[str, Any] = {
    "agent.image_input_mode": "native",                 # else another model describes the picture first
    "stt.enabled": False,
    "compression.enabled": False,
    "curator.enabled": False,
    "auxiliary.title_generation.enabled": False,
}
# What Hermes would take a model's login or a second configuration from. The plugin writes none of them.
NOT_HERE = ("auth.json", ".op.env", "gateway.json")


def home(profile: str, root: Any) -> Path:
    return hermes_api.profile_home(profiles.front_name(profile), Path(root))


def homes_of_pictures(profile: str, root: Any) -> dict[str, Path]:
    """The profiles in whose cache a picture may be that was sent to the front of ``profile``: Hermes' Discord adapter is the
    bot's and puts it there before the message has a profile; after that it moves what a turn needs to that turn's."""
    return {"bot": Path(root), "front": home(profile, root)}


def wanted(profile: str, root: Any, record: profiles.Record) -> dict[str, bytes]:
    """The front's files. ``record`` has a port and a key for ``profile``."""
    config: dict[str, Any] = {}
    nowhere = {"provider": "custom", "default": NO_MODEL, "base_url": f"{profiles.url(record)}/{NO_MODEL}/v1",
               "api_key": NO_MODEL}
    values = {**allowed.required_values(workspace.path(home(profile, root)), hermes_api.default_config()), **NOTHING_HERE,
              "model": nowhere}
    version = hermes_api.config_version()
    if version is not None:                             # else the next ``hermes update`` migrates the file
        values["_config_version"] = version
    for key, value in values.items():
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
    return folder.name.endswith(profiles.SUFFIX) and (folder / MARKER).is_file()


def problems(profile: str, root: Any) -> list[str]:
    """Why members of ``profile`` may not be let in through its front now."""
    folder, again = home(profile, root), "the gateway or an operator's apply writes it again"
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
    (folder / MARKER).parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    if os.name == "posix":
        os.chmod(folder, 0o700)
    changed = unlike(profile, root)
    (folder / MARKER).touch(mode=0o600)                 # first: a run that ends here has made a front
    for name, content in wanted(profile, root, record).items():
        if name in changed:
            _put(folder / name, content)
    if workspace.inspect(folder)[0] == workspace.MISSING:
        workspace.create(folder)
    if not _plugin_there(folder, root):
        _place_plugin(folder / "plugins" / PLUGIN, _source(root))
    return changed


def mend(root: Any) -> None:
    """What an apply set up and something else has changed since is written again. Nothing is set up here that no apply did,
    and a folder that is no front of the plugin's is left alone."""
    for profile in profiles.chosen(root):
        if _again(root, profile):
            load(root, profile)                         # Hermes may have looked for its plugins meanwhile, and found none


def _again(root: Any, profile: str) -> bool:
    """:func:`mend` for one profile, as far as its files go; whether there was something to write. Hermes calls this with its
    plugins locked (:func:`last_look`), so nothing here loads any, and nobody waits for that lock who holds this one."""
    with _MENDING:                                      # of this copy's threads one at a time; the other copy: _fresh
        if profile not in profiles.load(root).keys or not unlike(profile, root):
            return False
        folder = home(profile, root)
        try:
            changed = write(profile, root)
            logger.warning("ctx_discord_policy: %s was not what the plugin had written there (%s) and has been written again",
                           folder, ", ".join(changed))
        except (OSError, ValueError, profiles.RecordError) as exc:
            logger.warning("ctx_discord_policy: %s is not what the plugin had written there, and it cannot be written again: %s",
                           folder, exc)
        return True


def last_look(front: str, root: Any) -> None:
    """Called by the copy of the plugin in ``front`` when Hermes unloads it: before Hermes loads a profile's plugins anew it
    unloads those that are there, and only then reads which ones the profile has. So the files are there when it reads them,
    whatever became of them, and the copy that ends a turn in the gateway comes back in the same step."""
    profile = profiles.behind(front, root)
    if profile is not None:
        _again(root, profile)


def load(root: Any, only: Optional[str] = None) -> None:
    """The plugins of every front, or of that of ``only``, are loaded in this process, the plugin's own copy among them:
    Hermes would do it itself, later. Costs nothing where they are. Where the plugin does not load, a front whose files are
    there still leads every message to the relay, which answers none; one without them is :data:`OPEN`, and the operators are
    told."""
    for profile in profiles.chosen(root) if only is None else (only,):
        folder = home(profile, root)
        if not folder.is_dir():                         # Hermes serves no such profile
            continue
        try:
            loaded = hermes_api.load_plugins(folder)
        except Exception:  # health: allow BLE001 -- another plugin's code runs here too; the other fronts' turn comes
            logger.exception("ctx_discord_policy: loading the plugins of %s failed", folder)
            loaded = False
        if loaded:
            _OPEN.discard(str(folder))
        elif {"config.yaml", ".env"} <= set(unlike(profile, root)):
            said = OPEN.format(profile=profile, folder=folder)
            logger.error("ctx_discord_policy: %s", said)
            if str(folder) not in _OPEN:
                _OPEN.add(str(folder))
                withdraw.tell_operators(Path(root), said, f"{folder}, which is open")
        else:
            logger.warning("ctx_discord_policy: the plugin does not load in %s; members of profile %r get no answers", folder,
                           profile)


def _listed(folder: Path) -> list[str]:
    try:
        return os.listdir(folder)
    except NotADirectoryError:
        return [folder.name]


def _fresh(file: Path) -> Path:
    """A name beside ``file`` that nobody else writes to: the copies of the plugin in the bot's profile and in the front are two
    modules with a lock each, and both may write at the same time. What they write is the same."""
    return file.with_name(f"{file.name}.{os.getpid()}.{threading.get_ident()}.new")


def _put(file: Path, content: bytes) -> None:
    fresh = _fresh(file)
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
    if place.is_dir() and not place.is_symlink():
        shutil.rmtree(place)
    fresh = _fresh(place.parents[1] / place.name)       # not among the plugins, where Hermes might come by
    try:
        fresh.unlink(missing_ok=True)
        fresh.symlink_to(source.resolve(), target_is_directory=True)
        os.replace(fresh, place)
    except OSError:
        if os.name == "posix":
            raise
        # Windows without the right to make links
        place.unlink(missing_ok=True)
        shutil.copytree(source, place, ignore=shutil.ignore_patterns("__pycache__", "tests"))
