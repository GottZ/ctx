"""The runs a second Hermes was working on, written down for the next one.

Hermes keeps a conversation in order: a run whose process was killed stays "unknown", and every later message of that
conversation waits behind it until somebody says that this run will not finish (``POST
/v1/runs/{id}/resolve-unknown``). Only whoever started the run can say so. This file holds what that takes, so that a
conversation goes on after a second Hermes, the broker or the gateway was killed in the middle of an answer.

Per run: the conversation, the key it was handed over with, and Hermes' id for it. Until Hermes has given the id, the
message itself: asking again with the same key and the same message is how Hermes says which run it made of it. The
file lies beside the second Hermes' folder, readable by its owner only.
"""

from __future__ import annotations

import json
import logging
import os
import tempfile
from pathlib import Path
from typing import Any, Optional

logger = logging.getLogger("ctx_discord_policy.broker")


class Runs:
    def __init__(self, path: Path) -> None:
        self.path = Path(path)
        self._open: dict[str, dict[str, Any]] = {}
        for left in self.path.parent.glob(self.path.name + ".*"):       # a write a kill cut short
            left.unlink(missing_ok=True)
        try:
            stored = json.loads(self.path.read_text(encoding="utf-8"))
            self._open = {str(k): dict(v) for k, v in stored.items()}
        except FileNotFoundError:
            pass
        except (OSError, ValueError, AttributeError, TypeError):
            logger.warning("%s cannot be read; conversations with an unfinished run may wait for it", self.path,
                           exc_info=True)

    def left(self, session: Optional[str] = None) -> dict[str, dict[str, Any]]:
        """The runs not settled yet, by key; of one conversation, or of all."""
        return {k: dict(v) for k, v in self._open.items() if session is None or v.get("session") == session}

    def handing_over(self, key: str, session: str, body: dict[str, Any]) -> None:
        self._open[key] = {"session": session, "body": body}
        self._write()

    def accepted(self, key: str, run_id: str) -> None:
        if key in self._open:
            self._open[key] = {"session": self._open[key]["session"], "run_id": run_id}
            self._write()

    def settled(self, key: str) -> None:
        if self._open.pop(key, None) is not None:
            self._write()

    def forget_all(self) -> None:
        """The folder they were in is gone."""
        if self._open:
            self._open = {}
            self._write()

    def _write(self) -> None:
        """As a whole, by a new file in its place: a killed broker leaves the old one or the new one."""
        try:
            fd, name = tempfile.mkstemp(prefix=self.path.name + ".", dir=self.path.parent)
            with os.fdopen(fd, "w", encoding="utf-8") as out:
                json.dump(self._open, out)
            os.replace(name, self.path)
        except OSError:
            logger.warning("%s cannot be written; a kill in the middle of an answer would leave its conversation "
                           "waiting", self.path, exc_info=True)
