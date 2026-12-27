"""What a member's turn is not told: the machines the operator opened to the agent, and the computer they sit at.

Hermes writes both into the system prompt of every agent it builds (``agent/system_prompt.py``, from
``agent/user_device_prompt.py``, since Hermes 1.0.5), whether the agent has a tool that could use them or not, and it reads
the machines from the Hermes root for every profile. A member profile has no setting that keeps them out, and no public
surface lets a plugin say so before the prompt is built. So they are taken out where Hermes hands plugins every request to
the model for a change, the ``llm_request`` middleware (:func:`dsp.policy.hooks.make_llm_request`): only the system text of
the request is read. A section goes from its heading on, as far as :func:`_sections` takes it; and wherever else a paragraph
names a machine that is opened, that paragraph goes too, whatever heading Hermes gives it.

The way through the system text of a request (:func:`system_text`) is shared with ``dsp.turn.homes``.
"""

from __future__ import annotations

import json
import logging
import re
from pathlib import Path
from typing import Any, Callable, Iterable, Mapping, NamedTuple, Optional

from .. import hermes_api

logger = logging.getLogger("ctx_discord_policy")

HEADINGS = ("## Connected machines", "## User's computer")      # the contract suite compares them with Hermes' own
TOOLS = "`device` parameter"                                    # in the first paragraph of either, as Hermes writes them
STORE, NOTES = "gateway-connections.json", "gateway-connection-notes.json"          # in the Hermes root
_SYSTEM = ("system", "instructions")                            # where the kinds of request keep the system prompt,
_ROWS = ("messages", "input")                                   # or in which list a row of one of these roles does
_ROLES = frozenset({"system", "developer"})
_NOTE_CHARS = 12                                                # a shorter note names no machine by itself
_ITEM = r"(?:[-*+•]|\d+[.)])\s"
LISTED = re.compile(rf"^[ \t]*{_ITEM}", re.MULTILINE)          # a line of a list, a paragraph with one in it
_GOES_ON = re.compile(rf"[ \t]|{_ITEM}|#{{3,}}\s")              # one that goes on with a section: indented, listed, a smaller heading


class Machine(NamedTuple):
    names: frozenset[str]                                       # in small letters; one alone may be an ordinary word
    notes: frozenset[str]                                       # what the operator wrote about it


def _read(path: Path) -> Any:
    return json.loads(hermes_api.read_small(path).decode("utf-8-sig"))


def opened(root: Any) -> Optional[list[Machine]]:
    """The machines the operator opened to the agent, each by the texts that name it; None where that cannot be read."""
    try:
        document = _read(Path(root) / STORE)
    except (FileNotFoundError, NotADirectoryError):
        return []
    except (OSError, ValueError, RecursionError):
        return None
    try:
        beside = _read(Path(root) / NOTES)
    except (OSError, ValueError, RecursionError):
        beside = None
    rows = _dict(document).get("connections")
    return [_machine(row, _dict(_dict(beside).get("machines"))) for row in (rows if isinstance(rows, list) else [])
            if _dict(row).get("agentExec")]


def _dict(value: Any) -> dict:
    return value if isinstance(value, dict) else {}


def _machine(row: Mapping[str, Any], notes: Mapping[str, Any]) -> Machine:
    entries = (row, _dict(notes.get(str(row.get("id")))))
    names = [row.get("id"), row.get("label"), row.get("host"), f"{row.get('user')}@{row.get('host')}",
             *(_dict(entry.get("facts")).get("hostname") for entry in entries)]
    said_ = [str(entry.get("description") or "").strip() for entry in entries]
    return Machine(frozenset(name.strip().lower() for name in names if isinstance(name, str) and name.strip()),
                   frozenset(filter(None, said_)))


def found_in(text: str, names: Iterable[str]) -> set[str]:
    """Which of ``names`` stand in ``text`` as words of their own, in whatever case, the longest where one holds another."""
    longest_first = sorted(names, key=len, reverse=True)
    if not longest_first:
        return set()
    words = rf"(?<![\w-])(?:{'|'.join(map(re.escape, longest_first))})(?![\w-])"
    return {match.group().lower() for match in re.finditer(words, text, re.IGNORECASE)}


def _named(machine: Machine, paragraph: str) -> bool:
    """Whether a paragraph anywhere in the prompt names a machine: by what the operator wrote about it, by its user and host,
    or by two different names of it. One name may be an ordinary word (``home``, ``dev``), a host the operator's web site."""
    found = found_in(paragraph, machine.names)
    return len(found) > 1 or any("@" in name for name in found) \
        or any(note in paragraph for note in machine.notes if len(note) >= _NOTE_CHARS)


def _mentioned(machine: Machine, paragraph: str) -> bool:
    """Whether a paragraph in Hermes' section does: there one name is enough, and so is a short note."""
    return bool(found_in(paragraph, machine.names)) or any(note in paragraph for note in machine.notes)


