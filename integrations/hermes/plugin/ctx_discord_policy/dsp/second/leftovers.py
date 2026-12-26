"""What Hermes puts down during a turn and never looks at again, in a second Hermes: taken away after the turn.

Part of it is written of turns that failed, for whoever looks at that Hermes themselves; in a second Hermes nobody does. The rest
is what a Hermes that was killed did not get to take away, and the copy of a picture it is handed, of which it makes a copy of its
own at once. Each of these files is as large as the picture or the request was, thousands of times what a message is.

Only names that Hermes gives to nothing else are taken away, only files, and only in the folders it puts them in; no link on
the way there is followed. A conversation is in none of them: those are in Hermes' database (``state.db``), and the pictures they
refer to in ``native-inputs/<hash>/``."""

from __future__ import annotations

import contextlib
import logging
import os
import re
from pathlib import Path
from typing import Mapping

logger = logging.getLogger("ctx_discord_policy")

# Folder below the second Hermes' ``run`` -> what is taken away there, whoever is at work. The whole of a request that failed for
# good (``agent/agent_runtime_helpers.py:dump_api_request_debug``), and one that was not finished
# (``utils/files.py:atomic_json_write``): without it Hermes goes on as if it had not tried.
FAILED: Mapping[tuple[str, ...], str] = {("hermes", "sessions"): r"request_dump_.*\.json|\.request_dump_.*\.tmp"}
# And what a turn needs for a moment, so only while there is none: a picture as it came in (``gateway/session_api_media.py:
# commit_api_images``), the copy that is made of it (``gateway/session_ingress_media.py:_capture_file``), and what it is made
# smaller in (``agent/conversation_compression*.py``, ``agent/vision_message_prep.py``, ``tools/vision_tools.py``). The second
# name of a folder is the one in homes that had it before there was the first.
PASSING: Mapping[tuple[str, ...], str] = {
    **{("hermes", *place): r"api_[0-9a-f]{32}\..*" for place in (("cache", "images"), ("image_cache",))},
    **{("hermes", *place, "native-inputs"): r"\.capture-.*" for place in (("cache", "documents"), ("document_cache",))},
    ("hermes", "cache", "vision"): r"temp_image_.*",
    ("tmp",): r"(?:hermes_shrink|anthropic_image)_.*",
}


def clear(run: Path, nobody_at_work: bool = False) -> None:
    """Never raises: what stays is taken away after the next turn, and counts until then."""
    for parts, names in {**FAILED, **(PASSING if nobody_at_work else {})}.items():
        try:
            _clear(run, parts, re.compile(names))
        except FileNotFoundError:                       # it has not come to that yet
            pass
        except OSError:
            logger.warning("ctx_discord_policy: what turns left in %s could not be taken away", run.joinpath(*parts),
                           exc_info=True)


def _clear(run: Path, parts: tuple[str, ...], names: re.Pattern[str]) -> None:
    folder = _folder(run, parts)
    try:
        with os.scandir(folder) as entries:
            left = [entry.name for entry in entries if names.fullmatch(entry.name) and not entry.is_dir(follow_symlinks=False)]
        for name in left:
            with contextlib.suppress(FileNotFoundError):        # another turn's end was first
                os.unlink(name, dir_fd=folder) if isinstance(folder, int) else os.unlink(folder / name)
    finally:
        if isinstance(folder, int):
            os.close(folder)


def _folder(run: Path, parts: tuple[str, ...]) -> "int | Path":
    """The folder, opened from ``run`` down; ``OSError`` where a link is in the way. Nothing is made that is not there."""
    if os.name != "posix":
        place, junction = run, getattr(os.path, "isjunction", os.path.islink)       # since Python 3.12
        for part in ("", *parts):
            place = place / part
            if place.is_symlink() or junction(place):
                raise NotADirectoryError(f"{place} is a link")
        return place
    how = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW | os.O_CLOEXEC
    folder = os.open(run, how)
    for part in parts:
        try:
            below = os.open(part, how, dir_fd=folder)
        finally:
            os.close(folder)
        folder = below
    return folder
