"""Seam P-C/P-D/P-E: what only shows (status files for ``hermes memory status`` and ``access status``)
neither changes nor breaks a decision, a binding or the base-block hook's answer.

The writers P-E hung into those paths: ``status.record_session_without_access`` in the provider's access
decision (``_decide_access``), ``status.record_access`` through ``_record_access_state`` in the decision and
the group binding, and ``status.record_base_blocks`` through ``base_blocks._report`` in the hook. Each is
held here with the faults a profile home can have (a file where the folder or file belongs, a full disk) and
with the writer raising outright: the session gets what it gets with a healthy disk, nothing more, nothing
less, and ``initialize`` returns.
"""

from __future__ import annotations

import asyncio

import pytest
from fakes import access_host as ah

_PKG = ah.load_plugin("ctx_checkpoint_access_seam_display")
_prov = ah.plugin_module(_PKG, "memory.provider")
st = ah.plugin_module(_PKG, "memory.status")
bb = ah.plugin_module(_PKG, "memory.base_blocks")
_nar = ah.plugin_module(_PKG, "memory.narrowing")
Provider = _PKG.CtxCheckpointMemoryProvider

PROFILE_KEY = "ctx_profile_key_display"
K, M = "t:d111-k", "t:d111-members"
MEMBER_KEY = "ctx_member_111_display"
LABEL = "hermes:discord:111:members"
MEMBER_FIELDS = {"key": "CTX_KEY_111_MEMBERS", "tenant": "t", "read": [K], "write": M}
WRONG_KEY = "ctx_member_111_display_wrong_label"
# A group whose proof fails (E4: the key's label names another profile) and one whose fields fail
# before any proof (a read scope outside the tenant): both are off with a state for the operator.
BINDINGS = {
    "bound": MEMBER_FIELDS,
    "off at the proof": {**MEMBER_FIELDS, "key": "CTX_KEY_111_WRONG"},
    "off at the fields": {**MEMBER_FIELDS, "tenant": "other"},
}


def _full_disk(*_args, **_kwargs):
    raise OSError(28, "No space left on device")


def _raise(*_args, **_kwargs):
    raise RuntimeError("a display writer failed")


def _state(provider) -> tuple:
    decision = provider._decision
    group = provider._group
    return (
        decision.kind if decision is not None else None,
        decision.reason if decision is not None else None,
        provider._access_off,
        provider._active,
        provider._client is not None,
        None if group is None else (group.read, group.write),
    )


# -- the access decision: a messaging session that serves no access group --------------------------


@pytest.fixture
def plain(fake_ctx, monkeypatch, tmp_path):
    """A Hermes without the core PR, a Discord session on the profile's own connection."""
    fake_ctx.add_key(secret=PROFILE_KEY, tenant="t", home="t:ops")
    ah.install(monkeypatch, v8=False, secrets={"CTX_BASE_URL": fake_ctx.url, "CTX_KEY": PROFILE_KEY})
    _nar.reset_proofs()

    def make(name: str):
        home = tmp_path / "profiles" / name
        home.mkdir(parents=True)
        (home / "config.yaml").write_text("memory:\n  ctx_checkpoint:\n    ungoverned: auto\n", encoding="utf-8")
        return home

    yield make
    _nar.reset_proofs()


def _plain_session(home):
    provider = Provider(config={"transport": "rest", "memory": True})
    provider.initialize("s-display", hermes_home=str(home), platform="discord", agent_context="primary")
    return provider


def test_a_healthy_disk_records_the_session_and_connects(plain):
    home = plain("healthy")
    provider = _plain_session(home)
    assert _state(provider)[:5] == ("profile", provider._decision.reason, "", True, True)
    assert st.read_sessions_without_access(str(home)).get("discord", {}).get("profile")


@pytest.mark.parametrize("fault", ["writer raises", "full disk", "file is a folder", "lock is a folder"])
def test_a_failing_session_record_changes_nothing_of_the_decision(plain, monkeypatch, fault):
    expected = _state(_plain_session(plain("healthy")))
    home = plain("faulty")
    state = home / "ctx_state"
    if fault == "writer raises":
        monkeypatch.setattr(st, "record_session_without_access", _raise)
    elif fault == "full disk":
        monkeypatch.setattr(st, "_write_json_file", _full_disk)
    elif fault == "file is a folder":
        (state / st.ACCESS_SESSIONS_FILE).mkdir(parents=True)
    else:
        (state / st.ACCESS_LOCK_FILE).mkdir(parents=True)

    provider = _plain_session(home)  # returns: the display does not break initialize

    assert _state(provider) == expected
    if fault in ("full disk", "file is a folder"):
        assert not st.read_sessions_without_access(str(home)), "nothing was recorded"


