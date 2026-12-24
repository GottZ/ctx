"""Session files under HERMES_HOME: discovery on the source, placement on the target (DESIGN §6.11, §10.6)."""

from __future__ import annotations

import hashlib
import os
from pathlib import Path

import pytest

from ctx_handover.engine import hermes_files as hf
from ctx_handover.engine.errors import PolicyDenied
from ctx_handover.engine.model import HermesPaths, Options
from ctx_handover.engine.policy import HERMES_FILE_KINDS, PolicyConfig, check_target_dest
from ctx_handover.tests.unit.B.support import (
    exec_spill,
    hook_spill,
    persist_tool_result,
    prune_original,
    spill_terminal_output,
    subagent_spill,
)


def _cfg(user_home: Path, hermes_home: Path, **kw) -> PolicyConfig:
    return PolicyConfig.from_options(
        Options(**kw),
        home=user_home,
        hermes_home=hermes_home,
        hermes_root=hermes_home,
        plugin_dir=hermes_home / "plugin-data" / "ctx_handover",
        case_insensitive=False,
        target_os="linux",
        document_cache=hermes_home / "cache" / "documents",
    )


@pytest.fixture
def produced(make_session, hermes_home, user_home, monkeypatch):
    """A session whose transcript names one session file of every kind, each written by the core's own writer of the
    Hermes under test, so a writer that changes its folder or its marker shows here (``written``: name of the case ->
    the file it wrote, found on disk, not in the marker)."""
    from gateway.session_ingress_media import capture_native_media

    b = make_session
    sid = b.create(cwd=str(user_home))
    written: dict[str, Path] = {}

    def made(case: str, content: bytes, call):
        before = set(hermes_home.rglob("*"))
        value = call()
        if value is not None:
            new = [p for p in hermes_home.rglob("*") if p not in before and p.is_file()]
            (written[case],) = [p for p in new if content in p.read_bytes()]
        return value

    spilled = made("tool result", b"A" * 5000, lambda: persist_tool_result("A" * 5000, "call_spill"))
    hooked = made("hook output", b"H" * 5000, lambda: hook_spill("H" * 5000, sid))
    image = user_home / "photo.png"
    image.write_bytes(b"\x89PNG\r\n\x1a\n" + bytes(range(200)))
    (ref,) = capture_native_media([str(image)])
    written["image"] = Path(ref["path"])  # v1.1.0 links it a second time under a short name; the row keeps this one
    b.user(sid, f"look at this\n[Image attached at: {ref['path']}]")
    results = [
        ("call_spill", "read_file", spilled),
        ("call_term", "terminal", made("terminal", b"tail_marker", lambda: spill_terminal_output(monkeypatch, sid))),
        ("call_exec", "execute_code", made("execute_code", b"E" * 200_000, lambda: exec_spill("E" * 200_000))),
        ("call_sub", "delegate_task", made("subagent", b"S " * 4000, lambda: subagent_spill("S " * 4000))),
        ("call_old", "read_file", made("shortened", b"P" * 5000, lambda: prune_original("P" * 5000, sid, "call_old"))),
    ]
    b.user(sid, f"and this\n\n{hooked}")
    for call_id, tool, result in results:
        if result is None:
            continue
        b.assistant(sid, "", tool_calls=[b.tool_call(tool, {"path": "/x"}, call_id=call_id)])
        b.tool(sid, call_id, result, name=tool)
    b.assistant(sid, "done")
    rows = b.db.get_messages(sid, include_inactive=True)
    return {"sid": sid, "rows": rows, "native": ref, "written": written}


def _kind_of(path: Path, hermes: HermesPaths) -> str:
    """The kind whose folder holds ``path``."""
    (kind,) = [k for k in hf.SESSION_FILE_KINDS if path.is_relative_to(hf.area_root(k, hermes))]
    return kind


def test_hermes_files_discover_markers(produced, hermes_home, user_home):
    """★ Every file the core wrote for this session is discovered, whatever folder and marker this Hermes uses.

    Hermes v1.1.0 saves cut hook output beside the tool results and names it with another sentence: before, the plugin
    read a path that ends in ``; open it with read_file``, found it in no folder and left the file out silently."""
    paths = HermesPaths(home=str(hermes_home), document_cache=str(hermes_home / "cache" / "documents"))
    rejected: list[tuple[str, str]] = []
    cfg = _cfg(user_home, hermes_home)
    found = hf.discover(produced["rows"], [produced["sid"]], paths, cfg, rejected=rejected)
    assert {f.source_path for f in found} == {str(p) for p in produced["written"].values()}
    assert rejected == []
    for f in found:
        assert f.kind == _kind_of(Path(f.source_path), paths) and f.kind in HERMES_FILE_KINDS
        assert f.size == Path(f.source_path).stat().st_size > 0
    by_path = {f.source_path: f for f in found}
    assert by_path[str(produced["written"]["tool result"])].kind == hf.SPILLOVER
    native = by_path[str(produced["written"]["image"])]
    assert (native.kind, native.rel) == (hf.NATIVE_INPUTS, f"{produced['native']['sha256']}/photo.png")
    hook = by_path[str(produced["written"]["hook output"])]
    in_session_folder = hook.kind == hf.HOOK_OUTPUTS
    assert in_session_folder or hook.kind == hf.SPILLOVER
    assert (hook.session_id == produced["sid"]) is in_session_folder
    refs = hf.references(produced["rows"], [produced["sid"]], paths)
    assert {r["source_path"] for r in refs} == set(by_path)


