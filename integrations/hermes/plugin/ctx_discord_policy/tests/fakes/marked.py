"""Pictures for a test that asks where they have come to. In each there is a :data:`MARK` at every :data:`STEP` bytes, so that a piece
of one is known as well, by its bytes or by the text that a request or a file of JSON has of them (base64). Any other picture has
to be made known (:func:`know`)."""

from __future__ import annotations

import base64
import os

MARK = b"picture-of-the-test-7c1e"
STEP = 1000                     # Three bytes are four characters of that text, so of three marks in a row one is a word of its own in it
FORMS = [MARK, base64.b64encode(MARK)]


def picture(size: int) -> bytes:
    """What stands behind the head of one. No two are the same."""
    data = bytearray(os.urandom(size))
    for at in range(0, size - len(MARK), STEP):
        data[at:at + len(MARK)] = MARK
    return bytes(data)


def know(data: bytes) -> None:
    """One without marks, by 48 bytes out of its middle: it has to be one of which these are nowhere else."""
    middle = len(data) // 6 * 3
    FORMS.extend((data[middle:middle + 48], base64.b64encode(data[middle:middle + 48])))


def is_in(data: bytes) -> bool:
    return any(form in data for form in FORMS)
