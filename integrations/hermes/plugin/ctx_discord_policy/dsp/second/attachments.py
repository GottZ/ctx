"""What is attached to a message, on its way to the second Hermes.

Hermes' Discord adapter has fetched it into the cache of the bot's profile before anybody asks the plugin. The front takes it
off the message, as Hermes would have a model look at it in the gateway, and says in the message's mark what it was
(:func:`noted`): for a picture which file of which cache, and by what the system tells that file from every other. The relay
opens exactly that file, once, to read (:func:`taken`), and hands the pictures over inside of the request, as Hermes itself
hands pictures to a model (:func:`content`). The second Hermes gets no path of the cache, and nothing of it is opened to it.

What reaches the model is what would in the gateway: pictures, and the text of a text file, which Hermes has quoted in the
message by then. Of anything else it is told that it is there.

A picture is a thousand times as large as an answer, and Hermes keeps it. So pictures get no more than half of what the second
Hermes' folder may hold (:class:`Space`): with more in it than it may, nobody of the profile would get an answer. What becomes of
one that the model does not take is said in :mod:`.pictures`."""

from __future__ import annotations

import base64
import json
import logging
import os
import re
import stat
from dataclasses import dataclass, replace
from pathlib import Path
from typing import Any, Iterable, Mapping, Optional

from ..discord_side.hydrate import defuse
from ..prompts.render import sanitize_value

logger = logging.getLogger("ctx_discord_policy")

# Where Hermes keeps the pictures it fetched, below a profile's home (``gateway/platforms/base.py:IMAGE_CACHE_DIR``: the
# second name in homes that had it before there was the first).
CACHES = ("cache/images", "image_cache")
# Two limits of Hermes' own for one request to its API server, the same on every Hermes this runs with: what is over one of
# them makes it refuse the whole message (``gateway/platforms/api_server.py:MAX_REQUEST_BYTES``,
# ``gateway/session_api_media.py:_IMAGE_LIMIT``; the suite with a real Hermes compares both).
REQUEST_BYTES = 10_000_000
PICTURES = 10
# How a picture begins that Hermes takes there (``gateway/session_ingress_media.py:sniff_image_mime``). Its name and what
# Discord says of it count for nothing.
_BEGINS = (("image/png", re.compile(rb"\x89PNG\r\n\x1a\n")), ("image/jpeg", re.compile(rb"\xff\xd8\xff")),
           ("image/gif", re.compile(rb"GIF8[79]a")), ("image/webp", re.compile(rb"RIFF....WEBP", re.DOTALL)))
KEPT = 3                            # times its size a picture takes of the second Hermes' folder while its turn runs. Measured:
                                    # two to three, and once (Hermes 0.23, 1.0) or twice (since 1.1) from then on
_CACHED_AS = re.compile(r"\Adoc_[0-9a-f]{12}_")        # Hermes puts it before a document's name

GONE = "The sender attached a picture that is not there any more"
TOO_MUCH = "The sender attached a picture that is too large to be passed on, or one too many"
NO_PICTURE = "The sender attached a picture in a format that cannot be looked at here (PNG, JPEG, GIF and WebP can)"
NO_ROOM = "The sender attached a picture, and there is no room for any at the moment"
OTHER = "The sender attached a file that cannot be read here"


@dataclass(frozen=True)
class File:
    """One attachment, as the mark carries it."""
    name: str                       # what the sender called it, where Hermes has kept that
    kind: str                       # its type, as Discord says
    quoted: bool = False            # its text stands in the message
    home: str = ""                  # whose cache a picture is in: "bot" or "front"; "" where it is in none
    place: str = ""                 # which of CACHES
    file: str = ""                  # its name there
    itself: str = ""                # what tells the file from every other

    def said(self) -> list[Any]:
        return [self.name, self.kind, self.quoted, self.home, self.place, self.file, self.itself]

    @classmethod
    def heard(cls, said: Any) -> "File":
        name, kind, quoted, *where = said
        return cls(str(name), str(kind), quoted is True, *map(str, where))

    @property
    def picture(self) -> bool:
        return self.kind.lower().startswith("image/")

    def note(self, what: str) -> str:
        """One line that says so to the model, in brackets, as the plugin and Hermes say such things."""
        # After an "@" nothing that Hermes would take for a reference: it reads the text once more in the second Hermes.
        name, kind = (defuse(sanitize_value(text, limit=100)).replace("@", "@\u200b") for text in (self.name, self.kind))
        about = f"{name} ({kind})" if name and kind else name or kind
        return f"[{what}{': ' + about if about else ''}.]"


