"""How large the plugin says a picture is before Hermes unpacks it (``dsp.second.memory.unpacks``), against Pillow, which does that in
the second Hermes: never smaller, whatever a member made of the file. With the Pillow of each Hermes: ``tests/second_hermes``."""

from __future__ import annotations

import base64
import io
import math
import os
import struct
import time
import zlib

import pytest

if not os.environ.get("DSP_REQUIRE_PILLOW"):            # it is there in CI, and these do not skip there
    pytest.importorskip("PIL")

from fakes import heads

from dsp.second import attachments, memory

HEADS = 40_000                  # in 5 seconds; of the reader before this one, 200 of these were said to be smaller than they are


@pytest.fixture(autouse=True)
def pillow():
    with heads.pillow():
        yield


def test_no_spoiled_picture_is_said_to_be_smaller_than_pillow_opens_it():
    """Any of them may be said to be one that nobody can measure. And it is really looked: Pillow opens many of each kind, and the
    plugin measures many of these."""
    seen = heads.compare(HEADS)
    assert seen.short == [] and seen.light == [] and seen.bare == []
    assert min(seen.opened[kind] for kind in memory.FORMATS) > 1000 and min(seen.measured[kind] for kind in memory.FORMATS) > 500, seen


def test_the_heads_find_a_reader_that_believes_what_is_not_so(monkeypatch):
    """One for each kind that takes the first size it comes across, as they stand in an ordinary file."""
    def first(sign, form, at, turned=False):
        def reads(data):
            wide, high = struct.unpack_from(form, data, data.index(sign) + at)
            return memory.Head(*((high, wide) if turned else (wide, high)), memory.OTHER)
        return reads
    monkeypatch.setattr(memory, "_gif", first(b"GIF", "<HH", 6))
    monkeypatch.setattr(memory, "_jpeg", first(b"\xff\xc0", ">HH", 5, turned=True))
    monkeypatch.setattr(memory, "_png", first(b"IHDR", ">II", 4))
    found = {kind for kind, *_ in heads.compare(HEADS).short}
    assert {"GIF", "JPEG", "PNG"} <= found


@pytest.mark.parametrize("name", heads.ordinary())
def test_an_ordinary_picture_is_measured_exactly(name):
    data = heads.ordinary()[name]
    said, size, each = heads.says(data)
    assert size == heads.opened(data)[1] == heads.SMALL and each >= heads.opened(data)[2]
    assert 200 * 200 * memory.OTHER <= said - len(data) * memory.WRITTEN <= 200 * 200 * memory.WITH_ALPHA + 4 * memory.TEXT


@pytest.mark.parametrize("name", [name for name in heads.ordinary() if name.startswith(("gif", "webp"))])
def test_whether_something_in_a_picture_is_transparent_is_read_from_its_beginning(name):
    """As Pillow says it, of each that programs write: Hermes takes more for one of these, and so it may have that, and once a bit beside.
    Where there is no room for that, it is tried with less."""
    data = heads.ordinary()[name]
    head = memory._beginning(data)
    each = {"gif": (memory.OTHER, 0, memory.GIF_CLEAR), "web": (memory.WEBP, memory.WEBP_FULL, memory.WEBP_CLEAR)}[name[:3]]
    assert (head.each, head.more) == (each[0], each[1 + heads.transparent(data)]) and heads.transparent(data) is ("transparent" in name)
    assert memory.unpacks(data) - memory.unpacks(data, False) == (200 * 200 * head.more + memory.ONCE if head.more else 0)
    text = b"data:image/png;base64," + base64.b64encode(data)
    assert memory.unpacks(text) == memory.unpacks(text, False)          # what comes out as a PNG is laid on none


def test_a_webp_says_that_it_is_transparent_in_more_than_one_place():
    """What it says of all that is in it, the part of its own that says how much, and the picture itself; and it says so of one that moves in
    one place only. Where it is not clear, it is."""
    exact, lossy = heads.ordinary()["webp, exact and transparent"][12:], heads.ordinary()["webp"][12:]

    def more(*parts, says=0):
        inside = b"VP8X\x0a\0\0\0" + bytes((says, 0, 0, 0)) + b"\xc7\0\0\xc7\0\0" + b"".join(parts)
        return memory._beginning(b"RIFF" + struct.pack("<I", 4 + len(inside)) + b"WEBP" + inside).more
    odd, small = b"ICCP\3\0\0\0abc\0", b"EXIF\0\0\0\0"
    assert more(lossy) == more(odd, lossy) == more(lossy, says=2) == more(exact, says=2) == memory.WEBP_FULL
    assert more(exact) == more(odd, exact) == more(b"ALPH\0\0\0\0", lossy) == more(lossy, says=0x10) == more(lossy, says=0x12) == memory.WEBP_CLEAR
    assert more() == more(odd) == more(small * memory.PARTS, lossy) == memory.WEBP_CLEAR
    assert more(small * (memory.PARTS - 1), lossy) == memory.WEBP_FULL


