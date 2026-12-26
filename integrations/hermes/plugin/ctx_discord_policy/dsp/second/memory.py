"""The memory of the second Hermes: what a request to the model leaves goes with it, what a picture takes to be made smaller is
known before Hermes does that, and one that has none left ends.

This is the third file of the plugin that :mod:`.history_tool` is, and like that one it imports nothing of the plugin.

**What a request leaves.** One carries the whole conversation, every picture in it as text, so megabytes; and two things that
hold it go on holding themselves when it is over: Hermes' own function around a plugin's
(``hermes_cli/middleware.py:_run_execution_chain``, there only because :mod:`.pictures` is asked about each request), which
:func:`cut` takes apart; and each answer with its stream in httpx, whoever sends the request. Such a circle is there until Python
looks for it, and when it does goes by how many objects there are, not by how large they are: with Python 3.14.4 that was not
before a second Hermes had filled 4 GB, after some 300 messages in conversations with a picture. So it is asked to look after
each request (:func:`tidy`). Through all there is, half a million objects of Hermes' own, a look takes 280 to 550 ms, in which
nobody else gets on. So that is set aside after the first one, as Hermes does it by itself since 1.0, and a look takes 1 to 5.
What the conversations add makes it longer again: the next look goes through everything once the short ones have taken as long as
that together. So there is no more than twice the work, however many conversations there are, and nothing is set aside for good.

**A picture.** Hermes makes one smaller where the provider refuses it as too large, and unpacks it for that, whatever its file
takes: a picture of half a megabyte can have two gigabytes in it. So its beginning is read first (:func:`unpacks`), and Hermes
gets to do it only where that fits into what this process has left, with what others are at that moment unpacking and with room
for a message (:meth:`Memory.takes`). All the pictures of a request count together: Hermes unpacks one after the other, and
nobody can stop it in between.

**None left.** The process goes on then, answers whoever asks how it is, and fails with every message: "can't start new
thread", ``MemoryError``. :class:`Memory` sees these where they come up, in a request or in what Hermes writes into its log. They
say no more than that it is time to look: a picture with a million columns brings a ``MemoryError`` about with gigabytes to spare,
and several large requests at once can take it all and give it back. So once no other turn is at work, from its first request to
its end, as Hermes does its own work between two requests, it is tried whether what a message needs is to be had. Only where it is not, this process ends itself. Its broker knows the exit
(``dsp/broker/second_hermes.py:NO_MEMORY``), says to whoever waits that the answer was interrupted, and starts the next one."""

from __future__ import annotations

import _thread
import base64
import contextlib
import errno
import gc
import logging
import math
import mmap
import os
import re
import threading
import time
from typing import Any, Callable, Iterator, Optional

logger = logging.getLogger("ctx_discord_policy")

NO_MEMORY = 71                      # how it ends itself: EX_OSERR, "cannot fork"
NO_THREAD = "can't start new thread"                    # as Python says it, in a RuntimeError with nothing else in it
MOST = 10_000_000                   # bytes of a message Hermes takes (its MAX_REQUEST_BYTES)
# Bytes for each pixel at the most, while Hermes makes a picture smaller (``tools/vision_tools.py:_resize_image_for_vision``), with
# Pillow 13.0.0: measured, and one more; the suite holds them against every Hermes it runs with. A PNG is there once, and what is
# written of it four times over, of which nothing need be saved for all that its file is small; a WebP twice in its decoder, and as
# what comes from that; a JPEG written in several passes has its coefficients beside it.
WITH_ALPHA, PNG, WEBP, IN_PASSES, OTHER = 22, 16, 17, 14, 9
LEAST = 64                          # pixels: narrower than that it makes none, so it makes a thin one larger before it gives up
WRITTEN = 16                        # and for each byte of its file: what Hermes writes of it, in all the forms it has that in
PASSES = 100                        # of a JPEG. Encoders make 10 to 20; each goes through the whole picture, also one of 200 bytes
PARTS = 1000                        # and before the first one: a profile of colours can have 255. Pillow puts them together one by
                                    # one, and takes half a minute for a file full of them
BLOCK = 64 << 20                    # as Pillow gets its memory. In pieces above 32 MiB the C library gives each back by itself
                                    # (glibc: DEFAULT_MMAP_THRESHOLD_MAX); with Pillow's 16 every picture left some of its behind
_MARKER = re.compile(rb"\xff[^\x00\x01\xd0-\xd8\xff]")          # in a JPEG, but for those that stand alone and those within a pass
LAST_WORDS = (b"ctx_discord_policy: this Hermes has used up the memory it may have (member_memory_mb) and could answer nobody any "
              b"more; it ends, and the next one is started\n")

