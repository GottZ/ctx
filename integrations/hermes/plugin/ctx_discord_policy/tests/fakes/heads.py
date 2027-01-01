"""Pictures whose beginning is not as it should be, and what Pillow makes of them, against what ``dsp.second.memory`` says of them.
Pillow is what unpacks a picture in the second Hermes, so it is right, whatever a format's description says."""

from __future__ import annotations

import collections
import contextlib
import io
import math
import random
import struct
import warnings
import zlib
from typing import Iterator, NamedTuple, Optional

from PIL import Image

from dsp.second import memory

SMALL = 200, 200                # each picture here
LARGE = 8128, 4096              # and what is hidden in one


@contextlib.contextmanager
def pillow() -> Iterator[None]:
    """With each kind it knows, and so again afterwards: the plugin tells it which there are, also in the tests that ran before."""
    Image.init()
    Image.ID[:] = Image.OPEN
    with warnings.catch_warnings():
        warnings.simplefilter("ignore")
        try:
            yield
        finally:
            Image.ID[:] = Image.OPEN


def chunk(kind: bytes, data: bytes) -> bytes:
    return struct.pack(">I", len(data)) + kind + data + struct.pack(">I", zlib.crc32(kind + data))


def header(wide: int, high: int, colours: int = 2) -> bytes:
    return chunk(b"IHDR", struct.pack(">IIBBBBB", wide, high, 8, colours, 0, 0, 0))


def made(mode: str, kind: str, *more: str, size: "tuple[int, int]" = SMALL, **how) -> bytes:
    """``more``: the colours of the pictures that follow, in one that moves."""
    first, *others = [Image.new(mode, size, *([colour] if colour else [])) for colour in ("", *more)]
    if others:
        how |= {"save_all": True, "append_images": others}
    first.save(out := io.BytesIO(), kind, **how)
    return out.getvalue()


def at_the_picture(gif: bytes, more: bytes) -> bytes:
    at = gif.index(b"\x2c")
    return gif[:at] + more + gif[at:]


def ordinary() -> dict[str, bytes]:
    """As programs write them."""
    from PIL.PngImagePlugin import PngInfo

    said = PngInfo()
    said.add_text("a", "b" * 99)
    said.add_text("c", "d" * 999, zip=True)
    said.add_itxt("XML:com.adobe.xmp", "<x/>" * 99)
    exif = b"Exif\0\0II*\0\x08\0\0\0\1\0\x12\1\3\0\1\0\0\0\6\0\0\0\0\0\0\0"
    profile = b"p" * 150_000                            # in three parts of a JPEG
    return {
        "png": made("RGB", "PNG"), "png, transparent": made("RGBA", "PNG"), "png, palette": made("P", "PNG", transparency=3),
        "png, grey": made("L", "PNG"), "png, grey and transparent": made("LA", "PNG"), "png, two colours": made("1", "PNG"),
        "png, 16 bits": made("I;16", "PNG"), "png with texts": made("RGB", "PNG", pnginfo=said, icc_profile=profile, exif=exif, dpi=(72, 72)),
        "png that moves": made("RGB", "PNG", "red", "blue"),
        "gif": made("P", "GIF"), "gif, grey": made("L", "GIF"), "gif, transparent": made("P", "GIF", transparency=0),
        "gif with a remark": made("P", "GIF", comment=b"x" * 999), "gif that moves": made("RGB", "GIF", "red", "blue", loop=0, duration=50),
        "gif with a remark that says nothing": at_the_picture(made("P", "GIF"), b"\x21\xfe\0"),
        "gif of old": b"GIF87a" + made("P", "GIF")[6:],
        "jpeg": made("RGB", "JPEG"), "jpeg, in passes": made("RGB", "JPEG", progressive=True), "jpeg, grey": made("L", "JPEG"),
        "jpeg, four colours": made("CMYK", "JPEG"), "jpeg of a phone": made("RGB", "JPEG", exif=exif, icc_profile=profile, comment=b"x", dpi=(72, 72)),
        "jpeg, small tables": made("RGB", "JPEG", optimize=True, subsampling=0, restart_marker_rows=1),
        "jpeg of two": made("RGB", "MPO", "red"),
        "webp": made("RGB", "WEBP"), "webp, exact": made("RGB", "WEBP", lossless=True), "webp, transparent": made("RGBA", "WEBP"),
        "webp with more": made("RGB", "WEBP", exif=exif, icc_profile=profile), "webp that moves": made("RGB", "WEBP", "red", "blue"),
        "webp, exact and transparent": made("RGBA", "WEBP", lossless=True), "webp, transparent, with more": made("RGBA", "WEBP", exif=exif),
        "webp, exact, with more": made("RGB", "WEBP", lossless=True, exif=exif),
        "webp that moves, transparent": made("RGBA", "WEBP", "red", "blue"),
        "gif that moves, transparent": made("RGBA", "GIF", "red", "blue", loop=0, duration=50, disposal=2)}


