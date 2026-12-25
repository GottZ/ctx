"""How the channel-history tool gets into the second Hermes, and what it answers from there.

The second Hermes loads no plugin of the operator's and not this one either: it may not read the Hermes root, and with the
whole plugin it would get code that manages Hermes' configuration. What it gets is one file, :mod:`.history_tool`, as a plugin
of its own beside the configuration that is written into its home before each start (:func:`plugin_files`). It reads what lies in that
home, where the second Hermes reads and writes anyway: nothing of its confinement is opened for it.

The snapshot comes from the gateway (:class:`Snapshot`): the relay knows whose turn it is, so it takes what the bot's listener
found out for exactly that message, and writes only that, under the name of the turn's conversation, for as long as the turn
runs. Nobody asks for a channel, so there is none to ask for wrongly."""

from __future__ import annotations

import contextlib
import functools
import json
import logging
import os
import threading
from pathlib import Path
from typing import Any, Mapping, Optional

from . import history_tool
from .home import HISTORY_PLUGIN as NAME

logger = logging.getLogger("ctx_discord_policy")

MANIFEST = f"""name: {NAME}
version: 1.0.0
description: "The recent messages of the Discord channel a member wrote in. Written by the plugin ctx_discord_policy."
provides_tools: [{history_tool.HISTORY_TOOL}]
"""


class _Folder:
    """One second Hermes' folder. A lock of its own: what lies in one keeps no other profile's turns waiting."""

    def __init__(self) -> None:
        self.lock = threading.Lock()
        self.now: dict[str, "Snapshot"] = {}        # file -> the turn whose snapshot lies there
        self.swept = False                          # nothing of an earlier process is left in it


_FOLDERS: dict[str, _Folder] = {}


@functools.cache
def plugin_files() -> dict[str, str]:
    """Below the second Hermes' home. Read once: of the version of the plugin that is loaded."""
    source = Path(__file__).with_name("history_tool.py").read_text(encoding="utf-8")
    return {f"plugins/{NAME}/plugin.yaml": MANIFEST, f"plugins/{NAME}/__init__.py": source}


class Snapshot:
    """What the tool answers from during one turn. ``said``: what ``dsp.tools.prepared`` made; None where there is nothing,
    and then the tool says so. ``number``: which turn it is, in the order they came. Called from the relay's worker threads."""

    def __init__(self, run: Path, session: str, said: Optional[Mapping[str, Any]], until: float, number: int = 0) -> None:
        self.run, self.said = Path(run), None if said is None else {**said, "until": until}
        self.name = history_tool.file_name(session)
        self._of = _FOLDERS.setdefault(str(self.run), _Folder())
        self.number = number
        self.there = said is None                   # nothing (more) to be written

    def begin(self) -> None:
        """What an earlier turn of the conversation left is gone when this returns: it may be of another message. Raises
        ``OSError`` where it cannot be taken away. One that comes to it after the turn that followed it (Hermes has given it
        up by then) leaves the place to that."""
        with self._of.lock:
            there = self._of.now.get(self.name)
            if there is not None and there.number > self.number:
                return
            self._of.now[self.name] = self
            _remove(self.run, self.name)
            swept, self._of.swept = self._of.swept, True
        if not swept:                               # a gateway that was killed took nothing away
            threading.Thread(target=_sweep, args=(self.run, self._of), name="ctx-discord-policy-sweep", daemon=True).start()

    def write(self) -> None:
        """Does nothing once it is there, and where the second Hermes' folder is not there yet: then once more."""
        from ..broker.second_hermes import put

        with self._of.lock:
            if self.there or self._of.now.get(self.name) is not self:
                return
            try:
                put(self.run, os.path.join("hermes", *history_tool.PLACE, self.name), json.dumps(self.said))
            except FileNotFoundError:
                return
            except OSError:
                logger.warning("ctx_discord_policy: the channel's history could not be written for a turn in %s; the model is "
                               "told that it is not available", self.run, exc_info=True)
            self.there = True

    def end(self) -> None:
        with self._of.lock:
            if self._of.now.get(self.name) is not self:         # the next turn's by now
                return
            del self._of.now[self.name]
            try:
                _remove(self.run, self.name)
            except OSError:
                logger.warning("ctx_discord_policy: a channel's history could not be taken away in %s", self.run,
                               exc_info=True)


def _folder(run: Path) -> Optional[int]:
    """The folder the snapshots are in, opened as the broker opens what is in there: no link on the way is followed. None
    where the second Hermes has no folder yet."""
    from ..broker.second_hermes import folder_in

    try:
        return folder_in(run, ("hermes", *history_tool.PLACE))
    except FileNotFoundError:
        return None


def _sweep(run: Path, of: _Folder) -> None:
    """What no turn of this process has put there is taken away. Beside the turns, however much it is: how much that is, is up
    to the second Hermes."""
    folder = None
    try:
        folder = run.joinpath("hermes", *history_tool.PLACE) if os.name != "posix" else _folder(run)
        if folder is None:
            return
        with os.scandir(folder) as entries:
            for entry in entries:
                with of.lock, contextlib.suppress(FileNotFoundError):       # one a turn has taken away since
                    if entry.name not in of.now and not entry.is_dir(follow_symlinks=False):
                        os.unlink(entry.path) if os.name != "posix" else os.unlink(entry.name, dir_fd=folder)
    except OSError:
        logger.warning("ctx_discord_policy: what an earlier gateway left in %s could not be taken away", run, exc_info=True)
    finally:
        if isinstance(folder, int):
            os.close(folder)


def _remove(run: Path, name: str) -> None:
    if os.name != "posix":
        run.joinpath("hermes", *history_tool.PLACE, name).unlink(missing_ok=True)
        return
    folder = _folder(run)
    if folder is None:
        return
    try:
        os.unlink(name, dir_fd=folder)
    except (FileNotFoundError, IsADirectoryError):      # the tool reads no folder either
        pass
    finally:
        os.close(folder)


__all__ = ["MANIFEST", "NAME", "Snapshot", "plugin_files"]
