"""Seam P-D/P-E/P-C: the operator sees per group whether the base-block hook delivered the group's text
and, when not, why — in the binding's status file next to the binding's own state, which the group
binding (P-C) keeps writing without dropping it. Never a block's content, never a key. The hook writes
it on a thread of its own, after its answer (display only; the answer never waits for it)."""

from __future__ import annotations

import asyncio
import time

import pytest
from fakes import access_host as ah

_PKG = ah.load_plugin("ctx_checkpoint_access_seam_base_status")
bb = ah.plugin_module(_PKG, "memory.base_blocks")
st = ah.plugin_module(_PKG, "memory.status")
cli = ah.plugin_module(_PKG, "memory.access_cli")
_nar = ah.plugin_module(_PKG, "memory.narrowing")

K, M = "t:d111-k", "t:d111-members"
MEMBER_KEY = "ctx_member_111_status_secret"
LABEL = "hermes:discord:111:members"
SECRET_TEXT = "the house rules say: be kind"


@pytest.fixture
def world(fake_ctx, monkeypatch, _isolated_hermes_home):
    bb.reset_state()
    _nar.reset_proofs()
    home = _isolated_hermes_home
    (home / "config.yaml").write_text("platform_toolsets:\n  discord: [web]\n", encoding="utf-8")
    fake_ctx.add_key(secret=MEMBER_KEY, tenant="t", home=M, allowed=(K,), scope_narrowing="required", label=LABEL)
    ids = {
        "one": fake_ctx.add_block(K, "House rules", SECRET_TEXT),
        "two": fake_ctx.add_block(K, "FAQ", "Ask in #help."),
        "mine": fake_ctx.add_block(M, "Member chatter", "said by a member"),
    }
    host = ah.install(monkeypatch, v8=True, secrets={"CTX_BASE_URL": fake_ctx.url, "CTX_KEY_111_MEMBERS": MEMBER_KEY})
    yield fake_ctx, host, ids, home
    bb.reset_state()
    _nar.reset_proofs()


def _fields(ids, *names, **extra):
    own = {"key": "CTX_KEY_111_MEMBERS", "tenant": "t", "read": [K], "write": M, **extra}
    own["base_blocks"] = [ids.get(name, name) for name in names]
    return {"ctx_checkpoint": own}


def _call(fields, **overrides):
    kwargs = ah.hook_kwargs(fields=fields, **overrides)
    return asyncio.run(ah.ainvoke_hook_callback(bb.on_access_group_fields, timeout=30.0, **kwargs))


def _base(home, group="members"):
    """The group's base-block entry of the binding (discord, 111, members), once the hook wrote it."""
    deadline = time.monotonic() + 5.0
    while True:
        rows = [
            r
            for r in st.read_access(str(home))
            if (r["platform"], r["scope_id"], r["profile"]) == ("discord", "111", "members")
        ]
        entry = ((rows[0].get("base_blocks") or {}).get(group)) if rows else None
        if entry is not None or time.monotonic() > deadline:
            return entry or {}
        time.sleep(0.02)


def _files(home):
    return "\n".join(p.read_text(encoding="utf-8") for p in (home / "ctx_state").rglob("*") if p.is_file())


def test_a_delivered_text_is_recorded_with_its_skipped_blocks_and_no_content(world, capsys):
    _fake, _host, ids, home = world
    outcome = _call(_fields(ids, "one", "two", "gone-block-id", "mine"))
    assert outcome.answered and SECRET_TEXT in outcome.result["prompt"]
    entry = _base(home)
    assert entry.get("state") == "delivered" and entry.get("loaded") == 2
    assert entry.get("skipped") == {"gone-block-id": "not_found", ids["mine"]: "not_found"}
    assert SECRET_TEXT not in _files(home) and MEMBER_KEY not in _files(home)
    assert cli.run_access(["status"], hermes_home=str(home)) == 0
    out = capsys.readouterr().out
    assert "base blocks of members: delivered, 2 loaded" in out and "gone-block-id (not_found)" in out


def test_a_broken_rule_is_named_as_the_reason(world):
    fake, _host, ids, home = world
    fake.keys[MEMBER_KEY].label = "hermes:discord:999:members"
    outcome = _call(_fields(ids, "one"))
    assert outcome.answered and outcome.result is None
    entry = _base(home)
    assert entry.get("state", "").startswith("not delivered:"), entry
    assert f"E4: expected label {LABEL}" in entry["state"], "the rule with the value it expected"


def test_a_broken_field_is_named_without_a_request(world):
    fake, _host, ids, home = world
    outcome = _call({"ctx_checkpoint": {**_fields(ids, "one")["ctx_checkpoint"], "key": "CTX_KEY"}})
    assert outcome.answered and outcome.result is None
    entry = _base(home)
    assert entry.get("state", "").startswith("not delivered: field key"), entry
    assert fake.count() == 0


def test_a_transient_failure_is_recorded_as_unavailable(world, monkeypatch):
    fake, _host, ids, home = world
    fake.latency["manage:get"] = 2.0
    (home / "config.yaml").write_text(
        "platform_toolsets:\n  discord: [web]\nmemory:\n  ctx_checkpoint:\n    base_timeout_s: 1\n", encoding="utf-8"
    )
    outcome = _call(_fields(ids, "one"))
    assert not outcome.answered
    entry = _base(home)
    assert entry.get("state", "").startswith("unavailable:"), entry


def test_the_binding_s_state_and_the_base_blocks_keep_each_other(world):
    _fake, _host, ids, home = world
    bound = {
        "state": "bound",
        "rules": {},
        "key_digest": "0123456789abcdef",
        "tenant_slug": "t",
        "read": [K],
        "write": M,
    }
    st.record_access(str(home), "discord", "111", "members", bound)
    _call(_fields(ids, "one"))
    assert _base(home).get("state") == "delivered"
    st.record_access(str(home), "discord", "111", "members", {**bound, "state": "off: E4"})
    (row,) = st.read_access(str(home))
    assert row["state"] == "off: E4" and row["base_blocks"]["members"]["state"] == "delivered"


def _until(predicate, timeout=5.0):
    deadline = time.monotonic() + timeout
    while not predicate() and time.monotonic() < deadline:
        time.sleep(0.02)
    return predicate()


def _groups(home):
    rows = [
        r
        for r in st.read_access(str(home))
        if (r["platform"], r["scope_id"], r["profile"]) == ("discord", "111", "members")
    ]
    return dict(rows[0].get("base_blocks") or {}) if rows else {}


def test_a_group_whose_base_blocks_were_taken_away_keeps_no_stale_entry(world):
    _fake, _host, ids, home = world
    _call(_fields(ids, "one"))
    assert _base(home).get("state") == "delivered"
    assert _call(_fields(ids, "one", enabled=False)).result is None
    assert _until(lambda: "members" not in _groups(home)), _groups(home)
    _call(_fields(ids, "one"))
    assert _until(lambda: "members" in _groups(home))
    assert _call(_fields(ids)).result is None  # no base blocks any more
    assert _until(lambda: "members" not in _groups(home)), _groups(home)


def test_a_second_group_with_the_same_fields_is_recorded_from_the_cache(world):
    fake, _host, ids, home = world
    assert _call(_fields(ids, "one")).answered
    assert _base(home).get("state") == "delivered"
    fake.reset_counters()
    outcome = _call(_fields(ids, "one"), group="helpers")
    assert outcome.answered and outcome.result and fake.count() == 0, "a cache hit"
    assert _until(lambda: (_groups(home).get("helpers") or {}).get("state") == "delivered"), _groups(home)