@pytest.mark.parametrize("name", ["jpeg", "jpeg, in passes", "gif", "webp, transparent", "png", "png, transparent"])
def test_a_picture_that_is_called_a_png_counts_as_one(name):
    """Hermes writes the smaller one as what the request calls it, whatever it is, and a PNG takes more than any other to write."""
    data = heads.ordinary()[name]
    text = base64.b64encode(data)
    said = memory.unpacks(b"data:image/png;base64," + text)
    assert said - len(data) * memory.WRITTEN == 200 * 200 * (memory.PNG if name == "png" else memory.WITH_ALPHA)
    assert memory.unpacks(b"data:image/jpeg;base64," + text) == memory.unpacks(text) == memory.unpacks(data)
    assert memory.unpacks(data, False) <= said and memory._beginning(data).each + memory._beginning(data).more <= memory.WITH_ALPHA


@pytest.mark.parametrize("name", heads.hidden())
def test_a_large_picture_that_a_file_hides_is_not_measured(name):
    """That it is not there for nothing: Pillow, as it comes, opens each of them as the large one."""
    data = heads.hidden()[name]
    assert heads.opened(data)[1] == heads.LARGE
    assert memory.unpacks(data) == math.inf


def test_pillow_takes_a_file_for_nothing_but_what_can_come_here():
    """What is spoiled as a JPEG can be a picture to one of the forty others that Pillow knows, as large as it likes. All that comes
    here begins as one of four."""
    files = [data for name, data in heads.hidden().items() if "that is" in name]
    assert len(files) == 4 and all(heads.opened(data) for data in files)
    memory.unpacks(b"")
    assert not any(heads.opened(data) for data in files)
    assert all(heads.opened(data) for data in heads.ordinary().values())
    assert set(memory.FORMATS) == {kind.partition("/")[2].upper() for kind, _ in attachments._BEGINS}


@pytest.mark.parametrize("name", heads.ordinary())
def test_a_file_that_ends_too_early_is_not_measured(name):
    data = heads.ordinary()[name]
    ends = {b"\x89PNG": len(data) - 9, b"\xff\xd8\xff\xe0": data.find(b"\xff\xda") + 2}.get(data[:4], 20)
    for end in {*range(0, min(ends, 700), 7), ends}:
        assert memory.unpacks(data[:end]) == math.inf, end


def test_the_passes_of_a_jpeg_are_counted_as_its_decoder_finds_them(monkeypatch):
    """Whatever stands between them. Pillow does not say how many there are before it goes through them, so this holds the reader against
    libjpeg's rules as they are written in the test, not against libjpeg; :func:`test_a_pass_that_a_file_hides_takes_its_time` does for one."""
    monkeypatch.setattr(memory, "PASSES", 10)           # as many as an ordinary one has
    files = [data for data in heads.spoiled_passes(20_000) if memory.unpacks(data) < math.inf]
    assert len(files) > 3000 and max(len(heads.passes(data)) for data in files) == 10
    assert {memory._beginning(data).each for data in files if len(heads.passes(data)) > 1} == {memory.IN_PASSES}
    jpeg = heads.of_passes(3)
    at = jpeg.rindex(b"\xff\xda")
    assert memory.unpacks(jpeg[:at] + b"\xff\xfe\0\2" + jpeg[at:]) < math.inf == memory.unpacks(jpeg[:at] + b"\xff\xfe\0\1" + jpeg[at:])


def test_a_pass_that_a_file_hides_takes_its_time():
    """The rule above is what libjpeg does: it goes through a small picture for each of them, and an ordinary one is there at once."""
    size = 2048, 1024
    def seconds(data):
        with heads.Image.open(io.BytesIO(data)) as picture:
            began = time.process_time()
            picture.load()
        return time.process_time() - began
    plain, hides = heads.of_passes(2, size=size), heads.of_passes(2, behind=300, size=size)
    assert min(seconds(hides) for _ in range(3)) > 10 * min(seconds(plain) for _ in range(3))
    assert len(heads.passes(hides)) == 302 and memory.unpacks(plain) < math.inf
    assert memory.unpacks(hides) == math.inf


