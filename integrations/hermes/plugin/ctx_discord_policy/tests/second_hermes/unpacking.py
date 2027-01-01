"""What Hermes takes to make a picture smaller, as a process of its own: ``python unpacking.py <kind>`` prints as JSON what the plugin
says of it before (``said``), and by how much this process then grew at the most (``took``), in bytes. The pictures are small
files, and what is in them comes out large again when it is written anew: the worst there is (``KINDS``)."""

from __future__ import annotations

import base64
import io
import json
import os
import re
import struct
import sys
import time
import zlib
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path[:0] = [os.environ["HERMES_SRC"], str(HERE.parents[1])]
WIDE, HIGH = 8128, 4096         # above what the provider is said to take, so that Hermes begins
KINDS = {"png, transparent": ("RGBA", "PNG", {"anew": 1}), "png": ("RGB", "PNG", {"anew": 1}), "gif": ("P", "GIF", {}),
         "jpeg": ("RGB", "JPEG", {"quality": 10}), "jpeg, four colours": ("CMYK", "JPEG", {"quality": 1}),
         "jpeg, in passes": ("CMYK", "JPEG", {"quality": 1, "progressive": True, "subsampling": 0}),
         "webp": ("RGB", "WEBP", {"quality": 1, "method": 0}), "webp, transparent": ("RGBA", "WEBP", {"lossless": True, "quality": 0})}


KINDS.update({"thin": ("RGBA", "PNG", {"thin": 8}), "half as thin": ("RGB", "PNG", {"thin": 40}),
              # What is large in these is not the picture: one behind it, what is packed beside it, what is said before it.
              "gif, a larger one behind it": ("P", "GIF", {"behind": (16_000, 10_000)}), "png, packed texts": ("RGB", "PNG", {"texts": 60}),
              "gif, very many words": ("P", "GIF", {"words": 1_500_000}),
              "jpeg, called a png": ("RGB", "JPEG", {"quality": 8, "all": True}),
              # A plain shape in front of what is transparent: next to nothing in a file, and all that is large is what is made of it. With the
              # few pixels, what is needed once however small a picture is counts as well.
              "gif, transparent": ("P", "GIF", {"plain": (WIDE, HIGH), "transparency": 0, "disposal": 2}),
              "gif, transparent, few pixels": ("P", "GIF", {"plain": (8100, 100), "transparency": 0, "disposal": 2}),
              "webp, transparent, a plain shape": ("RGBA", "WEBP", {"plain": (WIDE, HIGH), "lossless": True}),
              "webp, transparent, few pixels": ("RGBA", "WEBP", {"plain": (8100, 100), "lossless": True}),
              # Nothing but edges, so that the JPEG of it is as large as it gets, and at this height what holds that grows once more.
              "webp, exact, all edges": ("RGB", "WEBP", {"high": 2000, "edges": True, "lossless": True, "quality": 0})})


