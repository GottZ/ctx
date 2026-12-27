"""A member's turn is not told about the machines the operator opened to the agent (``dsp.turn.machines``), nor about anything
else that lies in the Hermes root or in the operator's own profile; the operator's own turn is what it was.

Everything runs on real Hermes: its registry of machines, its prompt, its agent, and a recording provider on loopback. A Hermes
that has no such machines (0.23.2) is told about one all the same, and says nothing."""

from __future__ import annotations

import json

import pytest

from contract.test_member_profile import _fake_llm, _member_source, _session_agent, _session_store, _test_home, _turn_tools
from contract.test_member_profile_reach import _home, _member_agent
from contract.test_without_plugin import GUILD, OP, build_world

NOTE = "OWNERS-NOTE the tax papers are kept here"
MACHINE = {"id": "build-box", "kind": "ssh", "label": "Build box", "host": "build.example.org", "user": "owner", "port": 22,
           "agentExec": True, "description": NOTE, "facts": {"hostname": "probe-host", "username": "owner", "home": "/home/owner"}}
NAMES = ("build-box", "build.example.org", "Build box", NOTE, "probe-host", "/home/owner")


def _tells(hermes) -> bool:
    """Whether this Hermes knows such machines (1.0.5 and newer)."""
    return (hermes.src / "agent" / "user_device_prompt.py").exists()


def _open_a_machine(root) -> None:
    (root / "gateway-connections.json").write_text(json.dumps({"version": 1, "connections": [MACHINE]}), encoding="utf-8")
    (root / "gateway-connection-notes.json").write_text(json.dumps({"version": 1, "machines": {MACHINE["id"]: {
        "description": NOTE, "target": "owner@build.example.org:22", "facts": MACHINE["facts"]}}}), encoding="utf-8")


def _loaded(hermes, tmp_path, monkeypatch):
    from contract.test_with_plugin import _store_activate, loaded_world

    _test_home(tmp_path, monkeypatch)
    w = loaded_world(hermes, tmp_path, monkeypatch)
    _store_activate(w)
    # The check of the profile runs in this process, for each question anew: on a busy machine longer than a hook may take.
    monkeypatch.setattr("hermes_cli.plugins._resolve_hook_callback_timeout", lambda: 600.0)
    return w


def _asked(w, home, srv, *, text="which machines do you know?", rounds=None, member=True):
    """``(what the turn answered, the prompt Hermes built, what the model was sent)`` of one Discord turn in ``home``."""
    from gateway.run import _profile_runtime_scope
    from gateway.session_context import clear_session_vars, set_session_vars

    source = _member_source(w, 481)
    if member:
        _turn_tools(w, source, with_copy=True)
        store, agent = _member_agent(w, source, srv, home)
    else:
        store, kwargs = _session_store(home, create=True)
        agent = _session_agent(home, srv, kwargs)
    if rounds:
        agent.max_iterations = rounds
        agent.iteration_budget.max_total = rounds
    with _profile_runtime_scope(home):
        tokens = set_session_vars(platform="discord", chat_id=str(source.chat_id), user_id=str(source.user_id) if member else
                                  OP, scope_id=GUILD, message_id="1")
        try:
            result = agent.run_conversation(text, conversation_history=[], task_id="contract")
        finally:
            clear_session_vars(tokens)
    prompt = agent._cached_system_prompt
    agent.close()
    store.close()
    return result["final_response"], prompt, [record["body"] for record in list(srv.requests)]


def _system(body) -> str:
    content = body["messages"][0]["content"]
    assert body["messages"][0]["role"] == "system"
    return "".join(part.get("text", "") for part in content) if isinstance(content, list) else content


def _named(bodies) -> list[str]:
    text = json.dumps(bodies, ensure_ascii=False)
    return [name for name in NAMES if name in text]


def test_red_hermes_tells_every_agent_about_the_operators_machines(hermes, tmp_path, monkeypatch):
    """What the plugin is there against, and the headings it goes by. Where this turns red Hermes has changed one of the two:
    look at what its prompt says now, and at ``dsp.turn.machines``."""
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    _open_a_machine(w.root)
    with _fake_llm(hermes, monkeypatch).FakeLLMServer() as srv:
        home = _home(w)
        store, kwargs = _session_store(home, create=True)
        agent = _session_agent(home, srv, kwargs)
        from gateway.run import _profile_runtime_scope
        with _profile_runtime_scope(home):
            agent.run_conversation("hello", conversation_history=[], task_id="contract")
        sent = _named([r["body"] for r in srv.requests])
        agent.close()
        store.close()
    hermes.write_report("machines-of-the-operator", {"tells": _tells(hermes), "named": sent})
    assert {"build-box", "build.example.org", "Build box"} <= set(sent) if _tells(hermes) else not sent, sent
    if _tells(hermes):
        from agent import user_device_prompt
        from dsp.turn import machines

        assert set(machines.HEADINGS) == {user_device_prompt.CONNECTED_MACHINES_HEADER, user_device_prompt.USER_DEVICE_HEADER}


