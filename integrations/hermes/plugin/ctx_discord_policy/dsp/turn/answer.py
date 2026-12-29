"""What a member's answer may carry into Discord: no attachment directives, no host paths, no pings.

Hermes turns ``MEDIA:<path>`` directives and bare local paths in a final answer into uploads
(``gateway/platforms/base.py``). The member profile's ``gateway.strict: true`` limits uploads to folders Hermes
trusts, and those include the media caches of every profile (``_media_delivery_allowed_roots``). With the
plugin loaded, a member profile's ``transform_llm_output`` hook rewrites the final answer of a member's Discord
turn: directives lose their colon, host paths their separators (look-alike characters that no Unicode
normalisation turns back into ``/``, ``\\`` or ``:``), and user, role and mass mentions are defused, except a
mention of the member who asked. The text is matched on a per-character fold (NFKC, case folding, ignored format
characters), so width, case and invisible-character variants are caught too.

Without the plugin none of this applies; ``gateway.strict`` and the member profile's empty tool list remain.
"""

from __future__ import annotations

import re
import unicodedata

SLASH, BACKSLASH, COLON = "\u2215", "\u29f5", "\u2236"   # DIVISION SLASH, REVERSE SOLIDUS OPERATOR, RATIO
_ZWSP = "\u200b"
_IGNORED = "\x00"            # the fold's stand-in for a format character (zero-width, bidi, soft hyphen)

# ── text ─────────────────────────────────────────────────────────────────────────────────────────


def _fold(text: str) -> str:
    """One character per character: ASCII lower case of what NFKC and case folding make of it, so offsets
    stay those of ``text``. Format characters become ``\\x00`` (skipped by the patterns below)."""
    out = []
    for ch in text:
        if ch.isascii():
            out.append(ch.lower())
            continue
        if unicodedata.category(ch) == "Cf":
            out.append(_IGNORED)
            continue
        folded = unicodedata.normalize("NFKC", ch).casefold()
        out.append(folded[0] if folded and folded[0].isascii() else ch)
    return "".join(out)


_I = f"{_IGNORED}*"
# ``media`` + optional blanks + ``:``, with the white space after it. It is a directive when something follows that a
# path or a quoted path can start with (``_PATH_START``), or a word that contains a separator or an extension
# (``_WORD_MARK``); prose such as "social media: ..." stays as it is.
_DIRECTIVE = re.compile(rf"m{_I}e{_I}d{_I}i{_I}a{_I}[ \t]*(?P<colon>:)\s*")
_PATH_START = re.compile(r"[`\"'*_~/\\.]|[a-z]:|file:")
# The first separator or extension of a word (``path``), or where the word ends: white space or a quote.
_WORD_MARK = re.compile(r"(?P<path>[/\\]|\.[a-z0-9]{1,10}(?![a-z0-9]))|[\s`\"']")
# Where a host path starts (on the fold): ``file:`` URLs, UNC ``\\host``, drive ``x:\``/``x:/``, home ``~/`` or
# ``~user/``, and a ``/`` that is not inside a word, a number, a relative path or a URL's ``://``.
_ANCHOR = re.compile(
    r"(?<![a-z0-9+.\-])file:"
    r"|(?<![a-z0-9])\\\\(?=[^\s\\/])"
    r"|(?<![a-z0-9])[a-z]:[\\/]"
    r"|(?<![a-z0-9./\\])~[a-z0-9._\-]*[/\\]"
    r"|(?<![a-z0-9./\\:])/(?=[^\s/])"
    r"|(?<=:)/(?=[^\s/])(?<!://)")
_MENTION = re.compile(r"<@(!?)(\d+)>|<@&(\d+)>|@(everyone|here)\b", re.IGNORECASE)
# The same anchors on the raw text with Hermes' own predecessor class (``extract_local_files``:
# ``(?<![/:\w.])``, Unicode-aware): a character that folds to a letter, digit, dot or separator but is none of
# those for Hermes (a backslash, a full-width dot or slash, a circled letter) must not hide a path from us.
_RAW_ANCHOR = re.compile(r"(?<![/:\w.])(?:~[\w.\-]*[/\\]|/(?=[^\s/])|[A-Za-z]:[/\\]|\\\\(?=[^\s\\/]))")
_EXTENSION = re.compile(r"\.[a-z0-9]{1,10}(?![a-z0-9])")
_TOKEN_END = re.compile(r"\s")


def _token(fold: str, start: int) -> int:
    end = _TOKEN_END.search(fold, start)
    return end.start() if end is not None else len(fold)


def _looks_like_path(token: str) -> bool:
    """More than a slash command: a second separator, a drive/home/UNC/URL anchor, or an extension."""
    if not token.startswith("/"):
        return True
    body = token[1:]
    return "/" in body or "\\" in body or bool(_EXTENSION.search(body))


def _directive_colons(fold: str) -> list[int]:
    """Where the colons of the attachment directives are. Many directives can stand in one word: the word's next
    separator, extension or end is looked for once and kept for all of them, so the text is read once."""
    colons = []
    mark, is_path = -1, False       # the first _WORD_MARK at or after the last place looked at
    for match in _DIRECTIVE.finditer(fold):
        start = match.end()
        if not _PATH_START.match(fold, start):
            if mark < start:
                found = _WORD_MARK.search(fold, start)
                mark = found.start() if found is not None else len(fold)
                is_path = found is not None and found["path"] is not None
            if not is_path:
                continue
        colons.append(match.start("colon"))
    return colons


def neutralize_paths(text: str) -> str:
    """Directives lose their colon; host paths their separators. Idempotent. The work grows with the length of the
    text, whatever it consists of: it is folded once, and a word is rewritten once, from its first path on."""
    if not text:
        return text
    chars = list(text)
    folded = list(_fold(text))
    for i in _directive_colons("".join(folded)):
        chars[i] = folded[i] = COLON                # the look-alikes fold to themselves
    fold = "".join(folded)
    raw = "".join(chars)
    starts = sorted({m.start() for m in _ANCHOR.finditer(fold)} | {m.start() for m in _RAW_ANCHOR.finditer(raw)})
    done = 0                # the end of the last word rewritten: an anchor before it has nothing left to rewrite
    for start in starts:
        if start < done:
            continue
        while start > done and fold[start - 1] in "/\\":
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
        done = end
    return "".join(chars)


def neutralize_mentions(text: str, asker: str = "") -> str:
    """User, role and mass mentions defused (a zero-width space after the ``@``), except a mention of ``asker``."""
    if not text:
        return text

    def defuse(m: re.Match) -> str:
        if m.group(2) is not None:
            return m.group(0) if asker and m.group(2) == asker else f"<@{_ZWSP}{m.group(1)}{m.group(2)}>"
        if m.group(3) is not None:
            return f"<@{_ZWSP}&{m.group(3)}>"
        return f"@{_ZWSP}{m.group(4)}"

    return _MENTION.sub(defuse, text)


def member_answer(text: str, asker: str = "") -> str:
    """The final answer of a member's turn as it may reach Discord."""
    return neutralize_mentions(neutralize_paths(text), asker)