def picture(mode: str, kind: str, how: dict, side: int = 64) -> bytes:
    """Noise that comes again and again."""
    from PIL import Image

    if how.pop("anew", 0):                              # every row is the one above and a bit: small in a file that says it so
        high, each, rows = HIGH, len(mode), zlib.compressobj(9)
        wide = min(WIDE, 32_500 // each)                # a row further back than that it cannot refer to
        row = b"\2" + bytes(65 + n % 127 for n in os.urandom(wide * each))
        out = b"".join([*(rows.compress(row * 64) for _ in range(high // 64)), rows.flush()])
        return b"\x89PNG\r\n\x1a\n" + b"".join(
            struct.pack(">I", len(data)) + name + data + struct.pack(">I", zlib.crc32(name + data)) for name, data in (
                (b"IHDR", struct.pack(">IIBBBBB", wide, high, 8, {3: 2, 4: 6}[each], 0, 0, 0)), (b"IDAT", out), (b"IEND", b"")))
    if how.pop("all", False):                           # noise that never comes again: a PNG of it is no smaller
        Image.frombytes(mode, (WIDE, HIGH), os.urandom(WIDE * HIGH * len(mode))).save(out := io.BytesIO(), kind, **how)
        return out.getvalue()
    if behind := how.pop("behind", None):
        Image.new(mode, behind).save(out := io.BytesIO(), kind)
        first = picture(mode, kind, {})
        return first[:-1] + out.getvalue()[out.getvalue().index(b"\x2c"):]
    if plain := how.pop("plain", None):
        whole = Image.new(mode, plain)
        if mode == "P":
            whole.putpalette(bytes(range(256)) * 3)
        whole.paste(7 if mode == "P" else (200, 30, 30, 255), (100, 10, plain[0] // 2, plain[1] - 10))
        whole.save(out := io.BytesIO(), kind, **how)
        return out.getvalue()
    if texts := how.pop("texts", 0):                    # each a mebibyte of letters, and one that makes them take four times that
        Image.new(mode, (WIDE, 128)).save(out := io.BytesIO(), kind)
        text = zlib.compress("\U0001f600".encode() + b"a" * ((1 << 20) - 9), 9)
        parts = [b"iTXt" + b"k%d" % n + b"\0\1\0\0\0" + text for n in range(texts)]
        return out.getvalue()[:33] + b"".join(struct.pack(">I", len(part) - 4) + part + struct.pack(">I", zlib.crc32(part))
                                              for part in parts) + out.getvalue()[33:]
    if words := how.pop("words", 0):
        Image.new(mode, (WIDE, 128)).save(out := io.BytesIO(), kind)
        begins = out.getvalue().index(b"\x2c")
        return out.getvalue()[:begins] + b"\x21\xfe" + b"\2ab" * words + b"\0" + out.getvalue()[begins:]
    if thin := how.pop("thin", 0):
        Image.frombytes(mode, (thin, HIGH * 4), os.urandom(thin * HIGH * 16)).save(out := io.BytesIO(), kind)
        return out.getvalue()
    noise, high = os.urandom(side * side * len(Image.new(mode, (1, 1)).tobytes())), how.pop("high", HIGH)
    tile = Image.frombytes(mode, (side, side), bytes(255 * (value & 1) for value in noise) if how.pop("edges", False) else noise)
    whole, out = Image.new(mode, (WIDE, high)), io.BytesIO()
    if mode == "P":
        whole.putpalette(os.urandom(768))
    for x in range(0, WIDE, side):
        whole.paste(tile, (x, 0))
    row = whole.crop((0, 0, WIDE, side))
    for y in range(side, high, side):
        whole.paste(row, (0, y))
    whole.save(out, kind, **how)
    return out.getvalue()


def size(what: str) -> int:
    return int(re.search(what + r":\s+(\d+) kB", Path("/proc/self/status").read_text())[1]) << 10


if __name__ == "__main__":
    from dsp.second import memory, smaller

    if len(sys.argv) > 2:                               # made in another process: this one is to grow by what Hermes does alone
        Path(sys.argv[2]).write_bytes(picture(*KINDS[sys.argv[1]]))
        raise SystemExit
    data = sys.stdin.buffer.read()
    called = "png" if "called a png" in sys.argv[1] else KINDS[sys.argv[1]][1].lower()
    url = "data:image/%s;base64,%s" % (called, base64.b64encode(data).decode())
    messages, shrink = [{"role": "user", "content": [{"type": "image_url", "image_url": {"url": url}}]}], getattr(smaller._of_hermes(), smaller.METHOD)
    part = messages[0]["content"][0]
    smaller._prepared({"part": part, "how": {}})        # what the plugin's process has loaded before it gets its limit: no part of what a picture takes
    from PIL import Image

    said, before = memory.unpacks(url.encode()), size("VmSize")
    assert Image.core.get_block_size() == memory.BLOCK and memory._beginning(data)[:2] == Image.open(io.BytesIO(data)).size
    began = time.monotonic()
    done, here = shrink(messages, max_dimension=8000), time.monotonic() - began
    took, began = size("VmPeak") - before, time.monotonic()
    os.environ["PYTHONPATH"] = os.environ["HERMES_SRC"]
    apart = smaller.Apart(memory.Memory(), memory.unpacks).smaller(part, url.encode(), {"max_dimension": 8000}, lambda: False, 300)
    assert apart.made is None or (apart.made == messages[0]["content"][0]) is done        # the very same as Hermes makes
    print(json.dumps({"said": said, "took": took, "done": done, "file": len(data), "apart": [apart.made is not None, apart.failed],
                      "fails": max(Image.open(io.BytesIO(data)).size) > 8000 and not done, "seconds": [round(here, 2), round(time.monotonic() - began, 2)]}))
