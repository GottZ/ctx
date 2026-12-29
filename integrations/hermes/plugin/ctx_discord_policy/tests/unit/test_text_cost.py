"""What the plugin does with a text a member or the model wrote costs time that grows with the length of the text and
not faster, whatever the text consists of: the answer (``transform_llm_output``), the message and what Hermes joins to
it (``pre_gateway_dispatch``, ``pre_llm_call``), and what the listener and the history tool quote. Hermes gives a hook a
time limit and then goes on without it for a while, for every member of the profile, so the time one text takes is
everyone's. Hermes' own parser of references is measured by the contract suite."""

from __future__ import annotations

from types import SimpleNamespace

import pytest
from fakes import text_cost

from dsp import tools
from dsp.discord_side import hydrate, listener
from dsp.policy import hooks
from dsp.prompts import assemble
from dsp.turn import answer

ID = "900000000000000500"


def _event(text):
    return SimpleNamespace(text=text, channel_context=text, reply_to_text=text, media_filenames=[text],
                           media_urls=[text], source=SimpleNamespace(user_name=text))


def _message(text):
    author = SimpleNamespace(id=int(ID), display_name=text)
    return SimpleNamespace(id=int(ID) + 1, content=text, author=author, mentions=(), reference=None,
                           attachments=[SimpleNamespace(filename=text)])


READERS = {
    "answer: directives and host paths": answer.neutralize_paths,
    "answer: pings": lambda text: answer.neutralize_mentions(text, ID),
    "input: references in every text of a message": lambda text: hooks.host_content(_event(text), None),
    "input: a turn's text": lambda text: hooks.references([hooks._flat([{"text": text}])]),
    "input: the command": lambda text: hooks.command(SimpleNamespace(text=text)),
    "input: a command's name": hooks._slug,
    "input: the sender's name": hooks.display_names,
    "listener: what a message points at": lambda text: (
        hydrate.wants_hydration(text), hydrate.PERMALINK_RE.findall(text), hydrate.CHANNEL_MENTION_RE.findall(text),
        listener.addressed(SimpleNamespace(application_id=ID), ID, _message(text))),
    "listener: a message of the history": lambda text: hydrate.history_record(_message(text)),
    "tool: a message of the history": lambda text: tools._entry({"id": ID, "author": text, "text": text}),
}


@pytest.mark.parametrize("piece", text_cost.PIECES, ids=ascii)
@pytest.mark.parametrize("reader", READERS)
def test_a_text_costs_time_that_grows_with_its_length(reader, piece):
    assert text_cost.linear(READERS[reader], piece)


def test_a_servers_guidance_costs_time_that_grows_with_its_length():
    """The server's managers write it, and it is put together anew for every turn: here every field is another one."""
    def assembled(text):
        return assemble({"guild_prompt_max_chars": len(text)}, {"prompts": {"guild": text}}, lane="public",
                        mode="direct", capability="[Capability lane: member]", budget=None)

    def fields(length):
        return "".join(f"{{{n}}}" for n in range(length))[:length]

    assert len(assembled(fields(1000)).unknown_placeholders) > 200
    assert text_cost.growth(assembled, fields, length=12000) <= text_cost.LINE


def test_the_measurement_tells_quadratic_work_from_linear():
    """The guard itself: a scan of the rest of the text at every character is found, one pass is not."""
    assert not text_cost.linear(lambda text: sum(text.count("a", i) for i in range(len(text))), "a")
    assert text_cost.linear(lambda text: sum(1 for ch in text if ch == "a"), "a")