_at_it = threading.Lock()
_took = _since = 0.0                # seconds: the last look through everything, and all the others since


def tidy() -> None:
    """What is only held by itself is gone when this returns; or soon, where another thread is at it already."""
    global _took, _since
    if not _at_it.acquire(blocking=False):
        return
    try:
        began, everything = time.perf_counter(), _since >= _took
        if everything:
            gc.unfreeze()
        gc.collect()
        if everything:
            gc.freeze()
        took = time.perf_counter() - began
        _took, _since = (took, 0.0) if everything else (_took, _since + took)
    finally:
        _at_it.release()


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


def room_for(size: int, beside: int = 0) -> bool:
    """Whether there is what a message needs: a thread, and a request, as text and as it goes out. ``beside``: and so many bytes
    more, which are asked for and not touched. Nothing here waits: ``threading.Thread.start`` would, until the new thread says
    that it is there, and one that has no memory for that never does."""
    try:
        with contextlib.closing(mmap.mmap(-1, beside)) if beside else contextlib.nullcontext():
            _thread.start_new_thread(int, ())
            return bool((" " * size).encode()) or not size
    except (MemoryError, RuntimeError, OSError, OverflowError, ValueError):
        return False


def unpacks(picture: bytes) -> float:
    """How many bytes Hermes takes at the most to make this picture smaller: of its beginning, nothing is unpacked here, and Pillow
    is not asked, as some pictures keep that at their beginning for half a minute. ``picture``: as it stands in a request. 0 where it
    is none, infinite where Hermes would not get to an end with it."""
    data = picture
    with contextlib.suppress(Exception):                # another Pillow, or none
        from PIL import Image

        Image.core.set_block_size(BLOCK)
    try:
        if data[:5] == b"data:" or data[:4] not in (b"\x89PNG", b"GIF8", b"RIFF") and data[:3] != b"\xff\xd8\xff":
            data = base64.b64decode(data.partition(b",")[2] if data[:5] == b"data:" else data)
        width, height, each = _beginning(data)
        if each == math.inf:
            return each
        return _pixels(width, height, each) + len(data) * WRITTEN if width * height else 0
    except MemoryError:
        return math.inf
    except (ValueError, IndexError):
        return 0


def _pixels(width: int, height: int, each: float) -> float:
    """What they take. Of a thin picture those that Hermes makes of it, and it writes more of these than there were in the file."""
    larger = max(1.0, LEAST / max(1, min(width, height))) ** 2
    return int(width * height * larger) * (each if larger == 1 else each + WRITTEN)


def _beginning(data: bytes) -> tuple[int, int, float]:
    """How wide and how high a picture is, and what each pixel takes; three times 0 where it is none. Of a file that says its size
    more than once, the one that takes the most."""
    if data[:4] == b"\x89PNG":
        found, at = [(0, 0, 0.0)], 8
        while data[at + 4:at + 8] not in (b"IDAT", b""):
            if data[at + 4:at + 8] == b"IHDR":
                found.append((int.from_bytes(data[at + 8:at + 12], "big"), int.from_bytes(data[at + 12:at + 16], "big"),
                              WITH_ALPHA if data[at + 17] & 4 else PNG))
            at += 12 + int.from_bytes(data[at:at + 4], "big")
        return max(found, key=lambda one: _pixels(*one))
    if data[:4] == b"GIF8":
        width, height = int.from_bytes(data[6:8], "little"), int.from_bytes(data[8:10], "little")
        at = 13 + (3 << (data[10] & 7) + 1 if data[10] & 0x80 else 0)
        while data[at] == 0x21:                         # what is said before the first picture in it
            at += 2
            while data[at]:
                at += 1 + data[at]
            at += 1
        left, top, wide, high = (int.from_bytes(data[at + n:at + n + 2], "little") for n in (1, 3, 5, 7))
        return max(width, left + wide), max(height, top + high), OTHER
    if data[:4] == b"RIFF" and data[8:12] == b"WEBP":
        kind, sizes = data[12:16], int.from_bytes(data[21:25], "little")
        if kind == b"VP8X":
            return int.from_bytes(data[24:27], "little") + 1, int.from_bytes(data[27:30], "little") + 1, WEBP
        if kind == b"VP8L":
            return (sizes & 0x3fff) + 1, (sizes >> 14 & 0x3fff) + 1, WEBP
        return int.from_bytes(data[26:28], "little") & 0x3fff, int.from_bytes(data[28:30], "little") & 0x3fff, WEBP
    return _jpeg(data) if data[:2] == b"\xff\xd8" else (0, 0, 0)


