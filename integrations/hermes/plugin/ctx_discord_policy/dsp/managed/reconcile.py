"""Bring one configuration document to a :class:`~.desired.FileWish`, touching only the plugin's own entries.

``reconcile(doc, entry, wish)`` mutates ``doc`` (a document as read by ``hermes_api.read_config_raw``) and the
ledger ``entry`` of that file, and returns the list of :class:`Change` it made. Rules:

* list keys: add the wished entries that are missing (recorded as the plugin's), remove the plugin's own
  entries that are no longer wished; an entry the plugin did not add is never removed; a key the plugin
  created is deleted again when its last entry goes;
* single values: on the first write the previous value (or its absence) is recorded; when the plugin stops
  wishing the key, the previous state comes back only if the value is still the one the plugin wrote,
  otherwise the value stays and a :class:`Change` with ``kind="drift"`` reports it;
* routes: every entry whose ``name`` starts with ``ctx_discord_policy:`` is the plugin's; foreign entries keep
  their objects and their order, the plugin's own follow them.
"""

from __future__ import annotations

from dataclasses import dataclass
from typing import Any, Optional

from . import docpath
from .desired import FileWish, is_own_route

_ABSENT = {"present": False}


@dataclass(frozen=True)
class Change:
    profile: str
    key: str
    kind: str                     # add | remove | set | restore | routes | drift | mkdir | rmdir | front
    before: Any = None
    after: Any = None

    def line(self) -> str:
        if self.kind == "add":
            return f"{self.profile}: {self.key} += {', '.join(self.after)}"
        if self.kind == "remove":
            return f"{self.profile}: {self.key} -= {', '.join(self.before)}"
        if self.kind == "drift":
            return (f"{self.profile}: {self.key} was changed by someone else since the plugin wrote it; left as is "
                    f"({self.after!r})")
        if self.kind == "front":
            return f"{self.profile}: writes {self.key} of the front members' messages pass through"
        if self.kind == "mkdir":
            return f"{self.profile}: creates its empty working directory {self.after}"
        if self.kind == "rmdir":
            return f"{self.profile}: removes its working directory {self.before}"
        if self.kind == "routes":
            return f"{self.profile}: profile_routes: {self.after}"
        if self.kind == "restore":
            return f"{self.profile}: {self.key} back to {'(absent)' if self.after is _MISSING else repr(self.after)}"
        return f"{self.profile}: {self.key}: {self.before!r} -> {self.after!r}"


class _Missing:
    def __repr__(self) -> str:
        return "(absent)"


_MISSING = _Missing()


def _record_path(record: dict, doc: Any, key: str) -> tuple[str, ...]:
    if key.startswith(docpath.DISCORD_PREFIX):
        return docpath.locate(doc, key)          # raises Conflict when the key is set in two places
    path = tuple(record.get("path") or ())
    if path and docpath.get(doc, path)[0]:
        return path
    return docpath.locate(doc, key)


def _lists(doc: Any, entry: dict, wish: FileWish, changes: list[Change]) -> None:
    records = entry.setdefault("lists", {})
    for key in sorted(set(wish.lists) | set(records)):
        record = records.get(key) or {}
        conflict = None
        try:
            path = _record_path(record, doc, key)
        except docpath.Conflict as exc:
            # The key is set in two places now. Taking the plugin's own entries out stays possible where the
            # plugin put them (pausing or deactivating must always work); adding is refused below.
            recorded = tuple(record.get("path") or ())
            if not recorded or not docpath.get(doc, recorded)[0]:
                raise
            path, conflict = recorded, exc
        exists, raw = docpath.get(doc, path)
        current, _form = docpath.read_list(raw if exists else None)
        ours = set(record.get("added") or ())
        want = set(wish.lists.get(key, set()))
        remove = (ours - want) & set(current)
        add = want - set(current)
        if conflict is not None and add:
            raise conflict
        new = docpath.merged(current, remove, add)
        created = [tuple(p) for p in record.get("created") or ()]
        key_created = bool(record.get("key_created"))
        if new != current:
            if not exists:
                created += docpath.set_(doc, path, docpath.write_list(None, new))
                key_created = True
            elif not new and key_created:
                docpath.delete(doc, path, created)
                created = []
            else:
                docpath.set_(doc, path, docpath.write_list(raw, new))
            if add:
                changes.append(Change(wish.profile, key, "add", after=sorted(add)))
            if remove:
                changes.append(Change(wish.profile, key, "remove", before=sorted(remove)))
        owned = (ours & want & set(new)) | add
        if owned:
            records[key] = {"path": list(path), "added": sorted(owned), "key_created": key_created,
                            "created": [list(p) for p in created]}
        else:
            records.pop(key, None)


