"""What the plugin itself put into Hermes' configuration (``plugin-data/ctx_discord_policy/managed.json``).

The ledger is the plugin's claim of ownership. Per profile file it records, for list keys, the entries the
plugin **added** (an entry that was there before is not the plugin's and is never removed by it); for single
values, the value before the plugin's first write (or that there was none) and the value it wrote; the parent
mappings it created. Routes carry their own mark (the ``ctx_discord_policy:`` name prefix); the ledger keeps
when each route was last written, which decides when it is in force (``liveness``).

The ledger is written before the configuration it describes (an intent record): a crash between the two
leaves the ledger claiming an entry the file lacks, which the next reconcile corrects; never a file entry the
plugin would not recognise as its own.
"""

from __future__ import annotations

import copy
import json
from pathlib import Path
from typing import Any

from ..store.file import _write_atomic

SCHEMA = 1
FILENAME = "managed.json"
LOCKNAME = "managed.lock"


def empty() -> dict[str, Any]:
    return {"schema": SCHEMA, "files": {}, "routes": {}}


def load(directory: Path) -> dict[str, Any]:
    path = Path(directory) / FILENAME
    if not path.is_file():
        return empty()
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError) as exc:
        raise LedgerError(f"{path} cannot be read ({exc}); nothing is changed until it is repaired or removed "
                          "(removing it makes the plugin treat its earlier entries as foreign)") from exc
    if not isinstance(data, dict) or data.get("schema") != SCHEMA:
        raise LedgerError(f"{path} has an unknown format; nothing is changed")
    data.setdefault("files", {})
    data.setdefault("routes", {})
    return data


def save(directory: Path, data: dict[str, Any]) -> None:
    _write_atomic(Path(directory) / FILENAME, data)


class LedgerError(RuntimeError):
    pass


def file_entry(ledger: dict[str, Any], profile: str) -> dict[str, Any]:
    files = ledger.setdefault("files", {})
    entry = files.setdefault(profile, {})
    entry.setdefault("lists", {})
    entry.setdefault("scalars", {})
    return entry


def prune(ledger: dict[str, Any]) -> None:
    for profile in list(ledger.get("files", {})):
        entry = ledger["files"][profile]
        if not entry.get("lists") and not entry.get("scalars") and not entry.get("routes"):
            del ledger["files"][profile]


def clone(ledger: dict[str, Any]) -> dict[str, Any]:
    return copy.deepcopy(ledger)
