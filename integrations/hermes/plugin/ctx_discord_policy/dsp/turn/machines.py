"""What a member's turn is not told: the machines the operator opened to the agent, and the computer they sit at.

Hermes writes both into the system prompt of every agent it builds (``agent/system_prompt.py``, from
``agent/user_device_prompt.py``, since Hermes 1.0.5), whether the agent has a tool that could use them or not, and it reads
the machines from the Hermes root for every profile. A member profile has no setting that keeps them out, and no public
surface lets a plugin say so before the prompt is built. So they are taken out where Hermes hands plugins every request to
the model for a change, the ``llm_request`` middleware (:func:`dsp.policy.hooks.make_llm_request`): only the system text of
the request is read, by the headings Hermes gives the sections. Where the operator has opened a machine and no such heading is
there, Hermes may write it in another way: then every paragraph goes that names one of the machines.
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
STORE, NOTES = "gateway-connections.json", "gateway-connection-notes.json"          # in the Hermes root
_SYSTEM = ("system", "instructions")                            # where the kinds of request keep the system prompt,
_ROWS = ("messages", "input")                                   # or in which list a row of one of these roles does
_ROLES = frozenset({"system", "developer"})
_NOTE_CHARS = 12                                                # a shorter note names no machine by itself


class Machine(NamedTuple):
    names: frozenset[str]                                       # one alone may be an ordinary word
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
    said = [str(entry.get("description") or "").strip() for entry in entries]
    return Machine(frozenset(name for name in names if isinstance(name, str) and name),
                   frozenset(note for note in said if len(note) >= _NOTE_CHARS))


def _headed(paragraph: str) -> bool:
    return paragraph.lstrip().split("\n", 1)[0].rstrip() in HEADINGS


def _naming(machines: Iterable[Machine]) -> Callable[[str], bool]:
    """Whether a paragraph names a machine: by what the operator wrote about it, or by two of its names."""
    return lambda paragraph: any(any(note in paragraph for note in machine.notes)
                                 or sum(name in paragraph for name in machine.names) > 1 for machine in machines)


def _without(value: Any, wrong: Callable[[str], bool]) -> Any:
    """``value`` (a text, or the parts of one) without the paragraphs that are ``wrong``; the same object where none is."""
    if isinstance(value, str):
        parts = value.split("\n\n")
        kept = [part for part in parts if not wrong(part)]
        return value if len(kept) == len(parts) else "\n\n".join(kept)
    if isinstance(value, list):
        new = [_without(part, wrong) for part in value]
        if all(a is b for a, b in zip(new, value)):
            return value
        return [part for part, old in zip(new, value) if part is old or not isinstance(part, dict) or part.get("text") != ""]
    if isinstance(value, dict) and isinstance(value.get("text"), str):
        text = _without(value["text"], wrong)
        return value if text is value["text"] else {**value, "text": text}
    return value


def _system_text(request: Mapping[str, Any], wrong: Callable[[str], bool]) -> dict[str, Any]:
    """What of ``request`` changes when the ``wrong`` paragraphs of its system text go (``extra_body`` replaces what stands
    beside it on the wire)."""
    changed: dict[str, Any] = {}
    for key in _SYSTEM:
        if key in request and (new := _without(request[key], wrong)) is not request[key]:
            changed[key] = new
    for key in _ROWS:
        rows = request.get(key)
        if isinstance(rows, list):
            new = [{**row, "content": text} if isinstance(row, dict) and row.get("role") in _ROLES
                   and (text := _without(row.get("content"), wrong)) is not row.get("content") else row for row in rows]
            if any(a is not b for a, b in zip(new, rows)):
                changed[key] = new
    beside = request.get("extra_body")
    if isinstance(beside, dict) and (more := _system_text(beside, wrong)):
        changed["extra_body"] = {**beside, **more}
    return changed


# What Hermes takes out of a text before it is an answer (``strip_think_blocks``): the thoughts some models write into it.
_THOUGHTS = re.compile(r"<(think|thinking|reasoning|thought|reasoning_scratchpad)\b[^>]*>.*?</\1>", re.IGNORECASE | re.DOTALL)


def said(value: Any) -> str:
    """A text the model wrote (or the parts of one) without its thoughts and without white space, to compare it."""
    if isinstance(value, (list, tuple)):
        value = "".join(str(part.get("text") or "") for part in value if isinstance(part, dict))
    return "".join(_THOUGHTS.sub("", value).split()) if isinstance(value, str) else ""


def piece(request: Mapping[str, Any]) -> str:
    """The text Hermes asks on after: the model's, before the last row of ``request``. No hook tells of an answer that was cut
    off; the next request shows it."""
    rows = next((request[key] for key in _ROWS if isinstance(request.get(key), list)), [])
    before = rows[-2] if len(rows) > 1 else None
    return said(before.get("content")) if isinstance(before, dict) and before.get("role") == "assistant" else ""


_SAID: set[str] = set()


def without(request: Mapping[str, Any], root: Any) -> Optional[dict[str, Any]]:
    """``request`` (the arguments of Hermes' call to the provider) without what its system text says about the operator's
    machines, or None where it says nothing. ``request`` itself stays as it is."""
    changed = _system_text(request, _headed)
    if not changed and (machines := opened(root)):
        changed = _system_text(request, _naming(machines))
        if changed and not _SAID:
            _SAID.add("naming")
            logger.warning("ctx_discord_policy: the system prompt of a member's turn names a machine you opened to the agent, "
                           "under no heading this version of the plugin knows; the paragraphs that name one were taken out. "
                           "Update the plugin, and look at the profile's own texts (SOUL.md)")
    return {**request, **changed} if changed else None


__all__ = ["HEADINGS", "opened", "piece", "said", "without"]
