"""The fourth review round of the group binding (GottZ/ctx#596), an independent review's F1 and F1b: the
session state a checkpoint and a digest keep between calls belongs to the binding that wrote it. The fact
ledger holds the dedupe keys of the facts a session root stored (SHA-256 prefixes of each fact's text and
title); they ride in every chain head and manifest as ``fact_hashes`` and decide which facts are stored
again. The digest state holds a root's segment counter and the fingerprints of the exchanges already
digested; the segment is in each digest's title and metadata, the fingerprints decide what is digested.
Both were kept per profile home and session root, in the instance and in ``ctx_state/<root>.json`` and
``<root>.digest.json``: a binding of another access group with the same root, or the profile's connection,
wrote one group's fact keys and digest count through its own client into its own scope, and skipped what
the other group had stored or digested.

Each test builds that sequence with real provider instances over REST against the fake ctx server (the
P-C world): the same instance initialized again for another binding with the same session, and a next
instance of the same profile home (the state on disk). The profile's connection keeps its files, their
names and their form."""

from __future__ import annotations

import json
import os
import re
import time

import pytest
import test_access_pc_binding as pc
import test_access_review_r4a as r4a
from fakes import access_host as ah

pytestmark = pytest.mark.access_cluster("P-C")

world = pc.world  # the P-C world: fake ctx, host with the core PR's surface, a profile home
_cfg = ah.plugin_module(pc._PKG, "memory.config")
_dg = ah.plugin_module(pc._PKG, "memory.digest")

ROOT = "s-1"
PROFILE_HOME_SCOPE = "t:main"  # the profile key's home scope in the P-C world
PROFILE_KEY_R4E = "ctx_profile_r4e"  # a profile key that reads neither group's write scope
A_FACT = (
    "We decided that the alpha migration of the billing database ships on Friday, after the ops team has "
    "verified the nightly backup and the restore drill on the staging cluster."
)
B_FACT = (
    "The moderators agreed that new members get the read-only role for the first week, and that the welcome "
    "channel is cleaned every Monday by the moderation bot."
)
C_FACT = (
    "The release checklist now requires a second reviewer for every schema change, and the on-call rota "
    "moves to a two-week rhythm starting next month."
)
INSTANCES = ("same-instance", "next-instance")


def _conv(*facts: str) -> list[dict]:
    out: list[dict] = []
    for i, fact in enumerate(facts):
        out += [
            {"role": "user", "content": f"What did we settle in round {i}?"},
            {"role": "assistant", "content": fact},
        ]
    return out


def _fact_hashes_in(fake, scope: str) -> set[str]:
    """Every ``fact_hashes`` entry of the chain heads and manifests in ``scope``."""
    out: set[str] = set()
    for block in fake.blocks.values():
        if block["scope"] == scope:
            out.update((block.get("metadata") or {}).get("fact_hashes") or [])
    return out


def _facts_in(fake, scope: str, fact: str) -> list[str]:
    """The ids of the fact blocks (``learnings``) in ``scope`` that hold ``fact``."""
    return [
        block_id
        for block_id, block in fake.blocks.items()
        if block["scope"] == scope and str(block.get("category")) == "learnings" and fact[:40] in str(block["content"])
    ]


def _digests_in(fake, scope: str, tag: str) -> list[dict]:
    return [
        b
        for b in fake.blocks.values()
        if b["scope"] == scope and str(b.get("category")) == "agent-briefing" and f"{tag} line" in str(b["content"])
    ]


def _checkpoint(provider, *facts: str) -> None:
    provider.on_pre_compress(_conv(*facts), require_checkpoint=True)
    pc._settle(provider)


def _fresh(**config):
    """The next instance of the profile home as a next process builds it: it knows only what ``ctx_state/``
    holds, and every ``whoami`` is asked again (no proof the process remembered)."""
    pc._nar.reset_proofs()
    return pc.Provider(config={"transport": "rest", "memory": True, **config})


def _mods(provider, home, instance: str):
    """The binding of group mods for session ``s-1``: the same instance initialized again, or the next
    instance of the profile home (:func:`_fresh`)."""
    target = provider if instance == "same-instance" else _fresh()
    r4a._reinit_mods(target, home)
    return target


def _ops(home):
    provider = r4a._ops(home)
    assert provider._active and provider._group is not None, provider._access_off
    return provider


