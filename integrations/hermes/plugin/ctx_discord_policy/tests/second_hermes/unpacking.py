"""What Hermes takes to make a picture smaller, as a process of its own: ``python unpacking.py <kind>`` prints as JSON what the plugin
says of it before (``said``), and by how much this process then grew at the most (``took``), in bytes. The pictures are small
files, and what is in them comes out large again when it is written anew: the worst there is (``KINDS``)."""

from __future__ import annotations

import base64
import importlib
import io
import json
import os
import re
import sys
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path[:0] = [os.environ["HERMES_SRC"], str(HERE.parents[1])]
WIDE, HIGH = 8128, 4096         # above what the provider is said to take, so that Hermes begins
KINDS = {"png, transparent": ("RGBA", "PNG", {}), "png": ("RGB", "PNG", {}), "gif": ("P", "GIF", {}),
         "jpeg": ("RGB", "JPEG", {"quality": 10}), "jpeg, four colours": ("CMYK", "JPEG", {"quality": 1}),
         "jpeg, in passes": ("CMYK", "JPEG", {"quality": 1, "progressive": True, "subsampling": 0}),
         "webp": ("RGB", "WEBP", {"quality": 1, "method": 0}), "webp, transparent": ("RGBA", "WEBP", {"lossless": True, "quality": 0})}


KINDS.update({"thin": ("RGBA", "PNG", {"thin": 8}), "half as thin": ("RGB", "PNG", {"thin": 40})})


def picture(mode: str, kind: str, how: dict, side: int = 64) -> bytes:
    """Noise that comes again and again."""
    from PIL import Image

    if thin := how.pop("thin", 0):
        Image.frombytes(mode, (thin, HIGH * 4), os.urandom(thin * HIGH * 16)).save(out := io.BytesIO(), kind)
        return out.getvalue()
    tile = Image.frombytes(mode, (side, side), os.urandom(side * side * len(Image.new(mode, (1, 1)).tobytes())))
    whole, out = Image.new(mode, (WIDE, HIGH)), io.BytesIO()
    if mode == "P":
        whole.putpalette(os.urandom(768))
    for x in range(0, WIDE, side):
        whole.paste(tile, (x, 0))
    row = whole.crop((0, 0, WIDE, side))
    for y in range(side, HIGH, side):
        whole.paste(row, (0, y))
    whole.save(out, kind, **how)
    return out.getvalue()


def size(what: str) -> int:
    return int(re.search(what + r":\s+(\d+) kB", Path("/proc/self/status").read_text())[1]) << 10


def shrink():
    """Hermes' own function, wherever this one has it."""
    for name in ("conversation_compression_image_shrink", "compaction.conversation_compression_image_shrink", "conversation_compression"):
        try:
            return importlib.import_module(f"agent.{name}").try_shrink_image_parts_in_messages
        except (ImportError, AttributeError):
            continue
    raise SystemExit("this Hermes makes pictures smaller elsewhere")


if __name__ == "__main__":
    from dsp.second import memory

    if len(sys.argv) > 2:                               # made in another process: this one is to grow by what Hermes does alone
        Path(sys.argv[2]).write_bytes(picture(*KINDS[sys.argv[1]]))
        raise SystemExit
    data = sys.stdin.buffer.read()
    url = "data:image/%s;base64,%s" % (KINDS[sys.argv[1]][1].lower(), base64.b64encode(data).decode())
    messages, smaller = [{"role": "user", "content": [{"type": "image_url", "image_url": {"url": url}}]}], shrink()
    import tools.vision_tools  # noqa: F401 -- not part of what a picture takes

    from PIL import Image

    said, before = memory.unpacks(url.encode()), size("VmSize")
    assert Image.core.get_block_size() == memory.BLOCK
    done = smaller(messages, max_dimension=8000)
    print(json.dumps({"said": said, "took": size("VmPeak") - before, "done": done, "file": len(data)}))
