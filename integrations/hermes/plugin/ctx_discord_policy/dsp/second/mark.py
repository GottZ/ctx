"""How a message says at the relay whose it is.

Hermes' proxy mode hands over a text and a session id, nothing about the message or its sender; Hermes joins texts on the
way (two quick messages, a sender's name in front) and one session can be a thread many people write in. So the front's
``pre_gateway_dispatch``, which sees each message with its sender, adds a mark to the text it lets through: what the relay
has to know, signed with the profile's key. Whatever Hermes makes of the text, the marks of the messages in it arrive with
it, and nobody is taken for somebody else because a text looks alike. The relay takes the marks out again, so neither the
model nor anybody in Discord sees one. A turn whose text carries none passed no check of the front and gets no answer.

The mark also says what was attached to the message (:mod:`.attachments`): the front took it off, and the relay may hand on
nothing it was not told of here.

A mark is one word without spaces, ``@`` or brackets Hermes reads. One that is not signed with the key is text like any
other: a member may type one, it says nothing.
"""

from __future__ import annotations

import base64
import binascii
import hashlib
import hmac
import json
import re
import secrets
from dataclasses import dataclass
from typing import Any, Iterable

from .attachments import File

# At most the one space add() puts before it: a run of them before what might be a mark would cost its length squared.
_MARK = re.compile(r" ?\u27e6dsp\.([A-Za-z0-9_-]+)\.([0-9a-f]{64})\u27e7")
_FIELDS = ("message", "user", "guild", "channel")


@dataclass(frozen=True)
class Mark:
    message: str                    # Discord's id of the message; "" where it has none
    user: str                       # who wrote it
    guild: str                      # "" in a direct message
    channel: str                    # the channel, of a thread its parent
    once: str                       # tells every mark from every other
    files: tuple[File, ...] = ()    # what was attached


def _signed(key: str, body: str) -> str:
    return hmac.new(key.encode(), b"ctx_discord_policy mark " + body.encode(), hashlib.sha256).hexdigest()


def add(text: str, key: str, *, message: Any, user: Any, guild: Any, channel: Any, files: Iterable[File] = ()) -> str:
    said: list[Any] = [str(value or "") for value in (message, user, guild, channel)] + [secrets.token_hex(8)]
    said += [[file.said() for file in files]]
    body = base64.urlsafe_b64encode(json.dumps(said, separators=(",", ":")).encode()).decode().rstrip("=")
    return f"{text} \u27e6dsp.{body}.{_signed(key, body)}\u27e7"


def take(text: str, key: str) -> tuple[str, list[Mark]]:
    """``text`` without the marks signed with ``key``, and these in the order they stand in."""
    found: list[Mark] = []

    def out(match: re.Match) -> str:
        if not hmac.compare_digest(match[2], _signed(key, match[1])):
            return match[0]
        try:
            said = json.loads(base64.urlsafe_b64decode(match[1] + "=" * (-len(match[1]) % 4)))
            *plain, once, files = said if len(said) > 5 else [*said, []]        # five: from before there were files in it
            found.append(Mark(*map(str, plain), str(once), tuple(map(File.heard, files))))
        except (ValueError, TypeError, binascii.Error):         # signed, and written by another version
            return match[0]
        return ""

    return _MARK.sub(out, text), found