def _profile(provider, home):
    """The profile's connection of an operator session (``cli``: local, so ``ungoverned: auto`` admits it
    also after a governed group ran in the home) for session ``s-1``."""
    target = provider or _fresh()
    target.initialize(ROOT, hermes_home=str(home), platform="cli", agent_context="primary", **ah.v5_kwargs())
    assert target._active and target._group is None, target._access_off
    return target


def _state_dir(home):
    return home / _cfg.FACT_STATE_DIR


def _old_ledger(home, keys: list[str]) -> None:
    """A fact ledger of the profile's connection as every version before writes it."""
    path = _state_dir(home) / f"{ROOT}.json"
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps({"root": ROOT, "keys": keys, "pending": [], "updated": 1.0}), encoding="utf-8")


# -- F1: the fact keys of one group never reach the scope of another binding of the same root -------


@pytest.mark.parametrize("instance", INSTANCES)
def test_the_fact_keys_of_one_group_never_reach_the_scope_of_the_next_binding_of_the_same_root(world, instance):
    """Group ops checkpoints a fact; group mods is bound for the same session and checkpoints another one.
    The head and manifest mods writes into its scope name only mods' facts."""
    fake, host, home = world
    provider = _ops(home)
    _checkpoint(provider, A_FACT)
    a_keys = set(_cfg.fact_keys(A_FACT))
    assert a_keys <= _fact_hashes_in(fake, pc.A_OPS), "precondition: ops wrote its fact keys into its own scope"
    r4a._add_mods(fake, host)
    mods = _mods(provider, home, instance)
    _checkpoint(mods, B_FACT)
    mods_hashes = _fact_hashes_in(fake, r4a.A_MODS)
    assert set(_cfg.fact_keys(B_FACT)) <= mods_hashes, "precondition: mods wrote its own chain"
    leaked = a_keys & mods_hashes
    assert not leaked, f"fact keys of group ops reached group mods' scope {r4a.A_MODS}: {sorted(leaked)}"


# -- F1b: a fact one group stored is not skipped for another binding of the same root ----------------


@pytest.mark.parametrize("instance", INSTANCES)
def test_a_fact_one_group_stored_is_stored_for_the_next_binding_of_the_same_root(world, instance):
    """The same fact in the next binding's checkpoint is stored in that binding's scope: ops' store in its
    own scope is no store for mods."""
    fake, host, home = world
    provider = _ops(home)
    _checkpoint(provider, A_FACT)
    assert _facts_in(fake, pc.A_OPS, A_FACT), "precondition: ops stored the fact in its own scope"
    r4a._add_mods(fake, host)
    mods = _mods(provider, home, instance)
    _checkpoint(mods, A_FACT)
    assert _facts_in(fake, r4a.A_MODS, A_FACT), "the fact was never stored in mods' scope"


# -- the profile's connection and a group of the same home never share a ledger ----------------------


@pytest.mark.parametrize("before", ("file-of-an-older-version", "same-instance-before"))
def test_a_group_never_reads_the_ledger_of_the_profile_connection(world, before):
    """The profile's connection stored fact B for the session (a ledger an older version left on disk, or
    the same instance bound to the profile's connection before). A group bound for that session neither
    names B's keys in its chain nor skips B."""
    fake, _host, home = world
    provider = None
    if before == "file-of-an-older-version":
        _old_ledger(home, _cfg.fact_keys(B_FACT))
    else:
        provider = _profile(None, home)
        _checkpoint(provider, B_FACT)
        assert _facts_in(fake, PROFILE_HOME_SCOPE, B_FACT), "precondition: the profile's connection stored B"
    if provider is None:
        provider = _ops(home)
    else:
        provider.initialize(
            ROOT,
            hermes_home=str(home),
            platform="discord",
            agent_context="primary",
            **ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=pc.OPS_FIELDS),
        )
        assert provider._active and provider._group is not None, provider._access_off
    _checkpoint(provider, A_FACT)
    assert set(_cfg.fact_keys(A_FACT)) <= _fact_hashes_in(fake, pc.A_OPS), "precondition: ops wrote its chain"
    leaked = set(_cfg.fact_keys(B_FACT)) & _fact_hashes_in(fake, pc.A_OPS)
    assert not leaked, f"the profile connection's fact keys reached group ops' scope: {sorted(leaked)}"
    _checkpoint(provider, B_FACT)
    assert _facts_in(fake, pc.A_OPS, B_FACT), "fact B was skipped for group ops, it is in no scope ops writes"


