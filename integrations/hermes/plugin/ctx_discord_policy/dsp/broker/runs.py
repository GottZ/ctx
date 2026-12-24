"""The runs a second Hermes was working on, written down for the next one.

Hermes keeps a conversation in order: a run whose process was killed stays "unknown", and every later message of that
conversation waits behind it until somebody says that this run will not finish (``POST
/v1/runs/{id}/resolve-unknown``). Only whoever started the run can say so. This file holds what that takes, so that a
conversation goes on after a second Hermes, the broker or the gateway was killed in the middle of an answer.

Per run: the conversation, the key it was handed over with, and Hermes' id for it. Until Hermes has given the id, the
message itself: asking again with the same key and the same message is how Hermes says which run it made of it. And
per conversation that nobody can let go any more, under which name it goes on (:meth:`Runs.begin_anew`). The file lies
beside the second Hermes' folder, readable by its owner only.
"""

from __future__ import annotations

import json
import logging
import os
import tempfile
import threading
import uuid
from pathlib import Path
from typing import Any, Iterable, Optional

from .keeper import regain

logger = logging.getLogger("ctx_discord_policy.broker")


class Runs:
    def __init__(self, path: Path, way: Iterable[str] = ()) -> None:
        """``way``: the plugin's folders that lead to it, from the outermost on."""
        self.path, self._way = Path(path), tuple(way) or (os.path.realpath(path.parent),)
        for place in self._way:
            regain(place)
        self._retired, self._lock = False, threading.Lock()
        self._open: dict[str, dict[str, Any]] = {}
        self._names: dict[str, str] = {}
        for left in self.path.parent.glob(self.path.name + ".*"):       # a write a kill cut short
            left.unlink(missing_ok=True)
        regain(str(self.path), folder=False)
        try:
            stored = json.loads(self.path.read_text(encoding="utf-8"))
            self._open = {str(k): dict(v) for k, v in stored["runs"].items()}
            self._names = {str(k): str(v) for k, v in stored["names"].items()}
        except FileNotFoundError:
            pass
        except (OSError, ValueError, AttributeError, TypeError, KeyError):
            logger.warning("%s cannot be read; conversations with an unfinished run may wait for it", self.path,
                           exc_info=True)

    def name(self, session: str) -> str:
        """Under which name Hermes knows the conversation."""
        return self._names.get(session, session)

    def begin_anew(self, session: str) -> None:
        """Its next message begins a conversation under a new name: in the old one everything would wait forever."""
        self._names[session] = f"{session}~{uuid.uuid4().hex[:8]}"
        self._open = {k: v for k, v in self._open.items() if v.get("session") != session}
        self._write()

    def left(self, session: Optional[str] = None) -> dict[str, dict[str, Any]]:
        """The runs not settled yet, by key; of one conversation, or of all."""
        return {k: dict(v) for k, v in self._open.items() if session is None or v.get("session") == session}

    def handing_over(self, key: str, session: str, body: dict[str, Any], by: str = "") -> None:
        """Before Hermes is asked. ``by``: a mark of the API key it is asked with; no other can settle the run. Raises
        ``OSError`` where it cannot be written down: a run nobody knows of after a kill would hold its conversation up
        forever, so Hermes is not asked then."""
        self._open[key] = {"session": session, "by": by, "body": body}
        try:
            self._store()
        except OSError:
            del self._open[key]
            raise

    def accepted(self, key: str, run_id: str) -> None:
        if key in self._open:
            self._open[key] = {"session": self._open[key]["session"], "by": self._open[key]["by"], "run_id": run_id}
            self._write()

    def settled(self, key: str) -> None:
        if self._open.pop(key, None) is not None:
            self._write()

    def retire(self) -> None:
        """From here on nothing is written: the file goes with the folder its runs are in, and another takes its place."""
        with self._lock:
            self._retired = True

    def _store(self) -> None:
        with self._lock:
            if self._retired:
                raise OSError("its folder has been laid aside")
            self._replace()

    def _replace(self) -> None:
        """As a whole, by a new file in its place: a killed broker leaves the old one or the new one."""
        for place in self._way:
            regain(place)
        fd, name = tempfile.mkstemp(prefix=self.path.name + ".", dir=self.path.parent)
        try:
            with os.fdopen(fd, "w", encoding="utf-8") as out:
                json.dump({"runs": self._open, "names": self._names}, out)
            os.replace(name, self.path)
        except OSError:
            Path(name).unlink(missing_ok=True)          # half a file, on a disk that is full
            raise

    def _write(self) -> None:
        """Where it fails the file knows of more than there is, which costs a question to Hermes and no conversation."""
        try:
            self._store()
        except OSError:
            logger.warning("%s cannot be written", self.path, exc_info=True)
