"""The rule for a member's answer written down plainly: which texts of a turn can be one answer. Every beginning is looked at, so
it costs the square of the texts; ``dsp.policy.hooks._Requests.gave`` gets to the same answer reading them once, and
``test_requests_of_a_turn.py`` holds the two together."""

from __future__ import annotations

from typing import Callable, Sequence


def gave(texts: Sequence[str], pieces: Sequence[str], answer: str, cleaners: Sequence[Callable[[str], str]]) -> bool:
    """``texts``: what came back in the turn since the last text that came back whole, of which the last ones, each cleaned, may be
    the answer; ``pieces``: those of a long answer, cleaned as one, with a new line where two meet without white space or as they are."""
    wanted = "".join(answer.split())
    if not wanted:
        return False
    whole = ""
    for piece in pieces:
        whole += ("" if not whole or whole[-1].isspace() or piece[:1].isspace() else "\n") + piece
    for clean in cleaners:
        cleaned = ["".join(clean(text).split()) for text in texts]
        if any("".join(cleaned[at:]) == wanted for at in range(len(texts))):
            return True
        if len(pieces) > 1 and wanted in ("".join(clean(whole).split()), "".join(clean("".join(pieces)).split())):
            return True
    return False
