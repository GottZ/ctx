"""Handover file between two homes that never paired and hold no handover key (README "Without a connection").

Both homes are fresh: no pairing, no ``CTX_HANDOVER_IDENTITY_KEY``, no ``identity_pubkey`` in the ledger. Home A runs
``hermes handover export`` and home B ``hermes handover import`` as CLI processes of a real ``hermes`` with the plugin
installed, the way a user without a connection between the two machines does it.

Checked: an export with ``--dry-run`` leaves the profile without a key; the export creates this profile's key (public
key in the ledger, ``CTX_HANDOVER_IDENTITY_KEY`` in the ``.env``), names its fingerprint and signs the file with it, so
the file verifies against that key; on B, which knows no key, a plain import is refused as unverified and
``--trust-unsigned`` imports the session, marked as from an unverified handover file, without creating a key on B."""

from __future__ import annotations

import json

from ctx_handover.engine import bundle, crypto
from ctx_handover.engine.model import Role
from ctx_handover.tests.integration._int2_helpers import hermes_cli, histories, install_plugin
from ctx_handover.tests.integration.conftest import builder


def _no_key(home) -> bool:
    """Neither half of a key: no public key in the ledger, no ``CTX_HANDOVER_IDENTITY_KEY`` in the profile ``.env``."""
    env = home.hermes_home / ".env"
    in_env = env.exists() and crypto.IDENTITY_ENV in env.read_text(encoding="utf-8")
    return home.ledger().meta_get(crypto.META_PUBKEY) is None and not in_env


def _last_json(res) -> dict:
    lines = [line for line in res.stdout.splitlines() if line.startswith("{")]
    assert lines, (res.returncode, res.stdout[-2000:], res.stderr[-2000:])
    return json.loads(lines[-1])


def test_int_export_and_import_in_homes_without_a_key(homes):
    server, laptop = homes
    for home in (server, laptop):
        assert _no_key(home)  # never paired
        install_plugin(home, settings={"refine": "off"})
    proj = server.home / "proj"
    proj.mkdir()
    (proj / "notes.txt").write_text("first line\n", encoding="utf-8")
    b = builder(server)
    sid = b.create(title="No key", cwd=str(proj))
    b.turns(sid, 2)
    source_histories = histories(server.db(), sid)
    out = server.root / "nokey.ctxh.tar"

    dry = hermes_cli(server, "handover", "export", str(out), "--session", sid, "--dry-run", "--yes", "--json")
    assert dry.returncode == 0, (dry.stdout[-2000:], dry.stderr[-2000:])
    assert not out.exists()
    assert _no_key(server)  # a dry run writes no key

    res = hermes_cli(server, "handover", "export", str(out), "--session", sid, "--yes", "--json")
    reply = _last_json(res)
    assert res.returncode == 0 and reply["ok"] is True, (reply, res.stderr[-2000:])
    assert out.is_file()
    pubkey = server.ledger().meta_get(crypto.META_PUBKEY)
    assert pubkey, "the export did not create this profile's key"
    assert crypto.IDENTITY_ENV in (server.hermes_home / ".env").read_text(encoding="utf-8")
    assert f"the export created one ({crypto.fingerprint_of(pubkey)})" in reply["text"], reply["text"]
    manifest, verified = bundle.read_manifest(out, trusted_pubkeys={pubkey})
    assert verified and manifest["exporter"]["pubkey"] == pubkey

    refused = hermes_cli(laptop, "handover", "import", str(out), "--yes", "--json")
    answer = _last_json(refused)
    assert refused.returncode != 0 and answer["ok"] is False, answer
    assert answer["error"]["code"] == "unauthorized" and "--trust-unsigned" in answer["text"], answer

    res = hermes_cli(laptop, "handover", "import", str(out), "--trust-unsigned", "--yes", "--json")
    reply = _last_json(res)
    assert res.returncode == 0 and reply["ok"] is True, (reply, res.stderr[-2000:])
    new_sid = reply["target_session"]["id"]
    assert histories(laptop.db(), new_sid) == source_histories
    assert (laptop.home / "hermes-handover" / "proj" / "notes.txt").read_text(encoding="utf-8") == "first line\n"
    origin = [e["data"] for e in laptop.ledger().events(reply["job_id"], Role.CONDUCTOR) if e["kind"] == "origin"]
    assert origin and origin[0]["origin"].startswith("unverified handover file"), origin
    assert _no_key(laptop)  # an import creates no key
