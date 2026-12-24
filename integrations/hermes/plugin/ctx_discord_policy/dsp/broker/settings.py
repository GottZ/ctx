"""The time limits and bounds of a second Hermes: each a setting with a default, and what the default was measured on.
Not measured, but chosen: ``member_idle_minutes``, ``member_restart_pause_seconds``, ``member_lives_before_new_folder``.

The names are those the plugin's settings (``plugins.entries.ctx_discord_policy.settings.<name>``) take once the broker
is switched on; ``plugin.yaml`` does not list them before that. A value that is no number, or below its least value,
counts as the default and is named by :func:`read`.
"""

from __future__ import annotations

import math
from dataclasses import dataclass, fields
from typing import Any, Mapping

GIB = 1 << 30


@dataclass(frozen=True)
class Settings:
    # How long one answer may take, from the moment the second Hermes has the message. Measured on a running gateway:
    # of 140 Discord, Telegram and app turns with one or two model calls (a member's turn has one tool) 138 ended
    # within 223 s, half of them within 4.1 s, 95 % within 27 s; the other two were chains of an operator's follow-ups.
    member_turn_seconds: float = 300.0
    # How long a member waits for a second Hermes that is starting, and how long a start may stand still (one that
    # works: ten times as long). Measured: 3 to 20 s, 23 to 54 s with nothing compiled yet on a loaded machine.
    member_start_seconds: float = 60.0
    # How long a second Hermes may answer nothing at all before it counts as hung. A healthy one that had just started
    # was silent for 5 s.
    member_silence_seconds: float = 30.0
    # How long a turn may take to stop after it was asked to. Measured: 0.4 s in the middle of a slow model call.
    member_stop_seconds: float = 5.0
    # How long the second Hermes has to end by itself when the gateway stops or nobody writes. Measured: 0.4 to 8 s.
    member_end_seconds: float = 10.0
    # End the second Hermes after so many minutes without a message; the next one waits for a start. 0 = never.
    member_idle_minutes: float = 30.0
    # The most memory one process of the second Hermes may address, in MiB. 0 = from the machine or container.
    member_memory_mb: int = 0
    # How many processes and threads a second Hermes may have, counted twice a second; with more it is ended. Measured:
    # 30 to 40 at rest, 71 with ten answers at once.
    member_processes: int = 300
    # And how many open files, connections among them: each takes one of the 28 000 ports a machine has for them. Twice as
    # many it could have on their way from one of its processes to another. Not counted: a connection that a program waits
    # on or has mapped into its memory stays when it is closed, without an open file. Measured: 33 at rest, 54 with ten
    # answers at once.
    member_open_files: int = 2000
    # The most its folder may hold, in MiB: the members' conversations and Hermes' own files. 0 = a quarter of the space
    # there is for it, shared between the member profiles. Measured: 80 to 118 after the first answer, nearly all of it
    # compiled code, and 8 KiB for each further one. So 256 is the least.
    member_folder_mb: int = 0
    # The most files and folders in it. 0 = a quarter of those the disk has room for, shared likewise. Measured: 4 700 to
    # 5 400 in a new one. So 10 000 is the least.
    member_folder_files: int = 0
    # How much is kept of what the second Hermes prints, and as much of the broker's own log, in MiB. Measured: 2 to 5
    # KiB for a start and nothing for an answer; the broker writes about 100 bytes for each.
    member_log_mb: float = 16.0
    # How far it comes behind the gateway for the processor: 0 (not at all) to 19. Measured on one core that both want: at
    # 5 the gateway gets 75 % beside one process at work, 23 % beside ten and 3 % beside a hundred; at 19 it gets 97, 90
    # and 41 %, and then a second Hermes gets next to nothing on a busy machine.
    member_nice: int = 5
    # What happens where the system cannot confine the second Hermes to its own folder, or not altogether: run and say
    # what it could do (False), or do not run (True). True asks for all that ``confine.SINCE`` names, so for Linux 7.1.
    member_confinement_required: bool = False
    # The longest pause between two starts that failed.
    member_restart_pause_seconds: float = 300.0
    # After so many second Hermes in a row that answered nobody, a new folder is tried once.
    member_lives_before_new_folder: int = 3
    # The most the broker reads of one answer, in bytes. The longest answer measured had 13 000 characters.
    member_answer_bytes: int = 1 << 20


LEAST: dict[str, float] = {
    "member_turn_seconds": 5, "member_start_seconds": 5, "member_silence_seconds": 5, "member_stop_seconds": 0.5,
    "member_end_seconds": 0, "member_idle_minutes": 0, "member_memory_mb": 0, "member_folder_mb": 256,
    "member_folder_files": 10_000, "member_nice": 0,
    "member_processes": 100, "member_open_files": 256, "member_log_mb": 0.1, "member_restart_pause_seconds": 1,
    "member_lives_before_new_folder": 1, "member_answer_bytes": 1024,
}


OR_ZERO = ("member_folder_mb", "member_folder_files")   # 0 has a meaning of its own there


def read(raw: Mapping[str, Any]) -> tuple[Settings, list[str]]:
    """The settings in ``raw`` and what was wrong with it, one sentence each. Unknown names are left to the caller."""
    values, wrong = {}, []
    for field in fields(Settings):
        if field.name not in raw or raw[field.name] is None:
            continue
        value = raw[field.name]
        if isinstance(field.default, bool):
            if isinstance(value, bool):
                values[field.name] = value
            else:
                wrong.append(f"{field.name}: {value!r} is neither true nor false; {field.default} counts")
            continue
        number = None if isinstance(value, bool) or not isinstance(value, (int, float)) else float(value)
        if number is None or not math.isfinite(number) or number < LEAST[field.name] and (number or field.name
                                                                                          not in OR_ZERO):
            wrong.append(f"{field.name}: {value!r} is no number of at least {LEAST[field.name]:g}; "
                         f"{field.default:g} counts")
            continue
        values[field.name] = int(number) if isinstance(field.default, int) else number
    return Settings(**values), wrong
