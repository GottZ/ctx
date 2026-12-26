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
nobody can stop it in between. What is read here has to be what Pillow reads there, and it reads a file that is not as it should be in
ways of its own: it skips what means nothing, or takes the file for one of another kind. So there is one rule: a picture has a size
only where each byte up to that is understood, and any other never fits. ``tests/unit/test_second_measure.py`` holds it against Pillow.

**None left.** The process goes on then, answers whoever asks how it is, and fails with every message: "can't start new
thread", ``MemoryError``. :class:`Memory` sees these where they come up, in a request or in what Hermes writes into its log. They
say no more than that it is time to look: a picture with a million columns brings a ``MemoryError`` about with gigabytes to spare,
and several large requests at once can take it all and give it back. So once no other turn is at work, from its first request to
its end, as Hermes does its own work between two requests, it is tried whether what a message needs is to be had. Only where it is not, this process ends itself. Its broker knows the exit
(``dsp/broker/second_hermes.py``), says to whoever waits that the answer was interrupted, and starts the next one."""

from __future__ import annotations

import _thread
import base64
import contextlib
import errno
import gc
import logging
import math
import os
import re
import struct
import sys
import threading
import time
from typing import Any, Callable, Iterator, NamedTuple, Optional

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
                                    # one, and takes half a minute for a file full of them. So many of a PNG, too, but for its pixels
TEXT = 5 << 20                      # bytes for each packed text in a PNG, which Pillow unpacks: up to a mebibyte (its MAX_TEXT_CHUNK), and
                                    # four times that where one letter in it needs it
PIECE = 128                         # and for each piece of what a GIF says before its picture, however small that is. Measured: 90
FORMATS = ("PNG", "JPEG", "GIF", "WEBP")                # all that comes here (.attachments), and what Pillow is to take a file for
SHRINKS = "try_shrink_image_parts_in_messages"          # in Hermes: it is in there for as long as it makes pictures smaller
BLOCK = 64 << 20                    # as Pillow gets its memory. In pieces above 32 MiB the C library gives each back by itself
                                    # (glibc: DEFAULT_MMAP_THRESHOLD_MAX); with Pillow's 16 every picture left some of its behind
_MARKER = re.compile(rb"\xff[^\x00\x01\xd0-\xd8\xff]")          # in a JPEG, but for those that stand alone and those within a pass
_PART = re.compile(rb"(\xff+)([^\x00\xff])", re.DOTALL)         # how each part of one begins, before the first pass
_FRAMES = (0xc0, 0xc1, 0xc2, 0xc9, 0xca)                # what says its size: each kind that its decoder knows
_OTHERS = (0xc4, 0xcc, 0xda, 0xdb, 0xdd, *range(0xe0, 0xf0), 0xfe)          # and what else there is before that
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


def takes_of(message: int = MOST) -> int:
    """How many bytes a message of that length takes here: as text, and as it goes out. The broker goes by this as well."""
    return 2 * message


def left() -> float:
    """How many bytes more this process may have, infinite where it may have what it likes, or the system does not say."""
    try:
        import resource

        most = resource.getrlimit(resource.RLIMIT_AS)[0]
        with open("/proc/self/statm", encoding="ascii") as said:
            has = int(said.read().split()[0]) * resource.getpagesize()
        return math.inf if most == resource.RLIM_INFINITY else most - has
    except (ImportError, OSError, ValueError):
        return math.inf


def room_for(size: int, beside: int = 0) -> bool:
    """Whether there is what a message needs: a thread, and a request, as text and as it goes out. ``beside``: and so many bytes
    more. What is not there is not asked for, so that what this process had at the most (``VmPeak``) says what it needed. Nothing here
    waits: ``threading.Thread.start`` would, until the new thread says that it is there, and one that has no memory for that never does."""
    try:
        if beside + takes_of(size) > left():            # before there is another thread, which takes some for a moment
            return False
        _thread.start_new_thread(int, ())
        return bool((" " * size).encode()) or not size
    except (MemoryError, RuntimeError, OverflowError):
        return False


class Head(NamedTuple):
    """What the beginning of a picture says."""
    width: int
    height: int
    each: int                       # bytes for each pixel
    besides: int = 0                # and for what else is packed in it


def unpacks(picture: bytes) -> float:
    """How many bytes Hermes takes at the most to make this picture smaller: of its beginning, nothing is unpacked here, and Pillow
    is not asked, as some pictures keep that at their beginning for half a minute. ``picture``: as it stands in a request. Infinite for
    every one that is not understood to the last byte of that, whatever the reason; this is the one place that says so."""
    with contextlib.suppress(Exception):                # another Pillow, or none
        from PIL import Image

        Image.core.set_block_size(BLOCK)
        Image.init()
        known = [name for name in FORMATS if name in Image.OPEN]
        if Image.ID != known:                           # one that is spoiled as what it seems to be can be another kind, and large
            Image.ID[:] = known
    try:
        data, called = picture, picture[:15]
        if data[:5] == b"data:" or data[:4] not in (b"\x89PNG", b"GIF8", b"RIFF") and data[:3] != b"\xff\xd8\xff":
            data = base64.b64decode(data.partition(b",")[2] if data[:5] == b"data:" else data)
        head = _beginning(data)
        if head.width < 1 or head.height < 1:
            return math.inf
        if called == b"data:image/png;" and head.each != PNG:           # Hermes writes it as what it is called there
            head = head._replace(each=WITH_ALPHA)
        return _pixels(head) + head.besides + len(data) * WRITTEN
    except Exception:  # noqa: BLE001 -- it ends too early, there is something else than there should be, or no memory to look
        return math.inf


def _pixels(head: Head) -> int:
    """What they take. Of a thin picture those that Hermes makes of it, and it writes more of these than there were in the file."""
    larger = max(1.0, LEAST / min(head.width, head.height)) ** 2
    return int(head.width * head.height * larger) * (head.each if larger == 1 else head.each + WRITTEN)


def _expect(so: Any) -> None:
    if not so:
        raise ValueError("this is not understood")


def _beginning(data: bytes) -> Head:
    """Raises something where that is not there, or is not clear."""
    if data[:8] == b"\x89PNG\r\n\x1a\n":
        return _png(data)
    if data[:6] in (b"GIF87a", b"GIF89a"):
        return _gif(data)
    if data[:4] == b"RIFF" and data[8:12] == b"WEBP":
        return _webp(data)
    _expect(data[:3] == b"\xff\xd8\xff")
    return _jpeg(data)


def _png(data: bytes) -> Head:
    """To its end, as Pillow unpacks a text behind the pixels as well."""
    length, kind, width, height, _, colours = struct.unpack_from(">I4sIIBB", data, 8)
    _expect((length, kind) == (13, b"IHDR"))
    each = {0: PNG, 2: PNG, 3: PNG, 4: WITH_ALPHA, 6: WITH_ALPHA}[colours]
    at, parts, texts, pixels = 33, 0, 0, False
    while kind != b"IEND":
        length, kind = struct.unpack_from(">I4s", data, at)
        _expect(kind.isalpha() and kind != b"IHDR")
        of_them = kind in (b"IDAT", b"fdAT", b"fcTL")   # the last two: of a picture that moves
        pixels, parts, texts = pixels or of_them, parts + (not of_them), texts + (kind in (b"zTXt", b"iTXt", b"iCCP"))
        _expect(parts <= PARTS)
        at += 12 + length
    _expect(pixels)
    return Head(width, height, each, texts * TEXT)


def _gif(data: bytes) -> Head:
    """To its first picture: Hermes takes no other."""
    width, height, flags = struct.unpack_from("<HHB", data, 6)
    at, pieces = 13 + (3 << (flags & 7) + 1 if flags & 0x80 else 0), 0
    while data[at] == 0x21:                             # what is said before
        kind, at = data[at + 1], at + 2
        # Pillow looks into the first piece, and into the second where it says how often a picture repeats; but for a remark it takes
        # an empty one of these for a piece, not for the end, and goes on in what follows.
        _expect(data[at] and (data[at + 1:at + 12] != b"NETSCAPE2.0" or data[at + 1 + data[at]]) or kind == 0xfe)
        while data[at]:
            at, pieces = at + 1 + data[at], pieces + 1
        at += 1
    _expect(data[at] == 0x2c)
    left, top, wide, high = struct.unpack_from("<HHHH", data, at + 1)
    return Head(max(width, left + wide), max(height, top + high), OTHER, pieces * PIECE)


def _webp(data: bytes) -> Head:
    kind, (length,) = data[12:16], struct.unpack_from("<I", data, 16)
    if kind == b"VP8X":
        low, high, low_, high_ = struct.unpack_from("<HBHB", data, 24)
        _expect(length >= 10)
        return Head((high << 16 | low) + 1, (high_ << 16 | low_) + 1, WEBP)
    if kind == b"VP8L":
        mark, sizes = struct.unpack_from("<BI", data, 20)
        _expect(mark == 0x2f)
        return Head((sizes & 0x3fff) + 1, (sizes >> 14 & 0x3fff) + 1, WEBP)
    mark, width, height = struct.unpack_from("<3sHH", data, 23)
    _expect(kind == b"VP8 " and mark == b"\x9d\x01\x2a")
    return Head(width & 0x3fff, height & 0x3fff, WEBP)


def _jpeg(data: bytes) -> Head:
    """Part by part to its first pass, and the passes to its end: what follows that is another one, as phones put it there. Between
    two passes, too, nothing is skipped that is not understood: a sign that means nothing has no length to the decoder, which looks
    for the next one right behind it, and what seems to belong to such a sign can be passes without end."""
    at, parts, kind, sizes, in_passes, colours = 2, 0, 0, [], False, 0
    while kind != 0xda:
        begins = _PART.match(data, at)
        kind, at = begins[2][0], begins.end()
        length = int.from_bytes(data[at:at + 2], "big")
        parts += len(begins[1])                         # what only fills up between two of them takes its time as well
        _expect(length >= 2 and parts <= PARTS)
        if kind in _FRAMES:
            bits, height, width, colours = struct.unpack_from(">BHHB", data, at + 2)
            _expect(bits == 8 and colours in (1, 3, 4) and length == 8 + 3 * colours)
            in_passes = kind & 3 == 2
            sizes.append((width, height))
        else:
            _expect(kind in _OTHERS)
        first, at = data[at + 2], at + length
    ((width, height),) = sizes                          # it says so once
    in_passes = in_passes or first < colours            # one that has not all of them: all is kept for those that follow, if any do
    passes = 1
    while (found := _MARKER.search(data, at)) and data[found.end() - 1] != 0xd9:
        kind, at = data[found.end() - 1], found.end()
        length, passes = int.from_bytes(data[at:at + 2], "big"), passes + (kind == 0xda)
        _expect(kind in _OTHERS and length >= 2 and passes <= PASSES)
        at += length
    return Head(width, height, IN_PASSES if in_passes or passes > 1 else OTHER)


def _is_so(still: Callable[[], bool]) -> bool:
    try:
        return still()
    except MemoryError:                                 # not even that is to be had
        return False


def _makes_smaller(thread: int) -> bool:
    """Whether Hermes is making pictures smaller in this one."""
    at = sys._current_frames().get(thread)
    while at is not None and at.f_code.co_name != SHRINKS:
        at = at.f_back
    return at is not None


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
        self._unpacking: dict[Any, tuple[float, int]] = {}      # turns whose pictures Hermes is making smaller, what that takes, and
                                                        # the thread it does it in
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
            for other in [other for other in self._unpacking if not self._is_at_it(other)]:
                del self._unpacking[other]
            others = sum(size for size, _ in self._unpacking.values())
            if size < math.inf and room_for(self.largest, int(size + others)):
                self._unpacking[turn] = size, threading.get_ident()
                return True
            return None if others and size < math.inf else False

    def _is_at_it(self, turn: Any) -> bool:
        """Whether that one still needs its room: somebody waits for it, or it was stopped and Hermes is not done yet."""
        return _is_so(self._turns.get(turn, lambda: True)) or _makes_smaller(self._unpacking[turn][1])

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
