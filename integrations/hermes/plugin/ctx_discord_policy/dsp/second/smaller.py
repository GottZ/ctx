"""Hermes makes a picture smaller in a process of its own, each picture in another one, inside of the second Hermes.

How much memory a picture takes for that and how long is up to whoever made the file. So this is put in the place of Hermes' function
(:meth:`Apart.take_over`), by the one name everything in Hermes calls it by, and each picture goes to a process that has Hermes' own
function do it with that one. What it takes too much of, and how it ends, is about this picture and no other, and about nobody else's
answer.

* **Memory:** it gets what :func:`.memory.unpacks` says that the picture takes, and is only begun where this process has as much left
  itself, beside all the others (:meth:`.memory.Memory.takes`): together they stay within what the operator gave the profile. A picture
  that takes more than its beginning says fails there. Where only others are in its way, it waits for them. A WebP or a GIF
  can take more or less by what Hermes does with it: where there is no room for the more, it is tried with the less.
* **Time:** whoever asks says how much there is (:mod:`.pictures`: a part of what is left of the turn), and ``over``, whether anybody
  still waits. Then it is ended.
* It has the lowest priority there is, and of this process' environment only what Python and Hermes need to be loaded: no key.

This is the fourth file of the plugin that :mod:`.history_tool` is, and that process as well: ``python smaller.py``, with the order on
its input and what came of it on its output."""

from __future__ import annotations

import base64
import importlib
import importlib.util
import json
import logging
import os
import subprocess
import sys
import time
from pathlib import Path
from typing import Any, Callable, Mapping, NamedTuple, Optional

logger = logging.getLogger("ctx_discord_policy")

METHOD = "_try_shrink_image_parts_in_messages"          # of Hermes' agent, which everything in Hermes calls that makes one smaller
MODULE = "agent.vision_message_prep"                    # where its class is. What it leads to is elsewhere in each version
PART = "_shrink_data_url"           # what that has for each picture: what came of it, and whether it is too large and stays so
AS_PNG = ("agent.image_routing", "_transcode_to_png")   # done to a WebP on its way in, for a model on Hermes' own local server
PASSED_ENV = ("PATH", "LANG", "LC_ALL", "LC_CTYPE", "LD_LIBRARY_PATH", "HOME", "HERMES_HOME", "TMPDIR", "TMP", "TEMP", "PYTHONPATH",
              "PYTHONPYCACHEPREFIX", "SYSTEMROOT")
LOOKS = 0.2                         # seconds between two looks whether anybody still waits


class Done(NamedTuple):
    """What came of one picture."""
    made: Any = None                # what stands in its place, or None
    failed: bool = True             # it is too large, and could not be made smaller
    crowded: bool = False           # for want of the room that others had