@pytest.mark.parametrize("instance", INSTANCES)
def test_the_profile_connection_never_reads_or_extends_the_ledger_of_a_group(world, instance):
    """Group ops stored fact A for the session; the profile's connection is bound for it next. Its chain
    names none of ops' keys, it stores A in its own scope, and its ledger on disk holds no key of ops.

    The profile key here does not read ops' write scope: a key that does finds ops' chain head by its
    own grant and continues it (``fact_hashes`` included) — what ctx lets that key read, not what the
    plugin keeps."""
    fake, host, home = world
    fake.add_key(secret=PROFILE_KEY_R4E, tenant="t", home=PROFILE_HOME_SCOPE, allowed=(pc.A_K, pc.B_K))
    host.secrets.set_base({**host.secrets.var.get(), "CTX_KEY": PROFILE_KEY_R4E})
    provider = _ops(home)
    _checkpoint(provider, A_FACT)
    assert _facts_in(fake, pc.A_OPS, A_FACT), "precondition: ops stored the fact in its own scope"
    profile = _profile(provider if instance == "same-instance" else None, home)
    _checkpoint(profile, B_FACT)
    a_keys = set(_cfg.fact_keys(A_FACT))
    assert set(_cfg.fact_keys(B_FACT)) <= _fact_hashes_in(fake, PROFILE_HOME_SCOPE), "precondition: profile chain"
    leaked = a_keys & _fact_hashes_in(fake, PROFILE_HOME_SCOPE)
    assert not leaked, f"group ops' fact keys reached the profile's scope: {sorted(leaked)}"
    on_disk = json.loads((_state_dir(home) / f"{ROOT}.json").read_text(encoding="utf-8"))
    assert on_disk["keys"] == _cfg.fact_keys(B_FACT), f"the profile's ledger holds keys of group ops: {on_disk}"
    _checkpoint(profile, A_FACT)
    assert _facts_in(fake, PROFILE_HOME_SCOPE, A_FACT), "fact A was skipped for the profile's connection"


@pytest.mark.parametrize("again", ("next-instance", "same-instance-after-another-group"))
def test_a_binding_built_again_for_the_same_group_keeps_its_ledger(world, again):
    """Guard: the ledger is the binding's, not the instance's. The same group, key and server bound again (a
    restart of the gateway, or the same instance after another group's binding) skips the fact its group
    stored. Without the transcript chain (``checkpoint_chain: false``) the ledger is the only dedupe: no
    chain head lists the fact's keys."""
    fake, host, home = world
    v5 = ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=pc.OPS_FIELDS)

    def ops(provider=None):
        provider = provider or _fresh(checkpoint_chain=False)
        provider.initialize(ROOT, hermes_home=str(home), platform="discord", agent_context="primary", **v5)
        assert provider._active and provider._group is not None, provider._access_off
        return provider

    def facts(provider, *texts):
        provider.on_pre_compress(_conv(*texts))
        pc._settle(provider)

    first = ops()
    facts(first, A_FACT)
    assert len(_facts_in(fake, pc.A_OPS, A_FACT)) == 1, "precondition: ops stored the fact"
    if again == "next-instance":
        provider = ops()
    else:
        r4a._add_mods(fake, host)
        r4a._reinit_mods(first, home)
        provider = ops(first)
    facts(provider, A_FACT, C_FACT)
    assert _facts_in(fake, pc.A_OPS, C_FACT), "precondition: the new fact is stored"
    assert len(_facts_in(fake, pc.A_OPS, A_FACT)) == 1, "the same group stored its fact a second time"


def test_the_profile_connection_keeps_its_ledger_file_and_its_form(world, monkeypatch):
    """Guard: without access groups (a Hermes without the core PR) the ledger an older version wrote is
    read under its name, a fact it lists is skipped and its keys ride in the head, and the file keeps its
    name and form; no other ledger file is made."""
    fake, _host, home = world
    ah.install(monkeypatch, v8=False, secrets={"CTX_KEY": pc.PROFILE_KEY, "CTX_BASE_URL": fake.url})
    b_keys = _cfg.fact_keys(B_FACT)
    _old_ledger(home, b_keys)
    provider = _fresh()
    provider.initialize(ROOT, hermes_home=str(home), platform="discord", agent_context="primary")
    assert provider._active and provider._group is None
    _checkpoint(provider, B_FACT, A_FACT)
    assert _facts_in(fake, PROFILE_HOME_SCOPE, A_FACT) and not _facts_in(fake, PROFILE_HOME_SCOPE, B_FACT)
    assert set(b_keys) | set(_cfg.fact_keys(A_FACT)) <= _fact_hashes_in(fake, PROFILE_HOME_SCOPE)
    raw = json.loads((_state_dir(home) / f"{ROOT}.json").read_text(encoding="utf-8"))
    assert list(raw) == ["root", "keys", "pending", "updated"], raw
    assert raw["root"] == ROOT and raw["keys"] == b_keys + _cfg.fact_keys(A_FACT) and raw["pending"] == []
    ledgers = sorted(p.name for p in _state_dir(home).iterdir() if p.name.startswith(ROOT))
    assert ledgers == [f"{ROOT}.json"], ledgers