def _sections(text: str, machines: Optional[list[Machine]]) -> tuple[str, bool]:
    """``text`` without Hermes' sections and without what names a machine beside them, and whether there was some beside.

    A section begins with the paragraph that has the heading. While nothing in it has listed a machine, everything up to the
    next heading of its rank or a higher one belongs to it; behind the list (Hermes writes heading and list in one paragraph)
    only what goes on with the list or mentions a machine does, for what Hermes writes next has no heading of its own (the
    profile, the date). Where no machine is opened a paragraph under such a heading is Hermes' own only where it speaks of
    the tools (the prompt of a session older than the closing of its machine); another one is the profile's (``SOUL.md``)."""
    kept: list[str] = []
    inside = listed = beside = False
    for part in text.split("\n\n"):
        body = part.lstrip("\n")
        heading = body.lstrip().split("\n", 1)[0].rstrip()
        if heading in HEADINGS and (machines != [] or TOOLS in part):
            inside, listed = True, bool(LISTED.search(part))
            continue
        if re.match(r"#{1,2}\s", heading):
            inside = False
        elif inside and (not listed or _GOES_ON.match(body) or any(_mentioned(machine, part) for machine in machines or ())):
            listed = listed or bool(LISTED.search(part))
            continue
        if any(_named(machine, part) for machine in machines or ()):
            beside = True
            continue
        kept.append(part)
    return "\n\n".join(kept), beside


def _changed(value: Any, change: Callable[[str], str]) -> Any:
    """``value`` (a text, or the parts of one) after ``change``; the same object where that changes nothing. A part that has
    nothing left goes."""
    if isinstance(value, str):
        new = change(value)
        return value if new == value else new
    if isinstance(value, list):
        parts = [_changed(part, change) for part in value]
        if all(a is b for a, b in zip(parts, value)):
            return value
        return [part for part, old in zip(parts, value)
                if part is old or not isinstance(part, dict) or part.get("text") != ""]
    if isinstance(value, dict) and isinstance(value.get("text"), str):
        text = _changed(value["text"], change)
        return value if text is value["text"] else {**value, "text": text}
    return value


def system_text(request: Mapping[str, Any], change: Callable[[str], str]) -> dict[str, Any]:
    """What of ``request`` (the arguments of Hermes' call to the provider) is another after ``change`` of its system text;
    ``request`` itself stays as it is. (``extra_body`` replaces what stands beside it on the wire.)"""
    changed: dict[str, Any] = {}
    for key in _SYSTEM:
        if key in request and (new := _changed(request[key], change)) is not request[key]:
            changed[key] = new
    for key in _ROWS:
        rows = request.get(key)
        if isinstance(rows, list):
            new = [{**row, "content": text} if isinstance(row, dict) and row.get("role") in _ROLES
                   and (text := _changed(row.get("content"), change)) is not row.get("content") else row for row in rows]
            if any(a is not b for a, b in zip(new, rows)):
                changed[key] = new
    beside = request.get("extra_body")
    if isinstance(beside, dict) and (more := system_text(beside, change)):
        changed["extra_body"] = {**beside, **more}
    return changed


def written(value: Any) -> str:
    """A text the model wrote, or the parts of one, as one text."""
    if isinstance(value, (list, tuple)):
        value = "".join(str(part.get("text") or "") for part in value if isinstance(part, dict))
    return value if isinstance(value, str) else ""


def piece(request: Mapping[str, Any]) -> str:
    """The text Hermes asks on after: the model's, before the last row of ``request``. No hook tells of an answer that was cut
    off; the next request shows it."""
    rows = next((request[key] for key in _ROWS if isinstance(request.get(key), list)), [])
    before = rows[-2] if len(rows) > 1 else None
    return written(before.get("content")) if isinstance(before, dict) and before.get("role") == "assistant" else ""


_SAID: set[str] = set()


def without(request: Mapping[str, Any], machines: Optional[list[Machine]]) -> dict[str, Any]:
    """What of ``request`` changes when its system text says nothing about the operator's machines (:func:`opened`)."""
    beside = False

    def change(text: str) -> str:
        nonlocal beside
        kept, more = _sections(text, machines)
        beside = beside or more
        return kept

    changed = system_text(request, change)
    if beside and not _SAID:
        _SAID.add("beside")
        logger.warning("ctx_discord_policy: the system prompt of a member's turn names a machine you opened to the agent outside "
                       "the section Hermes writes about it; the paragraphs that name one were taken out. If the profile's own "
                       "texts (SOUL.md) name none, Hermes writes it in a way this version of the plugin does not know: update "
                       "the plugin")
    return changed


__all__ = ["HEADINGS", "LISTED", "TOOLS", "Machine", "found_in", "opened", "piece", "system_text", "without", "written"]