@pytest.mark.parametrize("kind", ["RGB", "CMYK"])
def test_a_jpeg_whose_first_pass_has_not_all_its_colours_counts_as_one_in_passes(kind):
    """Its decoder keeps all of it then, waiting for the others, whether there is another pass or not."""
    jpeg = heads.made(kind, "JPEG")
    at = jpeg.index(b"\xff\xda")
    one = jpeg[:at] + b"\xff\xda\0\x08\1" + jpeg[at + 5:at + 6] + b"\0\0\x3f\0" + bytes(8) + b"\xff\xd9"
    assert heads.opened(one)[2] == memory._beginning(one).each == memory.IN_PASSES
    assert memory._beginning(jpeg).each == memory.OTHER


def packed(kind, text, number):
    parts = b"".join(heads.chunk(kind, b"k%d" % n + {b"zTXt": b"\0\0", b"iCCP": b"\0\0", b"iTXt": b"\0\1\0\0\0"}[kind] + zlib.compress(text))
                     for n in range(number))
    return parts


@pytest.mark.parametrize("behind", [False, True])
@pytest.mark.parametrize("kind", [b"zTXt", b"iTXt", b"iCCP"])
def test_what_is_packed_in_a_png_beside_the_picture_counts(kind, behind):
    """A thousand bytes each, and a mebibyte once Pillow has unpacked it, also behind the pixels."""
    plain, more = heads.made("RGB", "PNG"), packed(kind, b"a" * (1 << 20), 9)
    at = plain.index(b"IEND" if behind else b"IDAT") - 4
    data = plain[:at] + more + plain[at:]
    assert memory.unpacks(data) - memory.unpacks(plain) == 9 * memory.TEXT + len(more) * memory.WRITTEN


def test_a_file_of_very_many_parts_is_not_measured():
    """Pillow keeps each of them, and that is more than there is of it in the file."""
    plain, small = heads.made("RGB", "PNG"), heads.chunk(b"teXt", b"")
    at = plain.index(b"IDAT") - 4
    assert memory.unpacks(plain[:at] + small * (memory.PARTS - 1) + plain[at:]) < math.inf
    assert memory.unpacks(plain[:at] + small * memory.PARTS + plain[at:]) == math.inf
    pixels = heads.chunk(b"IDAT", b"")                  # those there can be many of
    assert memory.unpacks(plain[:at] + pixels * 5000 + plain[at:]) < math.inf
    gif, jpeg = heads.made("P", "GIF"), heads.made("RGB", "JPEG")
    at = gif.index(b"\x2c")
    words = b"\x21\xfe" + b"\1a" * 5000 + b"\0"
    assert memory.unpacks(gif[:at] + words + gif[at:]) - memory.unpacks(gif) == 5000 * memory.PIECE + len(words) * memory.WRITTEN
    assert memory.unpacks(jpeg[:2] + b"\xff" * 900 + jpeg[2:]) < math.inf       # what may stand between two parts, and takes Pillow long
    assert memory.unpacks(jpeg[:2] + b"\xff" * memory.PARTS + jpeg[2:]) == math.inf


@pytest.mark.parametrize("webp", [b"VP8 \0\0\0\0\0\0\0\x9d\x01\x2b", b"VP8L\0\0\0\0\x2e", b"VP8X\x09\0\0\0", b"ALPH\0\0\0\0\0\0\0\x9d\x01\x2a"])
def test_a_webp_with_another_sign_than_it_should_have_is_not_measured(webp):
    assert memory.unpacks(b"RIFF\0\0\0\0WEBP" + webp + b"\1" * 40) == math.inf


def test_a_jpeg_whose_size_is_not_as_its_decoder_reads_it_is_not_measured():
    jpeg = heads.made("RGB", "JPEG")
    at = jpeg.index(b"\xff\xc0")
    for frame in (b"\xff\xc0\0\x0b\x0c\0\x08\0\x08\1\1\x11\0", b"\xff\xc0\0\x0e\x08\0\x08\0\x08\2\1\x11\0\2\x11\0",
                  b"\xff\xc0\0\x0c\x08\0\x08\0\x08\1\1\x11\0\0", b"\xff\xc3\0\x0b\x08\0\x08\0\x08\1\1\x11\0"):
        assert memory.unpacks(jpeg[:at] + frame + jpeg[at + 19:]) == math.inf
    good = b"\xff\xc0\0\x0b\x08\0\x08\0\x08\1\1\x11\0"
    assert memory.unpacks(jpeg[:at] + good + jpeg[at + 19:]) < math.inf
    assert memory.unpacks(jpeg[:at] + struct.pack(">BB", 0xff, 0xe5) + b"\0\1" + jpeg[at:]) == math.inf        # a length shorter than itself