def _text_rows(*texts: str) -> list[dict]:
    return [{"role": "tool", "content": text} for text in texts]


def _file(path: Path, text: str = "x") -> Path:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text)
    return path


def test_hermes_files_both_hook_markers_on_any_hermes(hermes_home, user_home):
    """A session from before Hermes v1.1.0 keeps the old marker and folder on a machine that runs a newer one, and an
    imported one can bring the new marker to an older Hermes: both forms are read everywhere, also mid-line."""
    paths = HermesPaths(home=str(hermes_home), document_cache=str(hermes_home / "cache" / "documents"))
    old = _file(hermes_home / "hook_outputs" / "SID" / "old].txt")
    new = _file(hermes_home / "cache" / "spillover" / "new.txt")
    cut = _file(hermes_home / "cache" / "spillover" / "cut.txt")
    rows = _text_rows(
        f"[pre_tool_call output truncated — 5,000 chars; full content saved to {old}]\n--- head ---\nH",
        f"[hook output truncated — 5,000 chars; full content saved to {new}; open it with read_file]\n--- head ---\nH",
        f"text\n\n[cut from 9 chars; full content saved to {cut}; open it with read_file. Read that file first.]",
    )
    found = hf.discover(rows, [], paths, _cfg(user_home, hermes_home))
    assert [(f.kind, f.source_path) for f in found] == [
        (hf.HOOK_OUTPUTS, str(old)),
        (hf.SPILLOVER, str(new)),
        (hf.SPILLOVER, str(cut)),
    ]


@pytest.mark.parametrize("home", [".hermes", ".hermes/profiles/work"])
def test_hermes_files_pruned_originals_by_display_path(tmp_path, user_home, home):
    """The stub of a shortened result names its original with ``~``; so does the list under a compaction summary. The
    path is resolved against this Hermes home, not against whatever ``~`` is in this process, and only ``cache/pruned``
    of this very home counts."""
    hermes = tmp_path / "elsewhere" / home
    paths = HermesPaths(home=str(hermes), document_cache=str(hermes / "cache" / "documents"))
    area = hermes / "cache" / "pruned"
    first, second = _file(area / "S_20261224T000000Z_read_file_ab.txt"), _file(area / "S_20261224T000000Z_x_cd.json")
    foreign = _file(tmp_path / "elsewhere" / ".hermes" / "profiles" / "other" / "cache" / "pruned" / "n.txt")
    rows = _text_rows(
        f"[read_file] read /x — full result: ~/{home}/cache/pruned/{first.name}",
        "Summary.\n\nArchived tool output (exact originals; read_file a path to recover one):"
        f"\n- ~/{home}/cache/pruned/{second.name}",
        "[read_file] read /x — full result: ~/.hermes/profiles/other/cache/pruned/n.txt",
        f"ls: ~/{home}/cache/pruned/not-a-pointer.txt",
    )
    rejected: list[tuple[str, str]] = []
    found = hf.discover(rows, [], paths, _cfg(user_home, hermes), rejected=rejected)
    assert [(f.kind, f.source_path) for f in found] == [(hf.PRUNED, str(first)), (hf.PRUNED, str(second))]
    assert str(foreign) not in {f.source_path for f in found}


def test_hermes_files_an_original_names_the_file_behind_it(hermes_home, user_home):
    """A shortened result can have been the preview of a larger one: the row only names the original, the original
    names the full output. Both travel; a pair that names each other ends."""
    paths = HermesPaths(home=str(hermes_home), document_cache=str(hermes_home / "cache" / "documents"))
    full = _file(hermes_home / "cache" / "spillover" / "full.txt", "everything")
    pruned = hermes_home / "cache" / "pruned"
    a, b = pruned / "a.txt", pruned / "b.txt"
    _file(a, f"<persisted-output>\nFull output saved to: {full}\nPreview\n[x] — full result: {b}")
    _file(b, f"[y] — full result: {a}")
    found = hf.discover(_text_rows(f"[read_file] /x — full result: {a}"), [], paths, _cfg(user_home, hermes_home))
    assert {f.source_path for f in found} == {str(a), str(b), str(full)}


