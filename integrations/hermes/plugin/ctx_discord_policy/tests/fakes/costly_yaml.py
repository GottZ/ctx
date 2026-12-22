"""YAML documents that cost their readers more than time in proportion to their length, and ordinary ones beside them.
Used by the unit suite and, with Hermes' own readers, by the contract suite."""

from __future__ import annotations

from typing import Callable

PRIME = (1 << 61) - 1           # Python hashes a whole number to its value modulo this


def _keys(make: Callable[[int], str], size: int) -> Callable[[int], str]:
    return lambda n: "note:\n" + "".join(f"  {make(i)}: a\n" for i in range(1, max(n // size, 80)))


def _base60(before: str, part: str, after: str = "") -> Callable[[int], str]:
    return lambda n: f"note: {before}1{part * (n // len(part))}{after}\n"


# form -> (a document of about n characters, the name of the finding in ``dsp.hermes_api``)
COSTLY: dict[str, tuple[Callable[[int], str], str]] = {
    "base 60": (_base60("", ":00"), "LONG_NUMBER"),
    "base 60, negative": (_base60("-", ":59"), "LONG_NUMBER"),
    "base 60 as a key": (lambda n: "note:\n  ? 1" + ":00" * (n // 3) + "\n  : a\n", "LONG_NUMBER"),
    "base 60 by a tag": (_base60('!!int "', ":00", '"'), "LONG_NUMBER"),
    "base 60 by a verbatim tag": (_base60('!<tag:yaml.org,2002:int> "', ":00", '"'), "LONG_NUMBER"),
    "base 60 by a named tag": (lambda n: "%TAG !y! tag:yaml.org,2002:\n---\n" + _base60("!y!int '", ":00", "'")(n),
                               "LONG_NUMBER"),
    "base 60 with spaces": (_base60('!!int "', ": 0", '"'), "LONG_NUMBER"),
    "base 60 with signs": (_base60('!!int "', ":+0", '"'), "LONG_NUMBER"),
    "base 60 in other digits": (_base60('!!int "', ":\u0660", '"'), "LONG_NUMBER"),
    "base 60 in a block text": (lambda n: "note: !!int |-\n  1" + ":00" * (n // 3) + "\n", "LONG_NUMBER"),
    "a long binary number": (lambda n: "note: 0b" + "1" * n + "\n", "LONG_NUMBER"),
    "keys of one hash": (_keys(lambda i: str(PRIME * i), 28), "BIG_NUMBERS"),
    "keys of one hash, negative": (_keys(lambda i: str(-PRIME * i), 29), "BIG_NUMBERS"),
    "keys of one hash, in hex": (_keys(lambda i: hex(PRIME * i), 28), "BIG_NUMBERS"),
    "keys of one hash, in base 60": (_keys(lambda i: f"{PRIME * i // 60}:{PRIME * i % 60}", 28), "BIG_NUMBERS"),
    "keys of one hash, by anchors": (lambda n: "note:\n  list: [" + ", ".join(
        f"&n{i} {PRIME * i}" for i in range(1, max(n // 60, 80))) + "]\n  keys:\n" + "".join(
        f"    *n{i} : a\n" for i in range(1, max(n // 60, 80))), "BIG_NUMBERS"),
    "ordered keys of one hash": (lambda n: "note: !!omap [" + ", ".join(
        f"{PRIME * i}: a" for i in range(1, max(n // 27, 80))) + "]\n", "BIG_NUMBERS"),
    "lists as keys": (lambda n: "note:\n" + "".join(
        "  ? [" + ",".join("-1" if i >> bit & 1 else "-2" for bit in range(13)) + "]\n  : a\n" for i in range(n // 50)),
        "KEY_NOT_ONE_VALUE"),
    "a list as a key by an alias": (lambda n: "note:\n  list: &l [1, 2]\n  keys:\n    *l : a\n" + "#" * n + "\n",
                                    "KEY_NOT_ONE_VALUE"),
    "tagged texts": (lambda n: "note: [" + "!!str a, " * (n // 9) + "a]\n", "ODD_VALUES"),
    "numbers that are none": (lambda n: "note:\n" + "  - .nan\n" * (n // 9), "ODD_VALUES"),
    "numbers that are none, by a tag": (lambda n: "note: [" + "!!float .NaN, " * (n // 14) + "1]\n", "ODD_VALUES"),
    "open references": (lambda n: "note: '" + "${" * (n // 2) + "'\n", "OPEN_REFS"),
    "open references with names": (lambda n: "note: 'x ${A} " + "${A " * (n // 4) + "'\n", "OPEN_REFS"),
    "open references as a key": (lambda n: "note:\n  ? '" + "${" * (n // 2) + "'\n  : a\n", "OPEN_REFS"),
    "a text an alias repeats": (lambda n: "text: &t '" + "x" * (n // 2) + "'\nnote: [" + ", ".join(
        ["*t"] * max(n // 8, 10_000_000 // n)) + "]\n", "TOO_MUCH_TEXT"),
    "a block with a long text an alias repeats": (lambda n: "text: &t {k: ['" + "x" * (n // 2) + "']}\nnote: [" + ", ".join(
        ["*t"] * max(n // 8, 10_000_000 // n)) + "]\n", "TOO_MUCH_TEXT"),
}

ORDINARY = {
    "times": "note:\n  - 1:20\n  - 23:59:59\n  - 1:20:30.5\n  - 12:30:45.678901234567890123456789012345678901234567890\n",
    "Discord ids as numbers": "note:\n" + "".join(f"  {1_490_000_000_000_000_000 + i}: a\n" for i in range(500)),
    "a number at the bound": "note: 0." + "1" * 62 + "\n",
    "large numbers at the bound": "note:\n" + "".join(f"  {PRIME * i}: a\n" for i in range(1, 65)),
    "a few tagged texts": "note: [" + "!!str 1, " * 40 + ".nan, " * 24 + "'.nan', '!!str a', nan, .inf]\n",
    "text of digits and colons": "note: '1" + ":00" * 5_000 + "'\nmore: !!str 1" + ":00" * 5_000 + "\n",
    "a long text of digits in quotes": 'note: "' + "9" * 20_000 + '"\n',
    "a digest": "note: 0" + "a1b2c3d4e5f60718" * 8 + "\nmore: sk-" + "0123456789abcdef" * 8 + "\n",
    "an address": "note: 2001:0db8:0000:0000:0000:ff00:0042:8329/64:2001:0db8:0000:0000:0000:ff00:0042:8330/64\n",
    "references": "note: '" + "${A} " * 5_000 + "'\nmore: '" + "${" * 64 + "'\nlast: '" + "$ { $x $$ " * 1_000 + "'\n",
    "a text an alias repeats a few times": "text: &t '" + "x" * 20_000 + "'\nnote: [" + ", ".join(["*t"] * 50) + "]\n",
    "aliases of blocks": "a: &a {x: 1, y: [1, 2]}\nb: *a\nc: {<<: *a, z: 3}\nd: {? k : v}\n",
    "documents that are each within the bounds": "".join(
        "---\nnote: [" + "!!str a, " * 40 + "a]\nmore:\n" + "".join(f"  {PRIME * i}: a\n" for i in range(1, 41))
        for _document in range(3)),
    "a list that holds pairs": "note: [a: 1, b: [c, d], {e: [f]}]\n",
}