# -- the digest state: what one group digested is neither counted nor skipped for another binding -----


@pytest.mark.parametrize("instance", INSTANCES)
def test_the_next_binding_of_the_same_root_digests_the_exchanges_another_group_digested(world, instance):
    """Group ops digests twelve exchanges at its session end; group mods is bound for the same session and
    is handed the same exchanges at its session end. They are digested into mods' scope, as its first
    segment."""
    fake, host, home = world
    provider = _ops(home)
    provider.on_session_end(pc._messages(12, tag="dx"))
    pc._settle(provider)
    assert _digests_in(fake, pc.A_OPS, "dx"), "precondition: ops digested the exchanges into its own scope"
    r4a._add_mods(fake, host)
    mods = _mods(provider, home, instance)
    mods.on_session_end(pc._messages(12, tag="dx"))
    pc._settle(mods)
    digests = _digests_in(fake, r4a.A_MODS, "dx")
    assert digests, "the exchanges ops digested were skipped for mods, they are in no scope mods writes"
    assert [d["metadata"].get("segment") for d in digests] == [1], [d["metadata"] for d in digests]


@pytest.mark.parametrize("instance", INSTANCES)
def test_the_digest_segments_of_one_group_are_not_counted_for_the_next_binding_of_the_same_root(world, instance):
    """Group ops digests its exchanges twice; mods, bound for the same session next, digests its own. Its
    first digest is segment 1 in title and metadata: how many digests ops made is not written to mods."""
    fake, host, home = world
    provider = _ops(home)
    provider.on_session_end(pc._messages(12, tag="ox"))
    provider.on_session_end(pc._messages(12, tag="oy"))
    pc._settle(provider)
    assert [d["metadata"]["segment"] for d in _digests_in(fake, pc.A_OPS, "oy")] == [2], "precondition"
    r4a._add_mods(fake, host)
    mods = _mods(provider, home, instance)
    mods.on_session_end(pc._messages(12, tag="mx"))
    pc._settle(mods)
    digests = _digests_in(fake, r4a.A_MODS, "mx")
    assert len(digests) == 1, "precondition: mods digested its exchanges"
    assert digests[0]["metadata"]["segment"] == 1 and " seg 001 " in digests[0]["title"], (
        f"group ops' digest count reached mods' scope: {digests[0]['title']!r} {digests[0]['metadata']}"
    )


# -- a digest never takes the title of another binding's digest in the same scope ---------------------
# ctx upserts a block on (category, title, scope) (go/internal/store/blocks.go, ON CONFLICT): a digest
# whose title another binding's digest of the same root already has in that scope replaces it. Two
# bindings write into one scope when the operator rotates a group's key or two groups share a write
# scope; each counts its own segments from 1, so the title must name the binding.


def _rotate_ops_key(fake, host):
    """The operator gives group ops a new key (``access provision --replace``): same home scope and grants."""
    fake.add_key(secret="ctx_ops_a_rotated_r4e", tenant="t", home=pc.A_OPS, allowed=(pc.A_K,), write_scopes=(pc.A_K,))
    host.secrets.set_base({**host.secrets.var.get(), "CTX_KEY_111_OPS": "ctx_ops_a_rotated_r4e"})


def _leads_on_the_ops_scope(fake, host, provider, home):
    """A second group of server 111 whose key writes into ops' write scope, bound on the same instance."""
    fake.add_key(secret="ctx_leads_r4e", tenant="t", home=pc.A_OPS, allowed=(pc.A_K,), write_scopes=(pc.A_K,))
    host.secrets.set_base({**host.secrets.var.get(), "CTX_KEY_111_LEADS": "ctx_leads_r4e"})
    fields = {"key": "CTX_KEY_111_LEADS", "read": [pc.A_K], "write": pc.A_OPS}
    provider.initialize(
        ROOT,
        hermes_home=str(home),
        platform="discord",
        agent_context="primary",
        **ah.v5_kwargs(scope_id="111", group="leads", group_restricted=False, fields=fields),
    )
    return provider


