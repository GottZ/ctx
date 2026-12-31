"""What a second Hermes needs from the machine and from this Hermes, and what the operator is told about it: by ``status``,
``check-profile`` and an apply."""

from __future__ import annotations

import json
import os
import re
import shutil
from pathlib import Path
from typing import Any, Iterable, Optional

from .. import hermes_api
from ..managed.withdraw import NOTICE_LIMIT
from . import profiles

NO_PROXY_MODE = ("this Hermes cannot hand a profile's turns to another process (its proxy mode, gateway.proxy_url, is missing "
                 "or does not know profiles), so members' turns cannot run in a second Hermes; update Hermes, or take the "
                 f"profile out of {profiles.SETTING}")


def stops(root: Any, code: Optional[Iterable[str]] = None) -> list[str]:
    """Why no second Hermes can be started here for any member profile."""
    out = []
    if hermes_api.proxy_mode() is not True:
        out.append(NO_PROXY_MODE)
    from ..broker.launch import hermes_code
    from ..broker.second_hermes import foreign_keys

    found = foreign_keys(code if code is not None else hermes_code(Path(root)))
    if found:
        out.append(f"{found} lies beside Hermes' own code: every Hermes reads it, a member's too, so it would give members' "
                   "turns the keys in it; move what is in it to the .env of the Hermes root")
    return out


def notes(root: Any) -> list[str]:
    """What will not stop a start and may stop what comes after it."""
    from ..broker.second_hermes import processes_left
    from ..broker.settings import read
    from .relay import broker_settings

    names = profiles.chosen(root)
    if not names:
        return []
    out = []
    settings, wrong = read(broker_settings(root))
    out += [f"setting {sentence}" for sentence in wrong]
    left, most = processes_left(), len(names) * settings.member_processes
    if left < most:
        out.append(f"{len(names)} second Hermes may have {settings.member_processes} processes and threads each "
                   f"(member_processes), {most} together, and this container or service has room for {int(left)} more: a "
                   "member's turn could take the gateway's; raise its limit (pids_limit) or lower member_processes")
    try:
        folder = hermes_api.plugin_data_dir(root)
        while not folder.exists() and folder != folder.parent:
            folder = folder.parent
        free = shutil.disk_usage(folder).free >> 20
        new = [name for name in names if not (profiles.member_folder(root, name) / "run").exists()]
        start = settings.disk_free()[0] >> 20           # what the broker reckons with, for a new folder and for the rest
        if new and free < 3 * start:
            out.append(f"{free} MB are free at {folder}: a first start needs {2 * start}, and {start} are kept for the "
                       "gateway (member_disk_free_mb)")
    except OSError:
        pass
    return out


def said(root: Any, gateway: Optional[int]) -> dict[str, dict[str, Any]]:
    """What the broker of the running gateway (``gateway``: its process) says about each member profile; empty without
    one. Read from its file: ``status`` is another process."""
    try:
        told = json.loads(hermes_api.read_small(profiles.broker_folder(root) / "broker.json"))
        if gateway is None or told["gateway_pid"] != gateway or not _alive(int(told["pid"])):
            return {}
        return {str(name): dict(state) for name, state in told["members"].items()}
    except (OSError, ValueError, KeyError, TypeError, AttributeError):
        return {}


def _alive(pid: int) -> bool:
    if os.name != "posix":
        return True
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return False
    except OSError:
        pass
    return True


def plain(text: Any) -> str:
    """Text a member may have had a hand in (a file's name in a reason) for a terminal or a chat: one line, nothing that
    moves a cursor, nobody mentioned. All of it: what the operator has to do stands at the end of a reason."""
    return "".join(c if c.isprintable() else " " for c in str(text)).replace("@", "@\u200b").replace("<", "\u2039")


def whole_sentences(text: str, room: int) -> str:
    """``text``, or as many of its sentences from the start as fit into ``room`` characters, and that there is more."""
    if len(text) <= room:
        return text
    more = "... (there is more: see status)"
    ends = [end.end() for end in re.finditer(r"[.;:](?=\s)", text[:max(0, room - len(more))])]
    return f"{text[:ends[-1]]} {more}" if ends else more


def held_notice(name: str, state: dict[str, Any]) -> str:
    """The direct message to the operators about a member profile that is held. Discord takes no longer one than
    ``withdraw.NOTICE_LIMIT``: only for that the reason is cut, where a sentence of it ends."""
    head = f"Members of profile {name} get no answers from me: their second Hermes is held since {plain(state.get('since'))} ("
    tail = (f"). It goes on by itself once this is mended; its conversations are kept in {plain(state.get('folder'))}. What to "
            "do: `hermes ctx-discord-policy status`, and the plugin's README, \"No conversation is removed\".")
    return head + whole_sentences(plain(state.get("why") or "no reason given"), NOTICE_LIMIT - len(head) - len(tail)) + tail


def full_notice(name: str, folder: Any) -> str:
    """The direct message to the operators once pictures are left out for want of room (``.attachments.room``)."""
    return (f"Pictures that members of profile {name} send me are left out from now on: the folder of their second Hermes is more "
            f"than half full, and the rest is for their conversations. Their messages are answered as before. What helps: raise "
            f"member_folder_mb, or make room on the disk. The folder: {plain(folder)}")


def lines(root: Any, gateway: Optional[int]) -> list[str]:
    """The part of ``status`` about the second Hermes. Nothing while no profile is switched on."""
    names, wrong = profiles.chosen(root), profiles.without_effect(root)
    if not names and not wrong:
        return []
    from . import front

    out = [f"members' turns in a second Hermes ({profiles.SETTING}): {', '.join(names) or 'no profile'}"]
    out += [f"  no effect: {plain(entry)}" for entry in wrong]
    out += [f"  not possible here: {why}" for why in stops(root)] + [f"  {note}" for note in notes(root)]
    told = said(root, gateway)
    for name in names:
        wrong = front.problems(name, root)
        state = told.get(name)
        if wrong:
            out.append(f"  {name}: {wrong[0]}")
        if state is None:
            out.append(f"  {name}: no second Hermes" + (" (no running gateway is known)" if gateway is None else
                                                        " in the running gateway"))
            continue
        since = state.get("since")
        why = plain(state.get("why") or "")
        out.append(f"  {name}: {plain(state.get('state'))}" + (f" since {plain(since)}" if since else "")
                   + (f": {why}" if why else "") + f"; {state.get('starts', 0)} starts; "
                   + ("confined to its folder" if state.get("confined") else "NOT confined to its folder: this system cannot "
                                                                             "do all of it"))
        if state.get("state") == "held":
            out.append(f"    held: members of {name} get no answer until you look at {plain(state.get('folder'))}")
        if "not_told" in (state.get("limits") or ()):               # its keeper said so
            from ..broker.second_hermes import NOT_TOLD

            out.append(f"    {NOT_TOLD}")
        for aside in state.get("set_aside") or ():
            out.append(f"    conversations laid aside: {plain(json.dumps(aside, ensure_ascii=False, default=str))}")
    return out
