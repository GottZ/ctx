"""The memory of the second Hermes: what a request to the model leaves goes with it, and one that has none left ends.

This is the third file of the plugin that :mod:`.history_tool` is, and like that one it imports nothing of the plugin.

**What a request leaves.** One carries the whole conversation, every picture in it as text, so megabytes; and two things that
hold it go on holding themselves when it is over: Hermes' own function around a plugin's
(``hermes_cli/middleware.py:_run_execution_chain``, there only because :mod:`.pictures` is asked about each request), which
:func:`cut` takes apart; and each answer with its stream in httpx, whoever sends the request. Such a circle is there until Python
looks for it, and when it does goes by how many objects there are, not by how large they are: with Python 3.14.4 that was not
before a second Hermes had filled 4 GB, after some 270 messages in conversations with a picture. So it is asked to look after
each request (:func:`tidy`). With what Hermes itself consists of, half a million objects, one look takes 280 to 550 ms, in which
nobody else gets on; that is set aside after the first one, as Hermes does it by itself since 1.0, and then it takes 1 to 2.

**None left.** The process goes on then, answers whoever asks how it is, and fails with every message: "can't start new
thread", ``MemoryError``. :class:`Memory` sees these where they come up, in a request or in what Hermes writes into its log, and
tries what a message needs. Where that is not to be had, or it was and the next message fails again, this process ends itself.
Its broker knows the exit (``dsp/broker/second_hermes.py:NO_MEMORY``), says to whoever waits that the answer was interrupted, and
starts the next one."""

from __future__ import annotations

import errno
import gc
import logging
import os
import threading
from typing import Any, Callable, Iterator, Optional

logger = logging.getLogger("ctx_discord_policy")

NO_MEMORY = 71                      # how it ends itself: EX_OSERR, "cannot fork"
NO_THREAD = "can't start new thread"                    # as Python says it, in a RuntimeError with nothing else in it
MOST = 10_000_000                   # bytes of a message Hermes takes (its MAX_REQUEST_BYTES)
SEEN = "_ctx_discord_policy_seen"   # on an exception that was looked at: it comes by once for each place that writes it down
LAST_WORDS = (b"ctx_discord_policy: this Hermes has used up the memory it may have (member_memory_mb) and could answer nobody any "
              b"more; it ends, and the next one is started\n")

_first = threading.Lock()


def tidy() -> None:
    """What is only held by itself is gone when this returns; or soon, where another thread is at it already."""
    gc.collect()
    if _first.acquire(blocking=False):                  # never let go
        gc.freeze()


def cut(call: Any) -> None:
    """``call`` is what Hermes gives a plugin for what comes after it, and it has been used, which it can be once. The function
    it calls holds itself, by the name it has inside of itself, and with it the request: no more."""
    for cell in getattr(call, "__closure__", None) or ():
        try:
            inner = cell.cell_contents
        except ValueError:                              # nothing in it
            continue
        if any(own is cell for own in getattr(inner, "__closure__", None) or ()):
            cell.cell_contents = None


def weight(value: Any) -> int:
    """How long all the text in a request is."""
    if isinstance(value, (str, bytes)):
        return len(value)
    if isinstance(value, dict):
        return sum(map(weight, value.values()))
    return sum(map(weight, value)) if isinstance(value, (list, tuple)) else 0


def _chain(error: Any) -> Iterator[BaseException]:
    """``error``, and those it was made of."""
    seen, left = set(), [error]
    while left:
        one = left.pop()
        if isinstance(one, BaseException) and id(one) not in seen:
            seen.add(id(one))
            yield one
            left += [one.__cause__, one.__context__, *(getattr(one, "exceptions", None) or ())]


def ran_out(error: Any) -> Optional[BaseException]:
    """That among them that says there was no memory, or no thread, which takes some. By what it is, not by what a text says: a
    provider can say back what somebody wrote."""
    for one in _chain(error):
        if isinstance(one, MemoryError) or type(one) is RuntimeError and one.args == (NO_THREAD,) \
                or isinstance(one, OSError) and one.errno == errno.ENOMEM:
            return one
    return None


def room_for(size: int) -> bool:
    """Whether there is what a message needs: a thread, and a request, as text and as it goes out."""
    try:
        thread = threading.Thread(target=int, daemon=True)
        thread.start()
        thread.join()
        return bool((" " * size).encode()) or not size
    except (MemoryError, RuntimeError):
        return False


class Memory(logging.Handler):
    """Sees where it runs out. As a handler of Hermes' log it hears of what no plugin is asked about, as a message that could not
    even be taken in."""

    def __init__(self, last: Callable[[], None] = lambda: None) -> None:
        """``last``: done before this process ends."""
        super().__init__(logging.WARNING)
        self.last, self.end = last, os._exit
        self.largest = MOST                             # or a request that was larger: a conversation is longer than a message
        self.before = False                             # it ran out since the last answer, and there was room again

    def answered(self, size: int) -> None:
        self.before, self.largest = False, max(self.largest, size)

    def emit(self, record: logging.LogRecord) -> None:
        said = record.args if isinstance(record.args, tuple) else ()
        for error in (record.exc_info[1] if isinstance(record.exc_info, tuple) else None, *said):
            if isinstance(error, BaseException) and self.look(error):
                return

    def look(self, error: BaseException) -> bool:
        """``error`` came up. Returns whether it is about memory; not at all where there is none left."""
        try:
            what = ran_out(error)
            if what is None or getattr(what, SEEN, False):
                return what is not None
            setattr(what, SEEN, True)
            tidy()
            if not self.before and room_for(self.largest):
                self.before = True
                logger.warning("ctx_discord_policy: there was no memory left for a moment (%s)", type(what).__name__)
                return True
        except MemoryError:
            pass
        try:
            self.last()
        except Exception:  # noqa: BLE001 -- it ends either way
            pass
        try:
            os.write(2, LAST_WORDS)
        finally:
            self.end(NO_MEMORY)
        return True
