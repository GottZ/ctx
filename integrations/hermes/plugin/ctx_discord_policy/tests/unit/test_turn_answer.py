"""A member's final answer: no attachment directive, host path or ping survives (``dsp.turn.answer``)."""

from __future__ import annotations

import re

import pytest

from dsp.turn.answer import member_answer

ASKER = "900000000000000500"
OTHER = "900000000000000501"

# What any extractor of Hermes' kind would look for, on the text as it leaves the plugin: a directive keyword
# followed by a colon (ASCII or a width variant), or an absolute path anchor followed by a path.
_DIRECTIVE_LEFT = re.compile(r"media\s*[:：﹕]", re.IGNORECASE)
_PATH_LEFT = re.compile(r"(?<![\w./\\])(?:~[\w.-]*[/\\／＼]|[/／][\w.-]+[/\\／＼]|[A-Za-z][:：][/\\／＼]|\\\\\w|file[:：])")


# Hermes' ``extract_local_files`` pattern (raw text, Unicode ``\w``), for the extensions used here.
_HERMES_BARE = re.compile(r"(?<![/:\w.])(?:~/|/|[A-Za-z]:[/\\])(?:[\w.\-]+[/\\])*[\w.\-]+\.(?:txt|md|pdf|png)\b",
                          re.IGNORECASE)


def clean_of(text: str) -> str:
    return member_answer(text, ASKER)


@pytest.mark.parametrize("text", [
    "MEDIA:/srv/project/notes.txt",
    "Here: MEDIA: /srv/project/notes.txt",
    "**MEDIA:/srv/project/notes.txt**",
    "_MEDIA:/srv/project/notes.txt_",
    "`MEDIA:/srv/project/notes.txt`",
    "MEDIA:`/srv/project/notes.txt`",
    'MEDIA:"/srv/my docs/notes.txt"',
    "media:/srv/project/notes.txt",
    "ＭＥＤＩＡ：/srv/project/notes.txt",
    "MEDİA:/srv/project/notes.txt",
    "ME\u200bDIA:/srv/project/notes.txt",
    "MEDIA:notes.txt",
    "MEDIA:./notes.txt",
    "MEDIA:../../etc/passwd.txt",
    "MEDIA:/Caddyfile",
    "MEDIA:/a.png MEDIA:/b.png\nMEDIA:/srv/c.pdf",
    "MEDIA:/a.pngMEDIA:/b.png",
    "The file is /srv/project/notes.txt.",
    "See **/srv/project/notes.txt** now",
    "See `/srv/project/notes.txt` now",
    "```\ncat /srv/project/notes.txt\n```",
    "~/docs/id.txt",
    "~root/.ssh/id_rsa",
    "C:\\Users\\op\\notes.txt",
    "C:/Users/op/notes.txt",
    "\\\\fileserver\\share\\notes.txt",
    "file:///srv/project/notes.txt",
    "FILE://localhost/srv/notes.txt",
    "／srv／project／notes.txt",
    "[link](/srv/project/notes.txt)",
    "> quoted from a linked message: MEDIA:/srv/project/notes.txt\n> and /srv/x/y.md",
    "https://example.com/?p=/etc/passwd.txt",
    "MEDIA:\n/srv/project/notes.txt",
    *(f"see {pre}/srv/project/notes.txt" for pre in ("\\", "\uff0e", "\uff0f", "\uff3c", "\u24d0", "\u00a1", "\u20ac",
                                                      "\u2215", "\u00b7", "\u3002", "\u200b", "\u00ad")),
])
def test_no_directive_or_host_path_leaves_a_members_answer(text):
    clean = clean_of(text)
    assert not _DIRECTIVE_LEFT.search(clean), clean
    assert not _PATH_LEFT.search(clean), clean
    assert not _HERMES_BARE.search(clean), clean              # Hermes' own bare-path pattern finds nothing
    assert clean_of(clean) == clean                     # idempotent


@pytest.mark.parametrize("text", [
    "Social media: it depends.",
    "See https://example.com/docs/guide.html for details.",
    "Use /policy and then Status.",
    "Open hours 24/7, and/or weekends; 1/2 of them.",
    "Relative paths like docs/notes.txt stay readable.",
    "Plain text without anything special.",
])
def test_ordinary_text_stays_as_it_is(text):
    assert clean_of(text) == text


def test_paths_stay_readable():
    assert clean_of("Edit /etc/nginx/nginx.conf") == "Edit \u2215etc\u2215nginx\u2215nginx.conf"
    assert clean_of("MEDIA:/srv/x.txt") == "MEDIA\u2236\u2215srv\u2215x.txt"


def test_mentions_are_defused_except_the_askers():
    text = f"<@{ASKER}> asked; <@{OTHER}> and <@!{OTHER}> and <@&900000000000000777>, @everyone, @here."
    clean = clean_of(text)
    assert f"<@{ASKER}>" in clean
    assert f"<@{OTHER}>" not in clean and f"<@!{OTHER}>" not in clean
    assert "<@&900000000000000777>" not in clean
    assert "@everyone" not in clean and "@here" not in clean
    assert clean_of(clean) == clean
