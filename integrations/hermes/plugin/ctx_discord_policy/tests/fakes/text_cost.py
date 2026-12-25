"""How the work of a function that reads a text grows with the length of the text.

Compared are two lengths of the same shape of text, :data:`FACTOR` apart, by the CPU time of this thread. Linear work
costs about ``FACTOR`` times as much for the longer one, quadratic work ``FACTOR`` squared, and the line is drawn at
``4 * FACTOR``; so it is the growth that is judged, never how fast the machine is. A busy machine makes single runs
slower: the two lengths are timed right after each other, and one pair of several within the line is enough.
"""

from __future__ import annotations

import time
from typing import Any, Callable, Iterator

SHORT = 1000            # characters
FACTOR = 16
LINE = 4 * FACTOR

# What the patterns that read a member's or the model's text look for, and what stands around it.
PIECES = ("a", "1", " ", "\n", ".", ":", "/", "\\", "~", "@", "-", ",", "\"", "`", ")", "]", "(", "^", "#", "{", ">",
          "\u200b", "\uff0f", "\ufe0f", "/a", "/a ", "/a,", "/a/b ", "~a/", "c:/", ".a", "a:", "a.b ", "media:",
          "media: ", "file:", "https://", "<@1", "<#1", "@a", "@a ", "@a:", "@a:1 ", "@file:", "@diff ", "@url:x ",
          "@everyone ")
FRAMES = (("", ""), ("@file:", ""), ("@a:@file:", ""), ("@file:\"", "x"), ("media:", ".a"), ("/", "/"))


def numbered(piece: str, *, inside: bool = False) -> Callable[[int], str]:
    """Texts in which every ``piece`` is another one: its number follows it, or stands before its last character (so
    ``@a:`` is ``@a0:``, ``@a1:``, ...). What a reader keeps of each piece it finds then grows with the text, and a list it
    looks each up in costs the square of it."""
    def shape(length: int) -> str:
        parts = (f"{piece[:-1]}{n}{piece[-1:]}" if inside else f"{piece}{n}" for n in range(length // len(piece) + 1))
        return "".join(parts)[:length]
    return shape


def shapes(piece: str) -> Iterator[Callable[[int], str]]:
    """Texts of a wanted length: ``piece`` repeated, by itself and between what a pattern starts or ends at, and numbered
    (:func:`numbered`)."""
    yield numbered(piece)
    yield numbered(piece, inside=True)
    for before, after in FRAMES:
        def shape(length: int, before=before, after=after) -> str:
            return before + (piece * (length // len(piece) + 1))[:length] + after

        yield shape


def _seconds(work: Callable[[str], Any], text: str) -> float:
    start = time.thread_time()
    work(text)
    return time.thread_time() - start


def growth(work: Callable[[str], Any], shape: Callable[[int], str], length: int = SHORT) -> float:
    """How many times as much ``work`` costs for a text :data:`FACTOR` times as long as ``length``: the least of up to
    five comparisons, fewer once one is within :data:`LINE` or the longer text has taken a second altogether."""
    long, short = shape(length * FACTOR), shape(length)
    work(short)                                     # imports and caches
    least, spent = float("inf"), 0.0
    for _ in range(5):
        base = max(min(_seconds(work, short) for _ in range(3)), 1e-6)
        took = _seconds(work, long)
        least, spent = min(least, took / base), spent + took
        if least <= LINE or spent > 1.0:
            break
    return least


def keeps_growing(work: Callable[[str], Any], shape: Callable[[int], str], length: int = SHORT) -> bool:
    """Whether ``work`` grows beyond :data:`LINE` in each of three measurements: one of several hundred readers that does so once
    is a busy host (four suites beside each other showed it), one that costs the square of its text does so each time."""
    return all(growth(work, shape, length=length) > LINE for _ in range(3))


def linear(work: Callable[[str], Any], piece: str) -> bool:
    """Whether ``work`` costs no more than linear time for every text made of ``piece``."""
    return all(growth(work, shape) <= LINE for shape in shapes(piece))