def hidden() -> dict[str, bytes]:
    """One of :data:`LARGE`, in a file that seems to hold a small one, or none: each of these Pillow opened as the large one."""
    gif = made("P", "GIF", size=LARGE)
    screen, picture = b"GIF89a" + struct.pack("<HHBBB", 10, 10, 0x80, 0, 0) + b"\0" * 6, gif[gif.index(b"\x2c"):]
    jpeg, png = made("RGB", "JPEG", size=LARGE), made("RGB", "PNG", size=LARGE)
    frame = jpeg.index(b"\xff\xc0")
    small = bytearray(jpeg[frame:frame + 19])
    small[5:9] = struct.pack(">HH", 10, 10)
    # What Pillow has no sign to tell by, and tries last, on what nothing else knows.
    spider = [0.0] * 27
    spider[1], spider[4], spider[11], spider[12], spider[21], spider[22] = LARGE[1], 1, LARGE[0], 1, 108, 108
    floats, others = struct.pack("<27f", *spider), struct.pack(">27f", *spider)
    words = b"Image size (x*y): %d*%d\nFile size (no of images): 1\n\x1a" % LARGE
    return {
        "gif, a byte before the picture": screen + b"\0" + picture,
        "gif, a byte behind what is said": screen + b"\x21\xfe\x01a\0" + b"\x07" + picture,
        "gif, nothing said": screen + b"\x21\x01\0" + b"\x2c" + bytes(44) + b"\0" + picture,
        "gif, nothing said of how often": screen + b"\x21\xff\x0bNETSCAPE2.0\0" + b"\x2c" + bytes(44) + b"\0" + picture,
        "jpeg, an end before the picture": jpeg[:2] + b"\xff\xd9" + jpeg[2:],
        "jpeg, a small one that ends before it": jpeg[:2] + bytes(small) + b"\xff\xd9" + jpeg[2:],
        "jpeg, a part without a length": jpeg[:2] + b"\xff\xc8" + jpeg[2:],
        "jpeg, bytes between its parts": jpeg[:frame] + b"\0\1\2" + jpeg[frame:],
        "jpeg, its size twice": jpeg[:frame] + bytes(small) + jpeg[frame:],
        "jpeg, its size where no decoder looks": jpeg[:frame] + bytes(small) + b"\xff\xde" + jpeg[frame + 2:],
        "png, its size twice": png[:8] + header(5, 5) + png[8:],
        "jpeg that is none": b"\xff\xd8\xff\x4b" + floats[4:],
        "webp that is none": b"RIFF" + others[4:8] + b"WEBP" + others[12:],
        "webp that is a text": b"RIFF: 00WEBP\n" + words,
        "gif that is a text": b"GIF89a, 1234:\n" + words}


def passes(jpeg: bytes) -> "list[int]":
    """How many colours each pass of a JPEG has that its decoder goes through, as libjpeg finds one part after the other
    (``jdmarker.c:next_marker``, ``jpeg_resync_to_restart``): a sign that means nothing to it has no length to it either."""
    at, found = 2, []
    while (at := jpeg.find(b"\xff", at) + 1) and at < len(jpeg):
        kind = jpeg[at]
        if kind == 0xd9:
            break
        if kind == 0xff or kind < 0xc0 or 0xd0 <= kind <= 0xd8:
            at += kind != 0xff
            continue
        if kind == 0xda:
            found.append(jpeg[at + 3])
        at += 1 + int.from_bytes(jpeg[at + 1:at + 3], "big")
    return found