def _itself(info: os.stat_result) -> str:
    return f"{info.st_dev}:{info.st_ino}:{info.st_size}:{info.st_mtime_ns}"


def _plain(name: str) -> bool:
    """The name of a file in a folder, and nothing that leads anywhere else."""
    return bool(name) and name not in (".", "..") and not set(name) & {"/", "\\", "\0", ":"}


# ── in the front ─────────────────────────────────────────────────────────────────────────────────────

def noted(event: Any, homes: Mapping[str, Path]) -> list[File]:
    """What is attached to ``event``. ``homes``: the profiles in whose caches Hermes may have put it."""
    def of(name: str, number: int) -> Any:
        listed = getattr(event, name, None)
        return listed[number] if isinstance(listed, (list, tuple)) and number < len(listed) else None

    out = []
    for number, url in enumerate(getattr(event, "media_urls", None) or ()):
        path, kind = str(url or ""), str(of("media_types", number) or "")
        file = re.split(r"[/\\]", path)[-1]
        name = str(of("media_filenames", number) or "") or (_CACHED_AS.sub("", file) if _CACHED_AS.match(file) else "")
        found = File(name, kind, of("media_text_inlined", number) is True)
        out.append(_in_a_cache(found, path, homes) if found.picture else found)
    return out


def _in_a_cache(found: File, path: str, homes: Mapping[str, Path]) -> File:
    folder, file = os.path.split(path)
    if not os.path.isabs(path) or not _plain(file):             # an address in the net, where Hermes could not fetch it
        return found
    for home, top in homes.items():
        for place in CACHES:
            if os.path.realpath(folder) == os.path.realpath(top / place):
                try:
                    info = os.lstat(path)
                except OSError:
                    return found
                return File(found.name, found.kind, found.quoted, home, place, file, _itself(info))
    return found


# ── in the relay ─────────────────────────────────────────────────────────────────────────────────────

@dataclass(frozen=True)
class Taken:
    file: File
    data: bytes = b""               # a picture
    kind: str = ""                  # and which one it is
    why: str = ""                   # or what the model is told instead

    @property
    def note(self) -> str:
        return self.file.note(self.why) if self.why else ""