def _jpeg(data: bytes) -> tuple[int, int, float]:
    """The same of a JPEG, up to its end: what follows is another one, as phones put it there."""
    width = height = passes = parts = at = 0
    in_passes = False
    while found := _MARKER.search(data, at):
        kind, at = data[found.end() - 1], found.end()
        if kind == 0xd9 or passes > PASSES or parts > PARTS:
            break
        passes, parts = passes + (kind == 0xda), parts + (not passes)
        if 0xc0 <= kind <= 0xcf and kind not in (0xc4, 0xc8, 0xcc):
            high, wide = int.from_bytes(data[at + 3:at + 5], "big"), int.from_bytes(data[at + 5:at + 7], "big")
            width, height = max((width, height), (wide, high), key=lambda one: _pixels(*one, OTHER))
            in_passes = in_passes or kind & 3 == 2
        at += int.from_bytes(data[at:at + 2], "big")
    return width, height, math.inf if passes > PASSES or parts > PARTS else IN_PASSES if in_passes or passes > 1 else OTHER


def _is_so(still: Callable[[], bool]) -> bool:
    try:
        return still()
    except MemoryError:                                 # not even that is to be had
        return False


class Memory(logging.Handler):
    """Sees where it runs out. As a handler of Hermes' log it hears of what no plugin is asked about, as a message that could not
    even be taken in."""

    def __init__(self, last: Callable[[], None] = lambda: None) -> None:
        """``last``: done before this process ends."""
        super().__init__(logging.WARNING)
        self.last, self.end = last, os._exit
        self.largest = MOST                             # or a request that was larger: a conversation is longer than a message
        self.short = False                              # it ran out, and nobody has looked since
        self._ending = False
        self._turns: dict[Any, Callable[[], bool]] = {}         # those at work, and whether one still is
        self._unpacking: dict[Any, float] = {}          # turns whose pictures Hermes is making smaller, and what that takes
        self._count = threading.RLock()                 # what is done last can come by here again

    def begins(self, turn: Any, still: Callable[[], bool] = lambda: True) -> None:
        """``still``: says whether somebody waits for it, as Hermes before 1.0 does not say of each that it is over."""
        with self._count:
            self._turns.setdefault(turn, still)

    def forget(self, turn: Any) -> None:
        with self._count:
            self._turns.pop(turn, None)
            self._unpacking.pop(turn, None)

    def ends(self, turn: Any) -> None:
        self.forget(turn)
        self.look(None)

    def sent(self, turn: Any, error: Any, size: int) -> None:
        """A request of ``size`` is over, and what it leaves is gone. ``error``: with this, or None."""
        self.largest = max(self.largest, size)
        self.look(error, turn)

    def takes(self, turn: Any, size: float) -> Optional[bool]:
        """Hermes is about to unpack pictures of ``turn``, which takes ``size``: whether there is room for that. It is held for it
        until :meth:`gives_back`. None: there is not, and others are at the same."""
        with self._count:
            self._unpacking.pop(turn, None)
            others = sum(self._unpacking.values())
            if size < math.inf and room_for(self.largest, int(size + others)):
                self._unpacking[turn] = size
                return True
            return None if others and size < math.inf else False

    def gives_back(self, turn: Any) -> None:
        with self._count:
            self._unpacking.pop(turn, None)

    def at_work(self, but: Any = None) -> int:
        """How many turns are, not counting that one."""
        with self._count:
            return sum(_is_so(still) for turn, still in self._turns.items() if turn is not but)

    def emit(self, record: logging.LogRecord) -> None:
        said = record.args if isinstance(record.args, tuple) else ()
        for error in (record.exc_info[1] if isinstance(record.exc_info, tuple) else None, *said):
            if isinstance(error, BaseException):
                self.look(error)

    def look(self, error: Any, of: Any = None) -> None:
        """``error`` came up, or something is over; ``of``: in this turn. Does not return where there is no memory left."""
        try:
            self.short = self.short or ran_out(error) is not None
            if not self.short or self._ending or self.at_work(but=of):          # the last of them looks
                return
            tidy()
            if room_for(self.largest):
                self.short = False
                return
        except MemoryError:
            pass
        with self._count:                               # none begins from here on
            if self._ending or self.at_work(but=of):    # one has since, and may be what took it: that one looks
                return
            self._ending = True
            try:
                self.last()
            except Exception:  # noqa: BLE001 -- it ends either way
                pass
            try:
                os.write(2, LAST_WORDS)
            finally:
                self.end(NO_MEMORY)