@pytest.mark.parametrize("second", ("rotated-key-next-instance", "another-group-same-write-scope"))
def test_a_digest_never_takes_the_title_of_a_digest_another_binding_wrote_into_the_same_scope(world, second):
    fake, host, home = world
    provider = _ops(home)
    provider.on_session_end(pc._messages(12, tag="ox"))
    pc._settle(provider)
    assert len(_digests_in(fake, pc.A_OPS, "ox")) == 1, "precondition: ops digested into its scope"
    if second == "rotated-key-next-instance":
        _rotate_ops_key(fake, host)
        other = _ops(home)
    else:
        other = _leads_on_the_ops_scope(fake, host, provider, home)
    assert other._active and other._group is not None, other._access_off
    other.on_session_end(pc._messages(12, tag="oy"))
    pc._settle(other)
    assert len(_digests_in(fake, pc.A_OPS, "oy")) == 1, "precondition: the second binding digested into the scope"
    titles = [b["title"] for b in fake.blocks.values() if b["scope"] == pc.A_OPS and b["category"] == "agent-briefing"]
    assert len(titles) == len(set(titles)), f"ctx would replace one digest with the other: {titles}"


def test_the_profile_connection_keeps_its_digest_state_file(world, monkeypatch):
    """Guard: without access groups the digest state an older version wrote is read under its name: the
    exchanges it lists are not digested again and the segments count on; no other digest file is made."""
    fake, _host, home = world
    ah.install(monkeypatch, v8=False, secrets={"CTX_KEY": pc.PROFILE_KEY, "CTX_BASE_URL": fake.url})
    seen = pc._messages(12, tag="px")
    path = _state_dir(home) / f"{ROOT}.digest.json"
    path.parent.mkdir(parents=True, exist_ok=True)
    fps = [_dg.message_fp(m) for m in seen]
    old = {"root": ROOT, "segment": 3, "last_digest_ts": 1.0, "since_ts": 1.0, "fps": fps, "updated": 1.0}
    path.write_text(json.dumps(old), encoding="utf-8")
    provider = _fresh()
    provider.initialize(ROOT, hermes_home=str(home), platform="discord", agent_context="primary")
    provider.on_session_end(seen + pc._messages(12, tag="py"))
    pc._settle(provider)
    digests = _digests_in(fake, PROFILE_HOME_SCOPE, "py")
    assert [d["metadata"]["segment"] for d in digests] == [4], [d["metadata"] for d in digests]
    assert re.fullmatch(rf"Session digest {ROOT} seg 004 \d{{4}}-\d{{2}}-\d{{2}}", digests[0]["title"]), digests[0]
    assert not _digests_in(fake, PROFILE_HOME_SCOPE, "px"), "exchanges the old state lists were digested again"
    raw = json.loads(path.read_text(encoding="utf-8"))
    assert raw["segment"] == 4 and set(fps) <= set(raw["fps"])
    files = sorted(p.name for p in _state_dir(home).iterdir() if p.name.startswith(ROOT))
    assert files == [f"{ROOT}.digest.json"], files


# -- the state pruning finds the files of every binding and removes nothing else ----------------------


def test_the_state_pruning_removes_the_session_state_of_a_group_binding_and_nothing_else(world):
    """Guard: ``state_retention_days`` removes the ledger and digest state a group binding wrote once they
    are old, as it does the profile's; the markers, the checkpoint status and the binding's status folder
    stay."""
    fake, _host, home = world
    provider = _ops(home)
    _checkpoint(provider, A_FACT)
    provider.on_session_end(pc._messages(12, tag="gx"))
    pc._settle(provider)
    assert _digests_in(fake, pc.A_OPS, "gx"), "precondition: ops digested"
    state = _state_dir(home)
    session = {p.name for p in state.iterdir() if p.name.startswith(ROOT)}
    assert any(n.endswith(".digest.json") for n in session) and any(not n.endswith(".digest.json") for n in session), (
        f"precondition: the binding wrote a ledger and a digest state: {sorted(session)}"
    )
    old = time.time() - 40 * 86400
    for entry in state.iterdir():
        os.utime(entry, (old, old))
    others = {p.name for p in state.iterdir()} - session
    assert _cfg.MARKERS_FILE_NAME in others, "precondition: the markers are on disk"
    removed = _dg.prune_state_dir(str(home), 30)
    left = {p.name for p in state.iterdir()}
    assert removed == len(session) and left == others, (sorted(session), sorted(left))
