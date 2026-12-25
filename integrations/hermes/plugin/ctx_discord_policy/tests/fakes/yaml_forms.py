"""Forms of a YAML document by what YAML's grammar allows: what stands before a document, a node with each of its
properties (tag, anchor) and its content, one block with a property, each way to write a value, what may stand between two
items, and one long thing beside many small ones. ``tests/fakes/costly_yaml.py`` holds the forms known to cost more than
their length; these are here to find the next one: either the look names a form, or no reader's work grows faster than it.
The names say what a document is made of."""

from __future__ import annotations

from typing import Callable

Make = Callable[[int], str]             # a document of about so many characters


def _fill(before: str, unit: Callable[[int], str], after: str = "") -> Make:
    def make(length: int) -> str:
        parts, size, count = [before], len(before), 0
        while size < length:
            part = unit(count)
            parts.append(part)
            size, count = size + len(part), count + 1
        return "".join(parts) + after
    return make


def _repeat(before: str, part: str, after: str = "") -> Make:
    return _fill(before, lambda _i: part, after)


def _flow(item: Callable[[int], str], before: str = "") -> Make:
    return _fill(before + "k: [a", lambda i: ", " + item(i), "]\n")


def _block(item: Callable[[int], str]) -> Make:
    return _fill("k:\n", lambda i: f"  - {item(i)}\n")


def _forms() -> dict[str, Make]:
    out: dict[str, Make] = {}
    for name, unit in {"%TAG lines": lambda i: f"%TAG !{i:x}! x\n", "%TAG lines of one name": lambda i: "%TAG !a! x\n",
                       "%YAML lines": lambda i: "%YAML 1.1\n", "lines of an unknown directive": lambda i: "%A b\n",
                       "comments": lambda i: "# c\n", "empty lines": lambda i: "\n", "documents": lambda i: "---\na: 1\n",
                       "ends of documents": lambda i: "--- a\n...\n", "byte order marks": lambda i: "\ufeff\n"}.items():
        out[f"before: {name}"] = _fill("", unit, "---\nk: 1\n")
    prefix = "%TAG !h! tag:yaml.org,2002:\n---\n"
    tags = {"no tag": "", "!": "! ", "!!str": "!!str ", "!x": "!x ", "!<!x>": "!<!x> ", "!h!str": "!h!str ", "!!set": "!!set "}
    anchors: dict[str, Callable[[int], str]] = {"no anchor": lambda i: "", "&a": lambda i: "&a ", "&a1": lambda i: f"&a{i} "}
    for tag, written in tags.items():
        for anchor, named in anchors.items():
            for node in ("a", "''", "[]", "{}"):
                if (tag == "!!set") == (node == "{}"):
                    out[f"nodes: {tag}, {anchor}, {node}"] = _flow(
                        lambda i, w=written, n=named, node=node: w + n(i) + node, prefix if tag == "!h!str" else "")
    for tag in ("&b ", "!!omap ", "!!pairs ", "!x ", "! "):
        out[f"one block: {tag}[a: 1]"] = _repeat(f"k: {tag}[a: 1", ", a: 1", "]\n")
        out[f"one block: {tag}of lines"] = _repeat(f"k: {tag}\n", "  - a\n")
        out[f"one block: {tag}of keys"] = _fill(f"k: {tag}\n", lambda i: f"  k{i}: a\n")
    out["one block: &b around lists of ten"] = _repeat("k: &b\n", "  - [" + "a, " * 9 + "a]\n")
    out["one block: a list, not anchored"] = _repeat("k: [a", ", a", "]\n")
    out["blocks anchored in each other"] = _repeat("k:\n", "  - " + "".join(f"&a{i} [" for i in range(30)) + "a" + "]" * 30 + "\n")
    out["blocks in each other"] = _repeat("k:\n", "  - " + "[" * 90 + "a" + "]" * 90 + "\n")
    for value in ("", "1", "1_000", "1.5", "1e5", "0x1f", "1:20", "1:20:30.5", ".inf", ".nan", "~", "yes", "=", "<<", "2001-12-14",
                  "2001-12-14 21:59:43.10", "a:b", "a b", "a#b", "'a''b'", '"a\\nb"', '"\\x41"', "${A}", "'${'", "[a: 1]", "{a: 1}",
                  "{? a : b}", "[[a]]", "{a}", "|\n      a", ">\n      a", "|+\n      a\n", '"a\n      b"', "a\n      b"):
        out[f"values: {value!a}"] = _block(lambda i, value=value: value)
    for name, before in {"keys": "", "keys in a block": "k:\n  "}.items():
        for value in ("a", "", "{}", "\n    - a", "a   # c", "a\n", "a\n# c"):
            out[f"{name}: {value!a}"] = _fill(before + "z: 1\n", lambda i, v=value, b=before[3:]: f"{b}k{i}: {v}\n")
    for part in ("\n", " \n", "\r", "\x85", "\u2028", "# c\n", "# c\n\n", "  # c\n", " ", "\t"):
        out[f"between two items: {part!a}"] = _repeat("k:\n  - a\n", part, "\n  - b\n")
        out[f"after each item: {part!a}"] = _repeat("k:\n", "  - a\n" + part)
        out[f"in a text of lines: {part!a}"] = _repeat("k: |\n  a\n", part, "\n  b\n")
    for name, (big, item) in {
            "a prefix and tags": (lambda n: "%TAG !h! " + "p" * n + "\n---\n", "!h!x []"),
            "a tag's name and tags": (lambda n: "%TAG !" + "p" * n + "! x\n---\n", "[]"),
            "a directive and lists": (lambda n: "%A " + "p" * n + "\n---\n", "[]"),
            "a comment and lists": (lambda n: "# " + "p" * n + "\n", "[]"),
            "an anchor's name and aliases": (lambda n: "z: &" + "p" * n + " a\n", "a"),
            "a text and aliases": (lambda n: "z: &z " + "p" * n + "\n", "*z"),
            "a text of lines and aliases": (lambda n: "z: &z |\n" + "  p\n" * (n // 4) + "\n", "*z"),
            "a list and aliases": (lambda n: "z: &z [p" + ", p" * (n // 3) + "]\n", "*z"),
            "keys and aliases": (lambda n: "z: &z {" + ", ".join(f"p{i}: p" for i in range(n // 12)) + "}\n", "*z"),
            "a key and lists": (lambda n: "? " + "p" * n + "\n: p\n", "[]")}.items():
        out[f"one long, many small: {name}"] = lambda n, big=big, item=item: big(n // 2) + _repeat(
            "k: [a", ", " + item, "]\n")(n // 2)
    return out


FORMS = _forms()