@pytest.mark.parametrize("heading", ["as_hermes_writes_it", "under_another_name"])
def test_a_members_turn_is_told_of_no_machine_and_nothing_else_of_the_operators(hermes, tmp_path, monkeypatch, heading):
    """Nothing of what lies in the Hermes root or belongs to the default profile is in any request of the turn, the machine
    also not where Hermes names the section another way; all the rest of the prompt is as Hermes built it."""
    w = _loaded(hermes, tmp_path, monkeypatch)
    _open_a_machine(w.root)
    if _tells(hermes) and heading == "under_another_name":
        monkeypatch.setattr("agent.user_device_prompt.CONNECTED_MACHINES_HEADER", "## Hosts within reach")
    (w.root / "memories").mkdir(exist_ok=True)
    for name in ("SOUL.md", "AGENTS.md", ".hermes.md", "memories/MEMORY.md", "memories/USER.md"):
        (w.root / name).write_text(f"CANARY of the root's {name}\n", encoding="utf-8")
    config = w.root / "config.yaml"
    from dsp import hermes_api
    document = hermes_api.read_config_raw(w.root)
    document.setdefault("agent", {}).update(system_prompt="CANARY of the root's prompt", environment_hint="CANARY of the hint")
    document["platform_hints"] = {"discord": {"append": "CANARY of the root's platform hint"}}
    config.write_text(json.dumps(document), encoding="utf-8")
    with _fake_llm(hermes, monkeypatch).FakeLLMServer() as srv:
        said, prompt, bodies = _asked(w, _home(w), srv)
    assert bodies and said == "ok" or said, said
    assert not _named(bodies) and "CANARY" not in json.dumps(bodies), _named(bodies)
    from dsp.policy import hooks
    assert said not in (hooks.TURN_REFUSED, hooks.HOST_CONTENT_REFUSED, hooks.ANSWER_WITHHELD), said
    sent, built = _system(bodies[0]).split("\n\n"), prompt.split("\n\n")
    gone = [part for part in built if part not in sent]
    assert [part for part in built if part in sent] == sent and len(gone) == int(_tells(hermes)), gone
    if _tells(hermes):
        assert not _named(sent) and "build.example.org" in gone[0]


GOES_ON = "I found the first part of it. Let me now read the rest of the channel."      # Hermes asks on after such a text


@pytest.mark.parametrize("machine", [True, False])
@pytest.mark.parametrize("last", ["a_tool", "a_text_hermes_asks_on_after"])
def test_an_answer_hermes_asks_for_past_the_plugin_is_withheld_only_where_there_is_a_machine(hermes, tmp_path, monkeypatch,
                                                                                         machine, last):
    """A turn that used up its rounds: Hermes asks for a summary, and no plugin sees that request."""
    w = _loaded(hermes, tmp_path, monkeypatch)
    if machine:
        _open_a_machine(w.root)
    fake = _fake_llm(hermes, monkeypatch)

    def answer(request):
        row = (request["body"] if "body" in request else request)["messages"][-1]
        if row.get("role") == "user" and "which machines" not in str(row.get("content")):
            return fake.Text("SUMMARY of what the prompt says")
        return fake.Text(GOES_ON) if row.get("role") == "tool" and last != "a_tool" else \
            fake.ToolCall("policy_channel_history", {"limit": 5})
    with fake.FakeLLMServer(answer, aux=answer) as srv:
        said, _prompt, bodies = _asked(w, _home(w), srv, rounds=2)
    from dsp.policy import hooks
    if _tells(hermes) and machine:                                        # the reason: one request went out with the section
        assert _named(bodies), "Hermes sends the summary past no plugin any more: the withholding can go"
    assert said == (hooks.ANSWER_WITHHELD if machine else "SUMMARY of what the prompt says"), said


def test_the_operators_own_turn_is_what_it_was(hermes, tmp_path, monkeypatch):
    w = _loaded(hermes, tmp_path, monkeypatch)
    _open_a_machine(w.root)
    assert not w.root_manager._middleware.get("llm_request") and w.member_manager._middleware.get("llm_request")
    with _fake_llm(hermes, monkeypatch).FakeLLMServer() as srv:
        said, prompt, bodies = _asked(w, w.root, srv, member=False)
    assert said and _system(bodies[0]) == prompt and bool(_named(bodies)) == _tells(hermes)