class Apart:
    def __init__(self, memory: Any, unpacks: Callable[..., float]) -> None:
        self.memory, self.unpacks = memory, unpacks
        self.there = False                              # it is in the place of Hermes' function

    def take_over(self, smaller: Callable[..., bool], as_png: Callable[[bytes], Optional[bytes]]) -> None:
        """Both take the place of Hermes'. Where they cannot, nothing is made smaller here: ``there`` stays False."""
        try:
            cls, (module, name) = _of_hermes(), AS_PNG
            routing = importlib.import_module(module)
            getattr(routing, name)
            if getattr(cls, METHOD)([]) is not False:   # as :meth:`.pictures.Pictures.smaller` is to say it as well
                raise TypeError(f"{METHOD} says something else than whether there is anything to be sent now")
            setattr(cls, METHOD, staticmethod(smaller))
            setattr(routing, name, as_png)
            self.there = True
        except Exception:  # noqa: BLE001 -- another Hermes than those this was written for
            logger.error("ctx_discord_policy: this Hermes makes pictures smaller in another way than the plugin knows; a request with one "
                         "that is too large goes without its pictures", exc_info=True)

    def smaller(self, part: Mapping[str, Any], picture: bytes, how: Mapping[str, Any], over: Callable[[], bool], seconds: float) -> Done:
        """``part``: of a message, with ``picture`` in it. ``how``: as Hermes wants it."""
        return self._do({"part": part, "how": dict(how)}, picture, over, seconds)

    def as_png(self, picture: bytes, over: Callable[[], bool], seconds: float) -> Optional[bytes]:
        made = self._do({"picture": base64.b64encode(picture).decode()}, picture, over, seconds).made
        return base64.b64decode(made) if made else None

    def _do(self, order: dict[str, Any], picture: bytes, over: Callable[[], bool], seconds: float) -> Done:
        until, who, size = time.monotonic() + seconds, object(), self.unpacks(picture)
        while True:
            if over() or time.monotonic() >= until:     # it has not had its turn, which says nothing about it
                return Done(crowded=True)
            if fits := self.memory.takes(who, size):
                break
            if fits is False:
                less = self.unpacks(picture, False)
                if less >= size:
                    return Done()
                size = less                             # which does for most of them; one that takes more fails there
                continue
            time.sleep(LOOKS)
        try:
            return self._run({**order, "bytes": int(size)}, over, until)
        except (MemoryError, OSError, RuntimeError):    # no process to be had, which says nothing about the picture
            logger.warning("ctx_discord_policy: a picture could not be made smaller just now", exc_info=True)
            return Done(crowded=True)
        finally:
            self.memory.gives_back(who)

    def _run(self, order: dict[str, Any], over: Callable[[], bool], until: float) -> Done:
        said: Optional[bytes] = json.dumps(order).encode()
        size, out = len(said), None
        with subprocess.Popen([sys.executable, "-P", os.path.abspath(__file__)], stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                              env={name: os.environ[name] for name in PASSED_ENV if name in os.environ}) as process:
            try:
                while out is None:
                    try:
                        out, _ = process.communicate(said, timeout=max(0.0, min(LOOKS, until - time.monotonic())))
                    except subprocess.TimeoutExpired:
                        said = None                     # it is on its way, or there
                        if over() or time.monotonic() >= until:
                            logger.warning("ctx_discord_policy: a picture of %d bytes was given up: %s", size,
                                           "nobody waits any more" if over() else "it took all of its time")
                            return Done()
            finally:
                process.kill()                          # nothing, where it has ended
        if process.returncode or not out:
            logger.warning("ctx_discord_policy: a picture of %d bytes could not be made smaller (exit %d)", size, process.returncode)
            return Done()
        done = json.loads(out)
        self.memory.beside = max(self.memory.beside, int(done["had"]))
        return Done(done["made"], bool(done["failed"]))


def _of_hermes() -> Any:
    """The class of Hermes' that has it."""
    return next(one for one in vars(importlib.import_module(MODULE)).values() if METHOD in getattr(one, "__dict__", {}))


# ── the process ──────────────────────────────────────────────────────────────────────────────────────

def _prepared(order: Mapping[str, Any]) -> Callable[[], tuple[Any, bool]]:
    """What is to be done, with all of Hermes there that it needs."""
    if "picture" in order:
        module, name = AS_PNG
        as_png, picture = getattr(importlib.import_module(module), name), base64.b64decode(order["picture"])
        return lambda: (base64.b64encode(made).decode() if (made := as_png(picture)) else None, not made)
    shrink, failed = getattr(_of_hermes(), METHOD), []
    importlib.import_module("tools.vision_tools")
    # The method knows by name what it leads to, and looks that up when it is called.
    where = next(importlib.import_module(cell.cell_contents) for cell in shrink.__closure__ if "." in str(cell.cell_contents))
    each = getattr(where, PART)

    def noted(*args: Any, **how: Any) -> Any:
        done = each(*args, **how)
        failed.append(done[1])
        return done
    setattr(where, PART, noted)

    def does() -> tuple[Any, bool]:
        messages = [{"role": "user", "content": [order["part"]]}]
        shrink(messages, **order["how"])
        part = messages[0]["content"][0]
        return None if part == order["part"] else part, any(failed)
    return does


def main() -> None:
    out = os.dup(1)
    os.dup2(2, 1)                                       # whatever else is printed here is no answer
    if hasattr(os, "nice"):
        os.nice(19)
    beside = importlib.util.spec_from_file_location("ctx_discord_policy_memory", Path(__file__).with_name("memory.py"))
    memory = importlib.util.module_from_spec(beside)    # type: ignore[arg-type]
    beside.loader.exec_module(memory)                   # type: ignore[union-attr]
    order = json.loads(sys.stdin.buffer.read())
    memory.prepare_pillow()
    does = _prepared(order)
    had = memory.keep_to(order["bytes"])
    made, failed = does()
    with os.fdopen(out, "w", encoding="utf-8") as answer:
        json.dump({"made": made, "failed": failed, "had": had}, answer)


if __name__ == "__main__":
    main()
