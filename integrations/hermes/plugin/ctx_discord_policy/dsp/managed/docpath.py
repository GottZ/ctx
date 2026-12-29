"""Where Hermes reads each key the plugin manages, and how a value of it is read and written.

Placement follows Hermes' loader (``gateway/config_loader.py``):

* ``multiplex_profiles`` and ``profile_routes``: a root key wins over the same key under ``gateway:``
  (``_bridge_lookup``). The plugin writes where the key already is (root first), else at the root.
* ``discord.<key>``: Hermes reads a Discord key from several places and merges them
  (``merge_platform_sections``, ``_authored_wins``, ``_bridged_keys``): the root ``discord:`` block and its
  ``extra:``, ``platforms.discord`` and its ``extra:``, ``gateway.platforms.discord`` and its ``extra:``,
  ``gateway.discord`` and its ``extra:``. The plugin manages a key only where it is set in at most one of
  them: there, if it is set; else in the root ``discord:`` block when one exists (all its keys reach the
  adapter), else in the ``extra:`` of the first nested block that exists (``platforms.discord``,
  ``gateway.platforms.discord``, ``gateway.discord``), else in a new root ``discord:`` block. A key set in
  two places is a :class:`Conflict`. The contract suite checks each layout against Hermes' real loader, and
  the CLI reads the result back through it.
* everything else: the dotted path as written (``approvals.approvers``, ``gateway.strict``,
  ``platform_toolsets.discord``).

List values keep the form they have: a YAML list stays a list, comma-separated text stays text (entries
appended with a comma), a JSON list written as text is parsed and written back as JSON text.
"""

from __future__ import annotations

import json
from typing import Any, Iterable, Optional

from ..plain import same

Path_ = tuple[str, ...]

ROOT_OR_GATEWAY = frozenset({"multiplex_profiles", "profile_routes"})
DISCORD_PREFIX = "discord."


def get(doc: Any, path: Path_) -> tuple[bool, Any]:
    node = doc
    for part in path:
        if not isinstance(node, dict) or part not in node:
            return False, None
        node = node[part]
    return True, node


def _is_map(value: Any) -> bool:
    return isinstance(value, dict)


def set_(doc: dict, path: Path_, value: Any) -> list[Path_]:
    """Set ``path`` to ``value``; returns the parent mappings this call created (outermost first)."""
    created: list[Path_] = []
    node = doc
    for index, part in enumerate(path[:-1]):
        child = node.get(part) if _is_map(node) else None
        if not _is_map(child):
            if child is not None:
                raise ValueError(f"{'.'.join(path[:index + 1])} is not a mapping; refusing to replace it")
            node[part] = {}
            created.append(tuple(path[:index + 1]))
        node = node[part]
    node[path[-1]] = value
    return created


def delete(doc: dict, path: Path_, created: Iterable[Path_] = ()) -> None:
    """Delete ``path``; then drop each parent in ``created`` that is now empty (innermost first)."""
    found, _ = get(doc, path[:-1])
    if found:
        parent = get(doc, path[:-1])[1] if path[:-1] else doc
        if _is_map(parent):
            parent.pop(path[-1], None)
    delete_empty(doc, created)


def delete_empty(doc: dict, created: Iterable[Path_]) -> None:
    """Drop each mapping in ``created`` that is empty now (innermost first)."""
    for parent_path in sorted({tuple(p) for p in created}, key=len, reverse=True):
        ok, node = get(doc, parent_path)
        if ok and _is_map(node) and not node:
            holder = get(doc, parent_path[:-1])[1] if parent_path[:-1] else doc
            if _is_map(holder):
                holder.pop(parent_path[-1], None)


class Conflict(ValueError):
    """A key the plugin manages is set in more than one place Hermes reads it from."""


DISCORD_BLOCKS: tuple[Path_, ...] = (("discord",), ("platforms", "discord"), ("gateway", "platforms", "discord"),
                                     ("gateway", "discord"))


def discord_places(doc: Any, name: str) -> list[Path_]:
    """Every path in ``doc`` that sets Discord key ``name``."""
    found = []
    for block in DISCORD_BLOCKS:
        for path in (block + (name,), block + ("extra", name)):
            if get(doc, path)[0]:
                found.append(path)
    return found


def locate(doc: Any, key: str) -> Path_:
    """The path the plugin writes ``key`` (dotted) to in ``doc`` (see module docstring)."""
    if key in ROOT_OR_GATEWAY:
        if _is_map(doc) and key in doc:
            return (key,)
        gateway = doc.get("gateway") if _is_map(doc) else None
        if _is_map(gateway) and key in gateway:
            return ("gateway", key)
        return (key,)
    if key.startswith(DISCORD_PREFIX):
        name = key[len(DISCORD_PREFIX):]
        places = discord_places(doc, name)
        if len(places) > 1:
            raise Conflict(f"discord {name} is set in {len(places)} places ({', '.join('.'.join(p) for p in places)}); "
                           "keep one of them, then try again")
        if places:
            return places[0]
        if _is_map(get(doc, ("discord",))[1]):
            return ("discord", name)
        for block in DISCORD_BLOCKS[1:]:
            if _is_map(get(doc, block)[1]):
                return block + ("extra", name)
        return ("discord", name)
    return tuple(key.split("."))


# ── list values ──────────────────────────────────────────────────────────────────────────────────────

def _token(value: Any) -> str:
    return str(value).strip()


def read_list(value: Any) -> tuple[list[str], str]:
    """``(entries, form)`` of a list-like value; form is ``list``, ``csv``, ``json`` or ``none``."""
    if value is None:
        return [], "none"
    if isinstance(value, (list, tuple)):
        return [_token(v) for v in value if _token(v)], "list"
    if isinstance(value, bool):
        return [], "csv"
    if isinstance(value, int):
        return [str(value)], "csv"
    text = str(value).strip()
    if text.startswith("["):
        try:
            parsed = json.loads(text)
        except (ValueError, RecursionError):
            parsed = None
        if isinstance(parsed, list):
            return [_token(v) for v in parsed if _token(v)], "json"
    return [part.strip() for part in text.split(",") if part.strip()], "csv"


def write_list(current_value: Any, entries: list[str]) -> Any:
    """The value to store for ``entries`` in the form ``current_value`` has (a new key becomes a list)."""
    _, form = read_list(current_value)
    if form == "list":
        if isinstance(current_value, list):
            # Keep the same (ruamel) sequence object so its comments survive; replace the items in place.
            current_value[:] = list(entries)
            return current_value
        return list(entries)
    if form == "json":
        return json.dumps(list(entries))
    if form == "csv":
        return ",".join(entries)
    return list(entries)


def merged(current: list[str], remove: Iterable[str], add: Iterable[str]) -> list[str]:
    """``current`` without ``remove``, then ``add`` (sorted, each once), order of ``current`` kept."""
    drop = set(remove)
    out = [entry for entry in current if entry not in drop]
    seen = set(out)
    for entry in sorted(set(add)):
        if entry not in seen:
            out.append(entry)
            seen.add(entry)
    return out


def same_value(a: Any, b: Any) -> bool:
    """Equality of plain values (ruamel scalars and containers compared as plain data; ``0`` is not ``false``)."""
    return same(_plain(a), _plain(b))


def _plain(value: Any) -> Any:
    if isinstance(value, dict):
        return {str(k): _plain(v) for k, v in value.items()}
    if isinstance(value, (list, tuple)):
        return [_plain(v) for v in value]
    if isinstance(value, bool) or value is None:
        return value
    if isinstance(value, (int, float)):
        return value
    return str(value)


def plain(value: Any) -> Optional[Any]:
    return _plain(value)
