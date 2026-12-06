"""Seam P-B/P-E: the monotone access-group markers (``ctx_state/access-mode.json``, design 02 §3.6,
A02-L11) survive every path that deletes or overwrites files under ``ctx_state/``. Only ``access
reset-marker`` lowers them.

The paths, each held here or where named:

- ``digest.prune_state_dir`` (``state_retention_days``, default 30, run by the first ``initialize`` of a
  process per home, before the access decision): it removed every top-level ``*.json`` untouched for the
  retention, and set markers are never written again. Afterwards row 1 of the decision table (a Hermes
  without the core PR, for example after a rollback) gave the profile's own connection instead of
  ``off``, and ``ungoverned: auto`` went back to ``profile`` in a profile that serves governed servers.
- ``config.FactLedger`` writes ``ctx_state/<root>.json``: a session whose root id is ``access-mode``
  wrote its ledger over the markers file (and, with no markers set, created one that counts as both
  set: a profile cut off ctx by a session id).
- ``access.reset_markers``: called by ``access reset-marker`` only (held below).
- Error paths of ``access.raise_markers`` (unreadable file, full disk, busy lock): never lower a marker
  (``tests/test_access_pb_rules.py``, the marker tests from ``test_marker_files_of_unknown_form_count_as_set``
  to ``test_reset_lowers_only_the_named_marker_even_from_an_unreadable_file``).
- The access status files (``ctx_state/access/``, ``ctx_state/access-sessions.state``) and the outcome
  file (``ctx_state/checkpoint-status.state``) have their own names; the pruning keeps them (held below
  and in ``tests/test_settings_and_status.py::test_the_outcome_file_survives_state_pruning``).
"""

from __future__ import annotations

import ast
import os
import time
from pathlib import Path

import pytest
from fakes import access_host as ah

_PKG = ah.load_plugin("ctx_checkpoint_access_seam_marker_keep")
acc = ah.plugin_module(_PKG, "memory.access")
cfg = ah.plugin_module(_PKG, "memory.config")
dg = ah.plugin_module(_PKG, "memory.digest")
Provider = _PKG.CtxCheckpointMemoryProvider

DAYS = cfg.DEFAULT_STATE_RETENTION_DAYS


def _age(path: Path, days: float) -> None:
    stale = time.time() - days * 86400
    os.utime(path, (stale, stale))


def _markers(home: Path) -> Path:
    return home / acc.MARKERS_FILE


def test_the_pruning_keeps_the_markers(tmp_path):
    acc.raise_markers(str(tmp_path), restricted_seen=True, governed_seen=True)
    ledger = tmp_path / "ctx_state" / "old-root.json"
    ledger.write_text("{}", encoding="utf-8")
    _age(_markers(tmp_path), DAYS + 1)
    _age(ledger, DAYS + 1)

    removed = dg.prune_state_dir(str(tmp_path), DAYS)

    assert removed == 1 and not ledger.exists(), "the pruning still removes an old ledger"
    assert _markers(tmp_path).is_file()
    assert acc.read_markers(str(tmp_path)) == acc.Markers(restricted_seen=True, governed_seen=True)


@pytest.mark.parametrize("name", ["ACCESS-MODE.JSON", "Access-Mode.json"])
def test_the_pruning_keeps_the_markers_under_another_case(tmp_path, name):
    """A case-insensitive file system lists the file under the case it was created with."""
    state = tmp_path / "ctx_state"
    state.mkdir()
    path = state / name
    path.write_text('{"restricted_seen": true, "governed_seen": true}', encoding="utf-8")
    _age(path, DAYS + 1)
    assert dg.prune_state_dir(str(tmp_path), DAYS) == 0 and path.is_file()


def test_the_pruning_keeps_the_access_status_files(tmp_path):
    state = tmp_path / "ctx_state"
    (state / "access").mkdir(parents=True)
    kept = [
        state / "access" / "discord-111-members.json",
        state / "access-sessions.state",
        state / "access-mode.lock",
        state / "access.lock",
    ]
    for path in kept:
        path.write_text("{}", encoding="utf-8")
        _age(path, DAYS + 1)
    _age(state / "access", DAYS + 1)
    dg.prune_state_dir(str(tmp_path), DAYS)
    assert all(path.exists() for path in kept)


