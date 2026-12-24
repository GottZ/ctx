"""YAML documents that cost their readers more than time in proportion to their length, ordinary ones beside them, and ``.env``
files alike.
Used by the unit suite and, with Hermes' own readers, by the contract suite."""

from __future__ import annotations

from typing import Callable

PRIME = (1 << 61) - 1           # Python hashes a whole number to its value modulo this


def _keys(make: Callable[[int], str], size: int) -> Callable[[int], str]:
    return lambda n: "note:\n" + "".join(f"  {make(i)}: a\n" for i in range(1, max(n // size, 1100)))


def _base60(before: str, part: str, after: str = "") -> Callable[[int], str]:
    return lambda n: f"note: {before}1{part * (n // len(part))}{after}\n"


def _items(item: str, first: str = "a") -> Callable[[int], str]:
    return lambda n: f"note: [{first}" + f", {item}" * (n // (len(item) + 2)) + "]\n"


# form -> (a document of about n characters, the name of the finding in ``dsp.hermes_api``)
COSTLY: dict[str, tuple[Callable[[int], str], str]] = {
    "base 60": (_base60("", ":00"), "LONG_NUMBER"),
    "base 60, negative": (_base60("-", ":59"), "LONG_NUMBER"),
    "base 60 as a key": (lambda n: "note:\n  ? 1" + ":00" * (n // 3) + "\n  : a\n", "LONG_NUMBER"),
    "base 60 by a tag": (_base60('!!int "', ":00", '"'), "LONG_NUMBER"),
    "base 60 by a verbatim tag": (_base60('!<tag:yaml.org,2002:int> "', ":00", '"'), "LONG_NUMBER"),
    "base 60 by a named tag": (lambda n: "%TAG !y! tag:yaml.org,2002:\n---\n" + _base60("!y!int '", ":00", "'")(n),
                               "LONG_NUMBER"),
    "base 60 with the tag that is none": (_base60("! ", ":00"), "LONG_NUMBER"),
    "base 60 with spaces": (_base60('!!int "', ": 0", '"'), "LONG_NUMBER"),
    "base 60 with signs": (_base60('!!int "', ":+0", '"'), "LONG_NUMBER"),
    "base 60 in other digits": (_base60('!!int "', ":\u0660", '"'), "LONG_NUMBER"),
    "base 60 in a block text": (lambda n: "note: !!int |-\n  1" + ":00" * (n // 3) + "\n", "LONG_NUMBER"),
    "base 60 in a block with its tag": (lambda n: 'note: !!int {=: "1' + ":00" * (n // 3) + '"}\n', "TAGGED_BLOCK"),
    "a long binary number": (lambda n: "note: 0b" + "1" * n + "\n", "LONG_NUMBER"),
    "a long number of underscores": (lambda n: "note: +_7" + "_7" * (n // 2) + "\n", "LONG_NUMBER"),
    "keys of one hash": (_keys(lambda i: str(PRIME * i), 28), "NUMBER_KEYS"),
    "keys of one hash, negative": (_keys(lambda i: str(-PRIME * i), 29), "NUMBER_KEYS"),
    "keys of one hash, in hex": (_keys(lambda i: hex(PRIME * i), 28), "NUMBER_KEYS"),
    "keys of one hash, in base 60": (_keys(lambda i: f"{PRIME * i // 60}:{PRIME * i % 60}", 28), "NUMBER_KEYS"),
    "keys of one hash, by a tag": (_keys(lambda i: f'? !!int "{PRIME * i}"\n  ', 38), "TAGGED"),
    "keys of one hash, by anchors": (lambda n: "note:\n  list: [" + ", ".join(
        f"&n{i} {PRIME * i}" for i in range(1, max(n // 60, 1100))) + "]\n  keys:\n" + "".join(
        f"    *n{i} : a\n" for i in range(1, max(n // 60, 1100))), "NUMBER_KEYS"),
    "ordered keys of one hash": (lambda n: "note: !!omap [" + ", ".join(
        f"{PRIME * i}: a" for i in range(1, max(n // 27, 1100))) + "]\n", "NUMBER_KEYS"),
    "keys of one hash in a block an alias repeats": (lambda n: "note: &n {" + ", ".join(
        f"{PRIME * i}: a" for i in range(1, 900)) + "}\nmore: [" + ", ".join(["*n"] * max(n // 1000, 5)) + "]\n", "NUMBER_KEYS"),
    "many small keys": (_keys(lambda i: str(i << 20), 16), "NUMBER_KEYS"),
    "lists as keys": (lambda n: "note:\n" + "".join(
        "  ? [" + ",".join("-1" if i >> bit & 1 else "-2" for bit in range(13)) + "]\n  : a\n" for i in range(n // 50)),
        "LIST_AS_KEY"),
    "a list as a key by an alias": (lambda n: "note:\n  list: &l [1, 2]\n  keys:\n    *l : a\n" + "#" * n + "\n",
                                    "LIST_AS_KEY"),
    "tagged texts": (_items("!!str a"), "TAGGED"),
    "a tagged text an alias repeats": (_items("*t", "&t !!str a"), "TAGGED"),
    "a list of tagged texts an alias repeats": (_items("*t", "&t [!!str a, !!str b]"), "TAGGED"),
    "numbers that are none": (_items(".nan"), "TAGGED"),
    "numbers that are none, by a tag": (_items("!!float 'nan'"), "TAGGED"),
    "merge keys": (lambda n: "block: &a {x: 1}\nnote: [a" + ", {<<: *a}" * (n // 11) + "]\n", "MERGES"),
    "merge keys by an alias": (lambda n: "block: &a {x: 1}\nkey: &m <<\nnote: [a" + ", {*m : *a}" * (n // 11) + "]\n", "MERGES"),
    "many blocks merged by one key": (lambda n: "block: &a {x: 1}\nnote:\n  <<: [*a" + ", *a" * (n // 4) + "]\n", "MERGES"),
    "many blocks merged by an alias": (lambda n: "block: &a {x: 1}\nlist: &l [*a" + ", *a" * (n // 4) + "]\nnote:\n  <<: *l\n",
                                       "MERGES"),
    "open references": (lambda n: "note: '" + "${" * (n // 2) + "'\n", "REFS"),
    "open references with names": (lambda n: "note: 'x ${A} " + "${A " * (n // 4) + "'\n", "REFS"),
    "open references as a key": (lambda n: "note:\n  ? '" + "${" * (n // 2) + "'\n  : a\n", "REFS"),
    "references": (lambda n: "note: '" + "${A}" * (n // 4) + "'\n", "REFS"),
    "references an alias repeats": (lambda n: "text: &t '" + "${env:A}" * 40 + "'\nnote: [" + ", ".join(["*t"] * (n // 4)) + "]\n",
                                    "REFS"),
    "folded lines": (lambda n: "note: >\n \U0001f600\n" + " a\n" * (n // 3), "FOLDED"),
    "folded texts": (lambda n: "note:\n" + "  - >\n    a\n    b\n    c\n    d\n" * (n // 30), "FOLDED"),
    "comment lines": (lambda n: "note:\n  a: 1\n" + "#\n" * (n // 2) + "  b: 1\n", "COMMENTS"),
    "comment lines with empty ones": (lambda n: "note: [a,\x85" + "#\x85\x85" * (n // 3) + "  b]\n", "COMMENTS"),
    "tag lines": (lambda n: "".join(f"%TAG !{i:x}! x\n" for i in range(n // 14)) + "---\nnote: 1\n", "DIRECTIVES"),
    "tag lines of a second document": (lambda n: "a: 1\n...\n" + "".join(f"%TAG !{i:x}! x\x85" for i in range(n // 14))
                                       + "--- {note: 1}\n", "DIRECTIVES"),
    "lines of an unknown directive": (lambda n: "%A b\n" * (n // 5) + "---\nnote: 1\n", "DIRECTIVES"),
    "a prefix written out at each tag": (lambda n: "%TAG !p! " + "x" * (n // 2) + "\n---\nnote: [a" + ", !p!x []" * max(
        n // 18, 10_000_000 // n) + "]\n", "TOO_MUCH_TEXT"),
    "one anchor name again and again": (_items("&a x"), "WARNED"),
    "one anchor name on blocks": (_items("&a []", "&a {}"), "WARNED"),
    "numbers with an exponent and no dot": (_items("1e5"), "WARNED"),
    "numbers with an exponent and no dot, in capitals": (_items("-1E+5"), "WARNED"),
    "a prefix written out at each tagged text": (lambda n: "%TAG !p! " + "x" * 200_000 + "\n---\nnote: [a" + ", !p!x a" * 50 + "]\n",
                                                 "TOO_MUCH_TEXT"),
    "texts with the tag that is none": (lambda n: "note:\n" + "  - !\n" * (n // 6), "TAGGED"),
    "an anchored list": (lambda n: "note: &n [a" + ", a" * (n // 3) + "]\n", "COPIED"),
    "comments in an anchored list": (lambda n: "note: &n\n" + "  # x\n" * 1_900 + "  - a\n" * 60 + "more: " + "x" * n + "\n",
                                     "COPIED"),
    "comments before a list in an anchored block": (lambda n: "note: &n\n  list:\n" + "  # x\n" * 1_900 + "    - a\n" * 60
                                                    + "more: " + "x" * n + "\n", "COPIED"),
    "comments in anchored blocks in each other": (lambda n: "note: " + "".join(
        f"&n{i} {{k: " for i in range(90)) + "[a" + "\n # x" * 1_900 + "\n ]" + "}" * 90 + "\nmore: " + "x" * n + "\n", "COPIED"),
    "comments after an anchored list": (lambda n: "note: &n [" + ", ".join(["a"] * 200) + "]   # x\n" + "# x\n" * 1_900 + "more: "
                                        + "x" * n + "\n", "COPIED"),
    "a list in an anchored block": (lambda n: "note: &n\n  list:\n" + "    - a\n" * (n // 8), "COPIED"),
    "anchored blocks in each other": (lambda n: "note: " + "".join(f"&n{i} [" for i in range(90)) + "{" + ", ".join(
        f"k{i}: a" for i in range(max(n // 10, 700))) + "}" + "]" * 90 + "\n", "COPIED"),
    "a list an alias repeats in anchored blocks": (lambda n: "list: &l [" + ", ".join(["a"] * 300) + "]\n" + "".join(
        f"note{i}: &n{i} [*l]\n" for i in range(5)) + "# " + "x" * n + "\n", "COPIED"),
    "a text an alias repeats": (lambda n: "text: &t '" + "x" * (n // 10 * 9) + "'\nnote: [" + ", ".join(
        ["*t"] * (n // 40)) + "]\n", "TOO_MUCH_TEXT"),
    "a block with a long text an alias repeats": (lambda n: "text: &t {k: ['" + "x" * (n // 2) + "']}\nnote: [" + ", ".join(
        ["*t"] * max(n // 8, 10_000_000 // n)) + "]\n", "TOO_MUCH_TEXT"),
}

ORDINARY = {
    "times": "note:\n  - 1:20\n  - 23:59:59\n  - 1:20:30.5\n  - 12:30:45.678901234567890123456789012345678901234567890\n",
    "ids as numbers": "note:\n" + "".join(f"  {1_490_000_000_000_000_000 + i}: {PRIME + i}\n" for i in range(1000)),
    "ids as texts": "note:\n" + "".join(f"  '{1_490_000_000_000_000_000 + i}': a\n" for i in range(3000)),
    "addresses and names as keys": "note:\n" + "".join(f"  10.0.{i // 250}.{i % 250}: a\n  {i}d-print: b\n" for i in range(1500)),
    "one text as a key of many by an alias": "key: &k name\nnote: [a" + ", {*k : 1}" * 1500 + "]\n",
    "many texts as keys": "note:\n" + "".join(f"  k{i}: {i}\n" for i in range(5000)),
    "a number at the bound": "note: 0." + "1" * 62 + "\n",
    "a few tagged values": "note: [" + "!!int 1, " * 39 + ".nan, " * 24 + "'.nan', '!!str a', nan, .inf, ! a]\n",
    "a few merges": "a: &a {x: 1}\nnote:\n" + "".join(f"  k{i}: {{<<: *a, y: 2}}\n" for i in range(64)),
    "text of digits and colons": "note: '1" + ":00" * 5_000 + "'\nmore: !!str 1" + ":00" * 5_000 + "\n",
    "a long text of digits in quotes": 'note: "' + "9" * 20_000 + '"\n',
    "a digest": "note: 0" + "a1b2c3d4e5f60718" * 8 + "\nmore: sk-" + "0123456789abcdef" * 8 + "\n",
    "lines": "note: " + "_" * 80 + "\nmore: " + "-" * 80 + "\nlast: " + "." * 80 + "\n",
    "an address": "note: 2001:0db8:0000:0000:0000:ff00:0042:8329/64:2001:0db8:0000:0000:0000:ff00:0042:8330/64\n",
    "references": "note: '" + "${A} " * 30 + "'\nmore: ['" + "${" * 34 + "', '" + "$ { $x $$ " * 1_000 + "']\n",
    "a text an alias repeats a few times": "text: &t '" + "x" * 20_000 + "'\nnote: [" + ", ".join(["*t"] * 50) + "]\n",
    "directives": "%YAML 1.1\n" + "".join(f"%TAG !{i}! tag:yaml.org,2002:\n" for i in range(63)) + "---\nnote: !7!str a\n",
    "lines of percent signs": "note: |\n" + "  %a\n" * 3_000 + "more: '100 %'\n",
    "a few anchor names again": "note: [&a 1" + ", &a 2" * 40 + ", 1e5, -1E-3" * 12 + ", *a]\nmore: [" + ", ".join(["1.0e5"] * 900) + "]\n",
    "anchored blocks": "a: &a [" + ", ".join(["x"] * 300) + "]\n" + "".join(
        f"b{i}: &b{i} {{x: 1, y: [1, 2]}}\n" for i in range(300)) + "c: [*a, *a, *b1]\nd: *a\nl: [" + ", ".join(["x"] * 3_000) + "]\n",
    "a commented file with an anchored list": "".join(f"# about k{i}\n# more about it\nk{i}: {i}\n" for i in range(900)) + "list: &l"
        + "".join(f"\n  # x{i}\n  - x{i}   # y" for i in range(150)) + "\nsame: *l\nmerged: {<<: [{a: 1}, {b: 2}]}\n",
    "aliases of blocks": "a: &a {x: 1, y: [1, 2]}\nb: *a\nc: {<<: *a, z: 3}\nd: {? k : v}\n",
    "documents that are each within the bounds": "".join(
        "---\nnote: [a" + ", !!str a" * 40 + "]\nnames: [" + ", ".join(f"&x{i} a" for i in range(40)) + "]\nmore:\n" + "".join(f"  {PRIME * i}: a\n" for i in range(1, 700))
        + "a: &a {x: 1}\nmerged:\n" + "".join(f"  k{i}: {{<<: *a}}\n" for i in range(40)) + "folded: >\n" + "  a\n" * 700
        for _document in range(3)),
    "folded texts at the bound": "note: >\n" + "  a b c\n" * 499 + "more: >-\n" + "  a\n" * 499 + "last: |\n" + "  a\n" * 3_000,
    "comments": "# x\n" * 5_000 + "k: 1   # y\n" + "# z\n" * 5_000 + "l: '#'\n",
    "a list that holds pairs": "note: [a: 1, b: [c, d], {e: [f]}]\n",
}
# What Hermes' loader refuses: no cost, and no finding of the look (a template's braces are a mapping whose key is one).
REFUSED = {"a mapping as a key": "note: {{ topic }}\n"}

# form -> (an ``.env`` of so many lines, a number the look passes, one it does not, the finding)
ENV = {
    "names": (lambda n: "".join(f"K{i}=v\n" for i in range(n)), 1_000, 1_001, "ENV_NAMES"),
    "comments": (lambda n: "# x\n" * n, 5_000, 5_001, "ENV_NAMES"),
    # the numbers the README names: one row of so many spaces, or several of 1 000
    "a row of spaces": (lambda n: "A=x" + " " * n + "y\n", 2_048, 2_049, "ENV_SPACES"),
    "rows of 1 000 spaces": (lambda n: "".join(f"A{i}=x" + " " * 1_000 + "y\n" for i in range(n)), 4, 5, "ENV_SPACES"),
    "many rows of spaces": (lambda n: "A=x\n" + "B=" + ("x" + "\u00a0\t" * 40) * n + "\n", 100, 800, "ENV_SPACES"),
    "references nothing closes": (lambda n: "A=" + "${" * n + "\n", 1_000, 2_000, "ENV_TEXT"),
    "each names the one before it twice": (lambda n: "A0=" + "x" * 50 + "\n" + "".join(
        f"export A{i} = \"${{A{i - 1}}} ${{A{i - 1}:-y}}\"\n" for i in range(1, n)), 15, 30, "ENV_TEXT"),
    "one name in itself": (lambda n: "A=" + "x" * 50 + "\n" + "A=${A}${A}\n" * n, 14, 30, "ENV_TEXT"),
    "over several lines": (lambda n: "A=" + "x" * 1_000 + "\nB='\n" + "${A}\n" * n + "'\nC=" + "${B}" * n + "\n", 40, 100, "ENV_TEXT"),
    "one long value many times": (lambda n: "A=" + "x" * 100_000 + "\n" + "".join(f"B{i}=${{A}}\n" for i in range(n)), 30, 60,
                                  "ENV_TEXT"),
}
# What an odd spelling makes of a file only Hermes' own parser says: form -> an ``.env`` in which so many lines double a value
_DOUBLED = "A=${A}${A}\n"
ENV_SPELLED: dict[str, Callable[[int], bytes]] = {
    "after a backtick": lambda n: ("A=xxxx\nQ=`\n" + _DOUBLED * n).encode(),
    "after a quote nothing closes": lambda n: ("A=xxxx\nQ=\"\n" + _DOUBLED * n).encode(),
    "after an escaped quote": lambda n: ("A=xxxx\nQ=\"\\\"\nX=${A}${A}\"\n" + _DOUBLED * n).encode(),
    "a form feed in a value": lambda n: ("A=xxxx\n" + "B=x\x0cX=${A}${A}\nA=${B}\n" * n).encode(),
    "a line separator in a value": lambda n: ("A=xxxx\n" + "B=x\u2028X=${A}${A}\nA=${B}\n" * n).encode(),
    "a name in quotes": lambda n: ("'A B'=xxxx\n" + "'A B'=${A B}${A B}\n" * n).encode(),
    "a name with an equal sign": lambda n: ("'A=B'=xxxx\n" + "'A=B'=${A=B}${A=B}\n" * n).encode(),
    "a name in double quotes": lambda n: ("\"A\"=xxxx\n" + "\"A\"=${\"A\"}${\"A\"}\n" * n).encode(),
    "in UTF-16": lambda n: ("A=xxxx\n" + _DOUBLED * n).encode("utf-16"),
    "a NUL in the reference": lambda n: ("A=xxxx\n" + "A=$\0{A}$\0{A}\n" * n).encode(),
    "carriage returns": lambda n: ("A=xxxx\r" + "A=${A}${A}\r" * n).encode(),
    "a default that names it": lambda n: ("A=xxxx\n" + "A=${B:-}${A:-${A}}${A}\n" * n).encode(),
}