def test_hermes_files_a_marked_file_outside_every_folder_is_named(hermes_home, user_home, tmp_path):
    """★ A marker that names a file of the Hermes home outside the folder of its kind — what a folder Hermes moves
    looks like from here — is reported as left behind, never dropped silently, and never carried."""
    paths = HermesPaths(home=str(hermes_home), document_cache=str(hermes_home / "cache" / "documents"))
    moved = _file(hermes_home / "cache" / "new-folder" / "n.txt")
    secret = _file(hermes_home / "auth.json")
    outside = _file(tmp_path / "outside.txt")
    rows = _text_rows(
        f"[hook output truncated — 9 chars; full content saved to {moved}; open it with read_file]",
        f"Full output saved to: {secret}",
        f"Full output saved to: {outside}",
        f"Full output saved to: {hermes_home}/../x",
    )
    rejected: list[tuple[str, str]] = []
    assert hf.discover(rows, [], paths, _cfg(user_home, hermes_home), rejected=rejected) == []
    assert rejected == [(str(moved), "hermes"), (str(secret), "hermes")]


def test_hermes_files_discover_policy(produced, hermes_home, user_home):
    """Oversize, symlinked and out-of-area references are not carried; the reasons are reported."""
    paths = HermesPaths(home=str(hermes_home), document_cache=str(hermes_home / "cache" / "documents"))
    rejected: list[tuple[str, str]] = []
    small = _cfg(user_home, hermes_home, max_hermes_file_bytes=10)
    assert hf.discover(produced["rows"], [produced["sid"]], paths, small, rejected=rejected) == []
    assert {reason for _, reason in rejected} == {"size"}
    spill_dir = hermes_home / "cache" / "spillover"
    secret = user_home / "secret.txt"
    secret.write_text("s")
    os.symlink(secret, spill_dir / "link.txt")
    rows = [
        {"role": "tool", "content": f"Full output saved to: {spill_dir / 'link.txt'}"},
        {"role": "tool", "content": "Full output saved to: /etc/passwd"},
        {"role": "tool", "content": f"Full output saved to: {spill_dir / 'missing.txt'}"},
    ]
    rejected = []
    assert hf.discover(rows, [], paths, _cfg(user_home, hermes_home), rejected=rejected) == []
    assert sorted(reason for _, reason in rejected) == ["missing", "symlink"]


def test_hermes_files_target_placement_ignores_peer_rel(tmp_path, user_home):
    """★ A peer ``rel`` like ``../../.bashrc`` cannot choose the directory: placement uses kind + basename only,
    and the result passes the target policy for that kind [SEC 2.3].

    Mutant: ``placement`` joins the peer's ``rel`` under the area root instead of its basename.
    """
    target_home = tmp_path / "t-home"
    target = HermesPaths(home=str(target_home), document_cache=str(target_home / "cache" / "documents"))
    cfg = _cfg(user_home, target_home)
    sha = hashlib.sha256(b"img").hexdigest()
    cases = [
        ({"kind": "spillover", "rel": "../../.bashrc"}, target_home / "cache" / "spillover" / ".bashrc"),
        ({"kind": "hook_outputs", "rel": "../../../etc/cron.d/x"}, target_home / "hook_outputs" / "NEWSID" / "x"),
        (
            {"kind": "native_inputs", "rel": "../../../../.ssh/authorized_keys"},
            target_home / "cache" / "documents" / "native-inputs" / sha / "authorized_keys",
        ),
        ({"kind": "spillover", "rel": "..\\..\\evil.txt"}, target_home / "cache" / "spillover" / "evil.txt"),
    ]
    for ref, expected in cases:
        placed = hf.placement(ref, sha, target, "NEWSID")
        assert placed == expected, ref
        assert ".." not in placed.parts
        assert check_target_dest(placed, cfg, recorded=False, local_choice=False, hermes_file_kind=ref["kind"]).allowed
    for bad in (
        {"kind": "spillover", "rel": ".."},
        {"kind": "spillover", "rel": ""},
        {"kind": "config", "rel": "config.yaml"},
    ):
        with pytest.raises(PolicyDenied):
            hf.placement(bad, sha, target, "NEWSID")


def test_hermes_files_native_input_dir_is_content_hash(tmp_path):
    home = tmp_path / "h"
    target = HermesPaths(home=str(home), document_cache=str(home / "cache" / "documents"))
    data = b"received bytes"
    sha = hashlib.sha256(data).hexdigest()
    placed = hf.target_path("native_inputs", "pic.png", sha, target, "S")
    assert placed == home / "cache" / "documents" / "native-inputs" / sha / "pic.png"
    with pytest.raises(PolicyDenied):
        hf.target_path("native_inputs", "pic.png", "not-a-hash", target, "S")
    with pytest.raises(PolicyDenied):
        hf.target_path("native_inputs", "pic.png", sha.upper(), target, "S")