def test_row_one_stays_off_after_the_pruning(tmp_path):
    """Hermes without the core PR (rolled back after running with it): a profile that once served a
    restricted group stays off on every path without the argument."""
    home = str(tmp_path)
    acc.raise_markers(home, restricted_seen=True)
    init = {"platform": "discord", "agent_context": "primary", "hermes_home": home}
    settings = dict(acc.SETTINGS_DEFAULTS)
    assert acc.decide(init, None, None, settings, acc.read_markers(home), False).kind == "off"

    _age(_markers(tmp_path), DAYS + 1)
    dg.prune_state_dir(home, DAYS)

    assert acc.decide(init, None, None, settings, acc.read_markers(home), False).kind == "off"


def test_auto_stays_local_after_the_pruning(tmp_path):
    """``ungoverned: auto`` in a profile that served a governed server: cron stays off."""
    home = str(tmp_path)
    acc.raise_markers(home, governed_seen=True)
    init = {"platform": "cron", "agent_context": "cron", "hermes_home": home}
    settings = dict(acc.SETTINGS_DEFAULTS)
    assert acc.decide(init, None, None, settings, acc.read_markers(home), True).kind == "off"

    _age(_markers(tmp_path), DAYS + 1)
    dg.prune_state_dir(home, DAYS)

    assert acc.decide(init, None, None, settings, acc.read_markers(home), True).kind == "off"


def test_the_first_initialize_of_a_process_keeps_old_markers(monkeypatch, tmp_path, fake_ctx):
    """The real entrance: ``initialize`` prunes (once per process and home) before it decides. A
    messaging session on a Hermes without the core PR in a profile with ``restricted_seen`` is off,
    also when the markers file is older than the retention (without it, the profile's own key)."""
    fake_ctx.add_key(secret="ctx_profile_key_ops", tenant="t", home="t:ops")
    ah.install(monkeypatch, v8=False, secrets={"CTX_BASE_URL": fake_ctx.url, "CTX_KEY": "ctx_profile_key_ops"})
    home = tmp_path / "profiles" / "ops"
    home.mkdir(parents=True)
    (home / "config.yaml").write_text("memory:\n  ctx_checkpoint:\n    ungoverned: auto\n", encoding="utf-8")
    acc.raise_markers(str(home), restricted_seen=True)
    _age(_markers(home), DAYS + 1)

    provider = Provider(config={"transport": "rest", "memory": True})
    provider.initialize("s-old", hermes_home=str(home), platform="discord", agent_context="primary")

    assert acc.read_markers(str(home)).restricted_seen is True
    assert provider._decision is not None and provider._decision.kind == "off"
    assert provider._access_off and provider._client is None


@pytest.mark.parametrize("root", ["access-mode", "ACCESS-MODE", "Access-Mode"])
def test_a_session_named_like_the_markers_keeps_its_ledger_apart(tmp_path, root):
    home = str(tmp_path)
    ledger = cfg.FactLedger(home, root)
    ledger.add(["fact-key"])

    assert not _markers(tmp_path).exists(), "no session creates the markers file"
    assert acc.read_markers(home) == acc.Markers()
    assert ledger.path.name.casefold() != Path(acc.MARKERS_FILE).name.casefold()
    assert cfg.FactLedger(home, root).keys() == ["fact-key"], "the ledger is found again under its name"


def test_a_session_named_like_the_markers_leaves_set_markers_as_they_are(tmp_path):
    home = str(tmp_path)
    acc.raise_markers(home, restricted_seen=True)
    before = _markers(tmp_path).read_bytes()
    cfg.FactLedger(home, "access-mode").add(["fact-key"])
    assert _markers(tmp_path).read_bytes() == before


def test_the_markers_file_is_a_kept_state_file():
    path = Path(acc.MARKERS_FILE)
    assert path.parent.as_posix() == cfg.FACT_STATE_DIR and path.name in cfg.KEPT_STATE_FILES


def test_only_the_reset_marker_command_lowers_a_marker():
    """``reset_markers`` is called from ``access reset-marker`` only; nothing else writes the file."""
    calls: dict[str, list[str]] = {}
    for path in sorted(ah.PLUGIN_DIR.rglob("*.py")):
        if "tests" in path.relative_to(ah.PLUGIN_DIR).parts:
            continue
        tree = ast.parse(path.read_text(encoding="utf-8"))
        for node in ast.walk(tree):
            if isinstance(node, ast.Call):
                func = node.func
                name = func.attr if isinstance(func, ast.Attribute) else getattr(func, "id", "")
                if name in ("reset_markers", "_write_markers"):
                    calls.setdefault(name, []).append(path.relative_to(ah.PLUGIN_DIR).as_posix())
    assert calls.get("reset_markers") == ["memory/access_cli.py"]
    assert sorted(calls.get("_write_markers", [])) == ["memory/access.py", "memory/access.py"]