# -- the group binding: its state for the operator ---------------------------------------------------


@pytest.fixture
def member(fake_ctx, monkeypatch, tmp_path):
    fake_ctx.add_key(secret=MEMBER_KEY, tenant="t", home=M, allowed=(K,), scope_narrowing="required", label=LABEL)
    fake_ctx.add_key(
        secret=WRONG_KEY, tenant="t", home=M, allowed=(K,), scope_narrowing="required", label=LABEL + "-else"
    )
    secrets = {"CTX_BASE_URL": fake_ctx.url, "CTX_KEY_111_MEMBERS": MEMBER_KEY, "CTX_KEY_111_WRONG": WRONG_KEY}
    ah.install(monkeypatch, v8=True, secrets=secrets)
    _nar.reset_proofs()

    def make(name: str):
        home = tmp_path / name / "profiles" / "members"  # the profile is "members" (E4's label)
        home.mkdir(parents=True)
        (home / "config.yaml").write_text("platform_toolsets:\n  discord: [web]\n", encoding="utf-8")
        return home

    yield make
    _nar.reset_proofs()


def _member_session(home, fields=MEMBER_FIELDS):
    provider = Provider(config={"transport": "rest", "memory": True})
    provider.initialize(
        "s-member",
        hermes_home=str(home),
        platform="discord",
        agent_context="primary",
        **ah.v5_kwargs(scope_id="111", group="members", group_restricted=True, fields=fields),
    )
    return provider


@pytest.mark.parametrize("binding", sorted(BINDINGS))
@pytest.mark.parametrize("fault", ["writer raises", "full disk", "folder is a file"])
def test_a_failing_binding_record_changes_nothing_of_the_binding(member, monkeypatch, binding, fault):
    fields = BINDINGS[binding]
    healthy = member("healthy")
    expected = _state(_member_session(healthy, fields))
    assert (expected[0], bool(expected[2])) == {
        "bound": ("group", False),
        "off at the proof": ("group", True),
        "off at the fields": ("off", True),
    }[binding]
    assert st.read_access(str(healthy)), "a healthy disk records the binding's state"
    home = member("faulty")
    if fault == "writer raises":
        monkeypatch.setattr(st, "record_access", _raise)
    elif fault == "full disk":
        monkeypatch.setattr(st, "_write_json_file", _full_disk)
    else:
        (home / "ctx_state").mkdir()
        (home / "ctx_state" / st.ACCESS_DIR).write_text("a file where the folder belongs", encoding="utf-8")

    assert _state(_member_session(home, fields)) == expected


# -- the base-block hook: its outcome for the operator ------------------------------------------------


@pytest.fixture
def world(fake_ctx, monkeypatch, _isolated_hermes_home):
    bb.reset_state()
    _nar.reset_proofs()
    home = _isolated_hermes_home
    (home / "config.yaml").write_text("platform_toolsets:\n  discord: [web]\n", encoding="utf-8")
    fake_ctx.add_key(secret=MEMBER_KEY, tenant="t", home=M, allowed=(K,), scope_narrowing="required", label=LABEL)
    block = fake_ctx.add_block(K, "House rules", "be kind")
    ah.install(monkeypatch, v8=True, secrets={"CTX_BASE_URL": fake_ctx.url, "CTX_KEY_111_MEMBERS": MEMBER_KEY})
    yield {"ctx_checkpoint": {**MEMBER_FIELDS, "base_blocks": [block]}}
    bb.reset_state()
    _nar.reset_proofs()


def _call(fields):
    kwargs = ah.hook_kwargs(fields=fields)
    return asyncio.run(ah.ainvoke_hook_callback(bb.on_access_group_fields, timeout=30.0, **kwargs))


class _NoThread:
    def submit(self, *_args, **_kwargs):
        raise RuntimeError("can't start new thread")

    def shutdown(self, *_args, **_kwargs):
        return None


@pytest.mark.parametrize("fault", ["writer raises", "full disk", "no reports thread"])
def test_a_failing_base_block_record_changes_nothing_of_the_answer(world, monkeypatch, fault):
    expected = _call(world)
    assert expected.answered and "be kind" in expected.result["prompt"]
    bb.reset_state()
    _nar.reset_proofs()
    if fault == "writer raises":
        monkeypatch.setattr(st, "record_base_blocks", _raise)
    elif fault == "full disk":
        monkeypatch.setattr(st, "_write_json_file", _full_disk)
    else:
        monkeypatch.setattr(bb, "_REPORTS", _NoThread())

    outcome = _call(world)

    assert (outcome.answered, outcome.result, outcome.error) == (True, expected.result, None)