def of_passes(number: int, behind: int = 0, size: "tuple[int, int]" = SMALL, kind: str = "RGB") -> bytes:
    """A JPEG that is written in so many passes. ``behind``: and so many more, in what would belong to a sign that means nothing if that had
    a length; its decoder looks for the next sign right behind it, and goes through the whole picture for each of these."""
    jpeg = made(kind, "JPEG", progressive=True, size=size)
    at = jpeg.index(b"\xff\xda")
    one = b"\xff\xda\0\x08\1" + jpeg[at + 5:at + 6] + b"\0\0\0\0" + b"\0"
    inside = (one + b"\xff\x02") * behind
    out = b"".join(b"\xff\x02" + struct.pack(">H", 2 + len(part)) + part for part in (
        inside[at_:at_ + len(one + b"__") * 5000] for at_ in range(0, len(inside), len(one + b"__") * 5000)))
    return jpeg[:at] + b"\xff\xdd\0\4\0\1" + one * number + out + b"\xff\xd9"


class Seen(NamedTuple):
    opened: "collections.Counter[str]"          # how many Pillow took for a picture, by kind
    measured: "collections.Counter[str]"        # and of how many of them the plugin says how large they are
    short: list                                 # and those it says less of than there is: the kind, that size, what it said, the file
    light: list                                 # and the same of what each pixel takes
    bare: list                                  # and those of which it does not say that something in them is transparent, and it is
    ground: "collections.Counter[str]"          # of how many it says so, and it is not


def transparent(data: bytes) -> bool:
    """What Hermes asks Pillow of a picture that is to be a JPEG, of the two kinds the plugin tells apart by that."""
    with Image.open(io.BytesIO(data)) as picture:
        return picture.format in ("GIF", "WEBP") and picture.has_transparency_data


def opened(data: bytes) -> "Optional[tuple[str, tuple[int, int], int]]":
    """What Pillow says it is, and how large, before it unpacks it, and what each pixel takes of what can be told by then. None: it takes
    it for no picture, and unpacks nothing."""
    try:
        with Image.open(io.BytesIO(data)) as picture:
            kind = str(picture.format).replace("MPO", "JPEG")
            each = {"PNG": memory.WITH_ALPHA if "A" in picture.mode else memory.PNG, "WEBP": memory.WEBP}.get(kind, memory.OTHER)
            if kind == "JPEG" and (picture.info.get("progression") or len(found := passes(data)) != 1 or found[0] < picture.layers):
                each = memory.IN_PASSES         # all of it is kept until the last one of them
            return str(picture.format), picture.size, each
    except Exception:  # noqa: BLE001 -- whatever it is, this one does no harm
        return None


def says(data: bytes) -> "tuple[float, tuple[float, float], float]":
    """What the plugin says of it: how much it takes, how large it is, and what each pixel takes."""
    said = memory.unpacks(data)
    try:
        return (said, (math.inf, math.inf), math.inf) if said == math.inf else (said, (head := memory._beginning(data))[:2], head.each)
    except Exception:  # noqa: BLE001 -- so it says how much, and of what it does not know
        return said, (0, 0), 0


JUNK = (b"\0", b"\x21", b"\x21\x01\0", b"\x21\xfe\0", b"\x21\xff\x0bNETSCAPE2.0\0", b"\x2c", b"\x3b", b"\xff", b"\xff\xd9", b"\xff\xd8", b"\xff\x01", b"\xff\xd0",
        b"\xff\xc8", b"\xff\xde", b"\xff\xe0\0\0", b"IHDR", b"\0\0\0\0tEXt", header(900, 900),
        b"\xff\xc0\0\x0b\x08\3\x84\3\x84\1\1\x11\0", b"\x2c\0\0\0\0\x84\3\x84\3\0\2\0")         # a size of 900 by 900 each


def mended(data: bytes) -> bytes:
    """A PNG with the right sum behind each of its parts again: Pillow does not get past a wrong one."""
    out, at = bytearray(data), 8
    while at + 12 <= len(data):
        ends = at + 8 + int.from_bytes(data[at:at + 4], "big")
        out[ends:ends + 4] = struct.pack(">I", zlib.crc32(data[at + 4:ends]))
        at = ends + 4
    return bytes(out[:len(data)])


