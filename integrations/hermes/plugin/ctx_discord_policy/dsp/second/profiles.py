"""Which member profiles are switched on, what their fronts are called, and what the plugin keeps for them.

The switch is the operator's setting ``member_second_hermes`` of the default profile, read like the operator list on every
decision. What does not change with it stands in one file under the plugin's folder: the relay's port and a key per
profile, made once by an apply and kept (a new key would begin a conversation anew whose last turn was broken off).
"""

from __future__ import annotations

import hashlib
import json
import logging
import os
import secrets
import socket
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Optional

from .. import config, hermes_api

logger = logging.getLogger("ctx_discord_policy")

SETTING = "member_second_hermes"
RECORD = "second_hermes.json"
SUFFIX = "-front"
NAME_MAX = 64                       # Hermes' profile names
LOWEST_PORT = 20000


class RecordError(RuntimeError):
    """The plugin's file of ports and keys is there and cannot be read: nobody can say what belongs to whom."""


@dataclass(frozen=True)
class Record:
    port: int = 0                   # the relay's; 0: none chosen yet
    keys: dict[str, str] = field(default_factory=dict)      # member profile -> key


def chosen(root: Any) -> tuple[str, ...]:
    """The member profiles named in the setting. Where it cannot be read: those an apply gave a front, so an unreadable
    ``config.yaml`` does not bring members' turns back into the gateway."""
    try:
        raw = config.raw_setting(root, SETTING)
        entries, _ = config.list_entries(raw)
    except Exception as exc:  # noqa: BLE001 -- the default profile's config.yaml, or a value that is no list
        kept = tuple(sorted(load(root).keys))
        if kept:
            logger.warning("ctx_discord_policy: settings.%s cannot be read (%s); it counts as before: %s", SETTING, exc,
                           ", ".join(kept))
        return kept
    names = [entry.strip() for entry in entries if isinstance(entry, str)]
    return tuple(dict.fromkeys(name for name in names if hermes_api.valid_profile_name(name) and name != "default"))


def without_effect(root: Any) -> list[str]:
    """The entries of the setting that name no profile Hermes has, for whoever wrote them."""
    try:
        entries, _ = config.list_entries(config.raw_setting(root, SETTING))
    except Exception as exc:  # noqa: BLE001 -- as in chosen()
        return [f"the setting cannot be read ({exc})"]
    there = [name for name in chosen(root) if hermes_api.profile_exists(name, Path(root))]
    return [f"{entry!r} is no profile that members could be routed to" for entry in entries
            if not isinstance(entry, str) or entry.strip() not in there]


def front_name(profile: str) -> str:
    """The front of member profile ``profile``. A name too long for Hermes is cut and told apart by its hash."""
    if len(profile) + len(SUFFIX) <= NAME_MAX:
        return profile + SUFFIX
    mark = hashlib.sha256(profile.encode()).hexdigest()[:8]
    return f"{profile[:NAME_MAX - len(SUFFIX) - 9]}-{mark}{SUFFIX}"


def fronts(root: Any) -> dict[str, str]:
    """front -> the member profile behind it, for every profile that is switched on."""
    return {front_name(name): name for name in chosen(root)}


def switched_on(profile: str, root: Any) -> bool:
    return profile in chosen(root)


def path(root: Any) -> Path:
    return hermes_api.plugin_data_dir(root) / RECORD


def load(root: Any) -> Record:
    """Empty without the file. Raises :class:`RecordError` where it cannot be read."""
    try:
        said = json.loads(path(root).read_text(encoding="utf-8"))
        return Record(int(said["port"]), {str(k): str(v) for k, v in said["keys"].items() if v})
    except FileNotFoundError:
        return Record()
    except (OSError, ValueError, KeyError, TypeError, AttributeError) as exc:
        raise RecordError(f"{path(root)} cannot be read ({type(exc).__name__}: {exc})") from exc


def ensure(root: Any, names: tuple[str, ...]) -> Record:
    """:func:`load`, with a port and a key for each of ``names``: what is missing is made and written. The caller holds the
    configuration's lock. A key is never replaced and never dropped."""
    record = load(root)
    port = record.port or _free_port()
    keys = {**{name: secrets.token_hex(32) for name in names}, **record.keys}
    if (port, keys) == (record.port, record.keys):
        return record
    file = path(root)
    file.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    fresh = file.with_name(file.name + ".new")
    fresh.unlink(missing_ok=True)
    handle = os.open(fresh, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    with os.fdopen(handle, "w", encoding="utf-8") as out:
        json.dump({"port": port, "keys": keys}, out, indent=1)
        out.flush()
        os.fsync(out.fileno())
    os.replace(fresh, file)
    return Record(port, keys)


def _free_port() -> int:
    """One nobody has now, below those the system hands out by itself: one of these could be anybody's outgoing connection
    at the next start of the gateway."""
    first = 32768
    try:
        first = int(Path("/proc/sys/net/ipv4/ip_local_port_range").read_text(encoding="ascii").split()[0])
    except (OSError, ValueError, IndexError):           # no Linux: its ranges begin higher
        pass
    lowest = min(LOWEST_PORT, max(1024, first // 2))
    for _ in range(200):
        port = lowest + secrets.randbelow(max(1, first - lowest))
        if free(port):
            return port
    raise OSError(f"no free port between {lowest} and {first}")


def free(port: int) -> bool:
    with socket.socket() as sock:
        try:
            sock.bind(("127.0.0.1", port))
            return True
        except OSError:
            return False


def url(record: Record) -> str:
    return f"http://127.0.0.1:{record.port}"


def member_folder(root: Any, profile: str) -> Path:
    """What the broker keeps of one member profile: the second Hermes' home and conversations are below it."""
    return hermes_api.plugin_data_dir(root) / "members" / profile


def broker_folder(root: Any) -> Path:
    return hermes_api.plugin_data_dir(root) / "broker"


def behind(front: Optional[str], root: Any) -> Optional[str]:
    """The member profile behind ``front``; None for a name that is no front."""
    return None if not front or not front.endswith(SUFFIX) else fronts(root).get(front)