@dataclass(frozen=True)
class Space:
    """What the second Hermes' folder may hold, and what it has, in bytes."""
    most: int
    has: int

    @property
    def room(self) -> int:
        """How many bytes of new pictures there is room for: until it is half as full as it may get, the other half is the
        conversations'."""
        return max(0, self.most // 2 - self.has) // KEPT

    @property
    def spare(self) -> int:
        """And how many of those that are in conversations already may be on their way to the model at a time: Hermes 0.23 and
        1.0 write a request that fails for good into that folder as it is."""
        return max(0, self.most - self.has)


def space(run: Path) -> Optional[Space]:
    """Of the second Hermes' folder ``run``. None before its first start, when nobody has said yet how much it may hold."""
    from ..broker.keeper import weigh

    try:
        most, files = json.loads(run.with_name(run.name + ".limit.json").read_text(encoding="utf-8"))
        return Space(int(most), weigh([str(run)], int(most), files)[0])
    except FileNotFoundError:
        return None
    except (OSError, ValueError, TypeError, OverflowError):
        logger.warning("ctx_discord_policy: how full %s is cannot be said; pictures are left out", run, exc_info=True)
        return Space(0, 0)


def carried(files: Iterable[File]) -> int:
    """What a turn's pictures take of a request at most, before one of them is opened."""
    return min(REQUEST_BYTES, sum(_as_text(_size(file) or 0) for file in files if file.picture and not file.quoted))


def taken(files: Iterable[File], homes: Mapping[str, Path], room: Optional[int] = None) -> list[Taken]:
    """The pictures among ``files``, read, as far as there is ``room`` (None: enough); of the others what there is to say.
    Never raises."""
    out, pictures, left = [], 0, REQUEST_BYTES
    for file in files:
        size = _size(file) or 0
        if file.quoted:
            out.append(Taken(file))
        elif not file.picture:
            out.append(Taken(file, why=OTHER))
        elif pictures == PICTURES or _as_text(size) > left:
            out.append(Taken(file, why=TOO_MUCH))
        elif room is not None and size > room:
            out.append(Taken(file, why=NO_ROOM))
        else:
            data = _read(file, homes)
            kind = next((kind for kind, begins in _BEGINS if data and begins.match(data)), "")
            if kind:
                pictures, left, room = pictures + 1, left - _as_text(size), None if room is None else room - size
            out.append(Taken(file, data or b"", kind) if kind else Taken(file, why=GONE if data is None else NO_PICTURE))
    return out


def _as_text(size: int) -> int:
    """How long so many bytes are inside of a request."""
    return (size + 2) // 3 * 4


def _size(file: File) -> Optional[int]:
    try:
        return int(file.itself.split(":")[2])
    except (IndexError, ValueError):
        return None


def _read(file: File, homes: Mapping[str, Path]) -> Optional[bytes]:
    """The picture, or None where the very file the front saw is not in that cache any more. No name leads out of the cache,
    no link is followed, and nothing that would keep its reader waiting is read."""
    size = _size(file)
    if file.home not in homes or file.place not in CACHES or not _plain(file.file) or size is None:
        return None
    folder = os.path.realpath(homes[file.home] / file.place)    # the operator may have put the cache elsewhere
    flags = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_NONBLOCK", 0) | getattr(os, "O_CLOEXEC", 0) | \
        getattr(os, "O_BINARY", 0)
    try:
        path = os.path.join(folder, file.file)
        if not stat.S_ISREG(os.lstat(path).st_mode):            # Windows has no O_NOFOLLOW
            return None
        with os.fdopen(os.open(path, flags), "rb") as opened:
            info = os.fstat(opened.fileno())
            if not stat.S_ISREG(info.st_mode) or _itself(info) != file.itself:
                return None
            data = opened.read(size + 1)
            return data if len(data) == size else None
    except (OSError, ValueError):
        return None


def text_of(text: str, attached: Iterable[Taken]) -> str:
    """The message with a line for each attachment the model does not see."""
    return "\n".join([text, *([""] if text else []), *notes]) if (notes := [t.note for t in attached if t.note]) else text


def longest(text: str, attached: Iterable[Taken]) -> str:
    """:func:`text_of`, were every picture left out in the end: all there is to check of what the model may be told."""
    return text_of(text, [replace(t, why=t.why or TOO_MUCH) if t.data else t for t in attached])


def content(text: str, attached: list[Taken], beside: Mapping[str, Any]) -> Any:
    """What the broker hands to Hermes' ``/v1/runs`` as ``input``: the text, or one message of text and pictures.
    ``beside``: what else the request holds. A picture for which it has no room is left out, and the model is told."""
    if not any(t.data for t in attached):
        return text_of(text, attached)
    left = REQUEST_BYTES - len(json.dumps({**beside, "input": [_message([_words(longest(text, attached))])]}))
    parts, said = [], []
    for picture in attached:
        if not picture.data:
            said.append(picture)
            continue
        part = {"type": "image_url", "image_url": {
            "url": f"data:{picture.kind};base64,{base64.b64encode(picture.data).decode()}"}}
        size = len(json.dumps(part)) + 2                                # and what stands between two
        if size > left:
            said.append(Taken(picture.file, why=TOO_MUCH))
        else:
            left -= size
            parts.append(part)
    known = text_of(text, said)
    return [_message([_words(known), *parts])] if parts else known


def pictures_in(said: Any) -> int:
    """How many :func:`content` has put into it."""
    return sum(part["type"] == "image_url" for message in said for part in message["content"]) if isinstance(said, list) else 0


def _words(text: str) -> dict[str, str]:
    return {"type": "text", "text": text}


def _message(parts: list[dict[str, Any]]) -> dict[str, Any]:
    return {"role": "user", "content": parts}