def spoiled(number: int, seed: int) -> Iterator[bytes]:
    """Ordinary pictures, each with one to three changes at its beginning: a byte that is another one, some that are not there, and
    some more. Half of what is changed is where something begins that Pillow looks for."""
    chance, files = random.Random(seed), []
    for data in ordinary().values():
        ends = next((at for at in (data.find(b"\xff\xda"), data.find(b"IDAT")) if at > 0), 60)
        ends = min(60 if data[:4] in (b"GIF8", b"RIFF") else min(ends + 20, 900), len(data))
        begins = [at for at in range(6, ends) if data[at:at + 1] in (b"\xff", b"\x21", b"\x2c") or data[at + 4:at + 8].isalpha()]
        files.append((data, begins, ends))
    for _ in range(number):
        data, begins, ends = chance.choice(files)
        data = bytearray(data)
        for _ in range(chance.choice((1, 1, 2, 3))):
            at = chance.choice(begins) if begins and chance.random() < 0.5 else chance.randrange(6, ends)
            at, how = min(at, len(data) - 1), chance.random()
            if how < 0.3:
                data[at] = chance.choice((0, 1, 2, 0x21, 0x2c, 0x3b, 0xff, 0xd9, 0xc0, 0xda, chance.randrange(256)))
            elif how < 0.7:
                data[at:at] = chance.choice(JUNK) if chance.random() < 0.8 else chance.randbytes(chance.randrange(1, 5))
            elif how < 0.85:
                del data[at:at + chance.randrange(1, 4)]
            else:
                again = chance.randrange(6, ends)
                data[at:at] = data[again:again + chance.randrange(1, 30)]
        yield mended(bytes(data)) if data[:4] == b"\x89PNG" and chance.random() < 0.8 else bytes(data)


def spoiled_passes(number: int, seed: int = 1) -> Iterator[bytes]:
    """JPEGs with something else between their passes or within them: a part, a pass, or a sign, whether that has a length or not."""
    chance = random.Random(seed)
    plain = [of_passes(2), made("RGB", "JPEG", progressive=True), made("RGB", "JPEG", restart_marker_rows=1), made("RGB", "JPEG")]
    one = of_passes(1)[-13:-2]
    for _ in range(number):
        data = bytearray(chance.choice(plain))
        for _ in range(chance.randrange(1, 5)):
            begins = data.index(b"\xff\xda") + 10
            ends = [at for at in range(begins, len(data)) if data[at] == 0xff] if chance.random() < 0.7 else [chance.randrange(begins, len(data))]
            sign = bytes((0xff, chance.choice((2, 0xbf, 0xc8, 0xd0, 0xd8, 0xdc, 0xde, 0xdf, 0xf0, 0xfd, 0xfe, 0xe5, chance.randrange(256)))))
            inside = one * chance.randrange(12) + bytes(chance.randrange(9))
            data[(at := chance.choice(ends)):at] = chance.choice((sign, one, sign + struct.pack(">H", 2 + len(inside)) + inside))
        yield bytes(data)


def compare(number: int, seed: int = 1) -> Seen:
    seen = Seen(collections.Counter(), collections.Counter(), [], [], [], collections.Counter())
    with pillow():
        for data in spoiled(number, seed):
            said, (wide, high), each = says(data)       # first, as in the second Hermes
            there = opened(data)
            if there is None:
                continue
            seen.opened[there[0]] += 1
            seen.measured[there[0]] += said != math.inf
            if wide < there[1][0] or high < there[1][1]:
                seen.short.append((*there, said, data[:60].hex()))
            if each < there[2]:
                seen.light.append((*there, each, data[:60].hex()))
            if said != math.inf and (is_so := transparent(data)) != (memory._beginning(data).more in (memory.WEBP_CLEAR, memory.GIF_CLEAR)):
                if is_so:
                    seen.bare.append((*there, said, data[:60].hex()))
                else:
                    seen.ground[there[0]] += 1
    return seen