def _scalars(doc: Any, entry: dict, wish: FileWish, changes: list[Change]) -> None:
    records = entry.setdefault("scalars", {})
    emptied: set[tuple[str, ...]] = set()
    for key in sorted(set(wish.scalars) | set(records)):
        record = records.get(key)
        try:
            path = _record_path(record or {}, doc, key)
        except docpath.Conflict:
            # Set in two places by hand since: giving the plugin's value back stays possible where it wrote it.
            recorded = tuple((record or {}).get("path") or ())
            if key in wish.scalars or not recorded or not docpath.get(doc, recorded)[0]:
                raise
            path = recorded
        exists, current = docpath.get(doc, path)
        if key in wish.scalars:
            value = wish.scalars[key]
            if record is None:
                record = {"path": list(path),
                          "previous": {"present": True, "value": docpath.plain(current)} if exists else dict(_ABSENT),
                          "created": []}
            if not exists or not docpath.same_value(current, value):
                made = docpath.set_(doc, path, _fresh(value))
                record["created"] = [list(p) for p in (record.get("created") or [])] + [list(p) for p in made]
                changes.append(Change(wish.profile, key, "set", before=docpath.plain(current) if exists else _MISSING,
                                      after=value))
            record["written"] = docpath.plain(value)
            record["path"] = list(path)
            records[key] = record
            continue
        # no longer wished: restore what was there, if the value is still the plugin's
        written = record.get("written")
        if exists and not docpath.same_value(current, written):
            changes.append(Change(wish.profile, key, "drift", after=docpath.plain(current)))
            records.pop(key, None)
            continue
        previous = record.get("previous") or _ABSENT
        created = [tuple(p) for p in record.get("created") or ()]
        if previous.get("present"):
            docpath.set_(doc, path, _fresh(previous.get("value")))
            changes.append(Change(wish.profile, key, "restore", before=written, after=previous.get("value")))
        elif exists:
            docpath.delete(doc, path)
            changes.append(Change(wish.profile, key, "restore", before=written, after=_MISSING))
        emptied.update(created)
        records.pop(key, None)
    # parents the plugin created go once every key in them is gone (innermost first)
    docpath.delete_empty(doc, emptied)


def _fresh(value: Any) -> Any:
    if isinstance(value, list):
        return list(value)
    if isinstance(value, dict):
        return dict(value)
    return value


def _routes(doc: Any, entry: dict, wish: FileWish, changes: list[Change]) -> None:
    if wish.routes is None:
        return
    record = entry.get("routes")
    path = docpath.locate(doc, "profile_routes")
    exists, raw = docpath.get(doc, path)
    current = list(raw) if isinstance(raw, list) else []
    foreign = [e for e in current if not is_own_route(e)]
    ours_now = [docpath.plain(e) for e in current if is_own_route(e)]
    wanted = [dict(e) for e in wish.routes]
    if docpath.same_value(ours_now, wanted):
        return
    if exists and not isinstance(raw, list):
        raise ValueError(f"{'.'.join(path)} is not a list; refusing to replace it")
    new = foreign + wanted
    if not new and exists and record and record.get("key_created"):
        docpath.delete(doc, path, [tuple(p) for p in record.get("created") or ()])
        entry.pop("routes", None)
    elif not exists:
        made = docpath.set_(doc, path, new)
        entry["routes"] = {"path": list(path), "key_created": True, "created": [list(p) for p in made]}
    else:
        raw[:] = new
    before = {e.get("name") for e in ours_now}
    after = {e["name"] for e in wanted}
    detail = []
    if after - before:
        detail.append("add " + ", ".join(sorted(after - before)))
    if before - after:
        detail.append("remove " + ", ".join(sorted(before - after)))
    changed = sorted(n for n in before & after
                     if not docpath.same_value(next(e for e in ours_now if e.get("name") == n),
                                               next(e for e in wanted if e["name"] == n)))
    if changed:
        detail.append("change " + ", ".join(changed))
    changes.append(Change(wish.profile, "profile_routes", "routes", after="; ".join(detail) or "reorder"))


def reconcile(doc: Any, entry: dict, wish: FileWish) -> list[Change]:
    changes: list[Change] = []
    _routes(doc, entry, wish, changes)
    _lists(doc, entry, wish, changes)
    _scalars(doc, entry, wish, changes)
    return changes


def own_routes(doc: Any) -> list[dict]:
    exists, raw = docpath.get(doc, docpath.locate(doc, "profile_routes"))
    return [docpath.plain(e) for e in raw if is_own_route(e)] if exists and isinstance(raw, list) else []


def verify(doc: Any, wish: FileWish, admitted_lists: Optional[set[str]] = None) -> list[str]:
    """Problems when ``doc`` (re-read after the write) does not hold what ``wish`` asked for."""
    problems: list[str] = []
    for key, want in wish.lists.items():
        have = _list_everywhere(doc, key)
        missing = want - have
        if missing:
            problems.append(f"{key} lacks {', '.join(sorted(missing))}")
    for key, value in wish.scalars.items():
        exists, current = docpath.get(doc, _scalar_path(doc, key))
        if not exists or not docpath.same_value(current, value):
            problems.append(f"{key} is {docpath.plain(current) if exists else '(absent)'!r}, not {value!r}")
    if wish.routes is not None and not docpath.same_value(own_routes(doc), wish.routes):
        problems.append("profile_routes do not hold the plugin's routes")
    return problems


def _list_everywhere(doc: Any, key: str) -> set[str]:
    """Entries of a list key in every place Hermes reads it from (a conflict is reported where it is written)."""
    if key.startswith(docpath.DISCORD_PREFIX):
        paths = docpath.discord_places(doc, key[len(docpath.DISCORD_PREFIX):]) or [docpath.locate(doc, key)]
    else:
        paths = [docpath.locate(doc, key)]
    out: set[str] = set()
    for path in paths:
        exists, raw = docpath.get(doc, path)
        out |= set(docpath.read_list(raw if exists else None)[0])
    return out


def _scalar_path(doc: Any, key: str) -> tuple[str, ...]:
    try:
        return docpath.locate(doc, key)
    except docpath.Conflict:
        return docpath.discord_places(doc, key[len(docpath.DISCORD_PREFIX):])[0]
