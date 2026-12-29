"""The rule of the answer filter written down plainly: what counts as a directive or a host path, looked at again from
the start after every path that was rewritten. That is how the filter worked until 4.2.7; it costs more than linear
time, so ``dsp.turn.answer`` gets to the same answer in one pass, and ``test_turn_answer.py`` holds the two together."""

from __future__ import annotations

import re

from dsp.turn.answer import (_ANCHOR, _I, _RAW_ANCHOR, BACKSLASH, COLON, SLASH, _fold, _looks_like_path, _token)

_DIRECTIVE = re.compile(
    rf"m{_I}e{_I}d{_I}i{_I}a{_I}[ \t]*(?P<colon>:)"
    r"(?=\s*(?:[`\"'*_~/\\.]|[a-z]:|file:|[^\s`\"']*[/\\]|[^\s`\"']*\.[a-z0-9]{1,10}(?![a-z0-9])))")


def neutralize_paths(text: str) -> str:
    """What ``dsp.turn.answer.neutralize_paths`` answers, by the rule itself."""
    if not text:
        return text
    chars = list(text)
    fold = _fold(text)
    for match in _DIRECTIVE.finditer(fold):
        chars[match.start("colon")] = COLON
    fold = _fold("".join(chars))
    raw = "".join(chars)
    starts = sorted({m.start() for m in _ANCHOR.finditer(fold)} | {m.start() for m in _RAW_ANCHOR.finditer(raw)})
    for start in starts:
        while start > 0 and fold[start - 1] in "/\\":
            start -= 1          # a separator variant right before the anchor belongs to the path (idempotence)
        end = _token(fold, start)
        token = fold[start:end]
        if not _looks_like_path(token):
            continue
        for i in range(start, end):
            if fold[i] == "/":
                chars[i] = SLASH
            elif fold[i] == "\\":
                chars[i] = BACKSLASH
            elif fold[i] == ":" and fold[max(start, i - 4):i] == "file":
                chars[i] = COLON
        fold = _fold("".join(chars))
    return "".join(chars)
