"""4.2.6 against Hermes: every file of a member profile's home Hermes opens while it prepares and runs a routed
Discord turn is one the look bounds in kind, size and link (#738 point 1, as a class).

The review of 4.2.5 found five files Hermes reads whole in such a turn that the look did not bound
(``models_dev_cache.json``, ``cache/prompt_cache_routes.json``, ``cache/local_endpoint_probes.json``,
``cache/image_token_costs.json``, ``bot-desktop/lease.json``; on 0.23.2 also ``cache/tool_discovery_cache.json``): a
FIFO at any of them held the turn while the check passed. 4.2.5's own test recorded only the files Hermes opened in a
home with six files in it, and Hermes opens ``models_dev_cache.json`` only where it exists. Here a fresh Hermes process
prepares a member's turn and runs it against a local stand-in for the model (``turn_probe.py``) while every file it
opens for reading, every path it asks about (``os.stat``, ``os.lstat``, ``os.access``: ``exists()``, ``is_file()``),
every folder it lists and every SQLite database it opens under the member home is recorded; a candidate file is then
put at every place it asked about and found nothing, and the turn runs again, until no new place is asked about. Each
file opened on the way must be one the look lists (``hermes_api.home_paths``), and the look must name a FIFO, a link to
``/dev/zero`` and an oversized file at each of them. A file a later Hermes reads in such a turn shows here first.
"""

from __future__ import annotations

import json
import os
import subprocess
import sys
from pathlib import Path, PurePosixPath

import pytest

from contract.test_without_plugin import _forget_plugin_modules, build_world

PROBE = Path(__file__).with_name("turn_probe.py")
ROUNDS = 6
# YAML and text the turn reads where present: in the home from the start, as a real member home may hold them
SEEDS = {"status_phrases.yaml": "status: [one]\n", "status_phrases/more.yaml": "status: [two]\n",
         "skins/default.yaml": "name: default\n", "locales/en.yaml": "x: y\n",
         "SOUL.md": "You are the members' helper.\n", "profile.yaml": "description: members\n"}
# What a candidate holds, by suffix: something Hermes' readers of that kind take (a mapping; one that is not empty,
# since Hermes moves an empty models.dev registry aside), else nothing.
CANDIDATE_TEXT = {".json": '{"candidate": {}}', ".yaml": "{}\n", ".yml": "{}\n", ".md": "x\n"}
# Above every bound the look keeps for one file (16 MiB for the largest state Hermes keeps), and below none: a
# sparse file, no disk.
OVERSIZE = 64 << 20


def _record(hermes, root: Path, member: Path, out: Path) -> dict:
    env = {**os.environ, "HERMES_HOME": str(root), "PYTHONPATH": str(hermes.src),
           "HERMES_DISABLE_LAZY_INSTALLS": "1"}      # no plugin of the catalog cloned into the home in the turn
    proc = subprocess.run([sys.executable, str(PROBE), str(member), str(out)], env=env, capture_output=True,
                          text=True, timeout=600, check=False)
    assert proc.returncode == 0, proc.stderr[-3000:]
    return json.loads(out.read_text(encoding="utf-8"))


def _own(where: str) -> bool:
    """Whether ``where`` (relative to the member home) is the plugin's own copy (its code: whoever can write the home
    can change it, as the check says) or the plugin's working directory, which the check holds empty but for its
    repository (``workspace.inspect``: any other entry fails the profile; asserted below)."""
    return where.startswith(("plugins/ctx_discord_policy/", "ctx_discord_policy/workspace/"))


def _candidates(member: Path, data: dict) -> dict[str, str]:
    """A candidate for every path the turn asked about or opened that is not there, unless it is a folder of another
    path the turn named (created with that one) or the plugin's own copy."""
    named = set(data["asked"]) | set(data["opened"]) | set(data["listed"])
    folders = {str(parent) for where in named for parent in PurePosixPath(where).parents if str(parent) != "."}
    out = {}
    for where in sorted(named - folders):
        if where.startswith("plugins/ctx_discord_policy/") or (member / where).exists() \
                or (member / where).is_symlink():
            continue
        out[where] = CANDIDATE_TEXT.get(PurePosixPath(where).suffix, "")
    return out


@pytest.fixture(scope="module")
def recording(hermes, tmp_path_factory):
    """``(root, member home, files opened for reading, files opened for writing by their names)``: the turn recorded
    until no new place is asked about."""
    tmp_path = tmp_path_factory.mktemp("turn-reads")
    with pytest.MonkeyPatch.context() as monkeypatch:
        w = build_world(hermes, tmp_path, monkeypatch)
        root = Path(w.root)
        member = root / "profiles" / "members"
        for where, text in SEEDS.items():
            (member / where).parent.mkdir(parents=True, exist_ok=True)
            (member / where).write_text(text, encoding="utf-8")
        opened: set[str] = set()
        written: set[str] = set()
        placed: set[str] = set()
        rounds = []
        for number in range(ROUNDS):
            data = _record(hermes, root, member, tmp_path / f"round-{number}.json")
            assert data["error"] is None and data["answer"], data      # the turn ran to the stand-in's answer
            opened |= set(data["opened"]) | set(data["sqlite"])
            written |= set(data["written"])
            put = _candidates(member, data)
            rounds.append({"opened": data["opened"], "written": data["written"], "sqlite": data["sqlite"],
                           "candidates": sorted(put)})
            if not set(put) - placed:
                break                        # no new place: what Hermes moved aside again is no new read
            placed |= set(put)
            for where, text in put.items():
                (member / where).parent.mkdir(parents=True, exist_ok=True)
                (member / where).write_text(text, encoding="utf-8")
        else:
            pytest.fail(f"Hermes asked about new places in each of {ROUNDS} rounds: {rounds[-1]['candidates']}")
        hermes.write_report("turn-reads", {"opened": sorted(opened), "written": sorted(written), "rounds": rounds})
        yield root, member, opened, written
        _forget_plugin_modules()


def test_every_file_hermes_opens_in_a_members_turn_is_one_the_look_bounds(recording):
    """Red on 4.2.5: ``models_dev_cache.json``, ``.managed``, the JSON under ``cache/`` and ``bot-desktop/``, the
    plugins' install record, the shared metrics database."""
    from dsp import hermes_api
    from dsp.managed import workspace

    _root, member, opened, _written = recording
    assert "SOUL.md" in opened and "config.yaml" in opened, sorted(opened)     # the recording sees Hermes' reads
    looked_at = {str(path.relative_to(member)) for path in hermes_api.home_paths(member)}
    assert not sorted(where for where in opened if not _own(where) and where not in looked_at), \
        sorted(where for where in opened if not _own(where) and where not in looked_at)
    if any(where.startswith("ctx_discord_policy/workspace/") for where in opened):
        assert workspace.inspect(member)[0] == workspace.BAD                    # the candidates there fail the profile


@pytest.mark.parametrize("kind", ["fifo", "dev-zero", "oversize"])
def test_the_look_names_each_file_hermes_opens_in_a_members_turn_spoiled(recording, kind):
    """At every file the turn opened, a FIFO (Hermes' open waits for a writer: the turn hangs), a link to /dev/zero
    (read without end) and a file larger than every bound (Hermes reads it whole) are named by the look, so the check
    fails before a member's turn starts; at every file the turn opened for writing by its name, a FIFO (the open waits
    for a reader). Red on 4.2.5: the files above."""
    from dsp import hermes_api

    _root, member, opened, written = recording
    if kind == "dev-zero" and not os.path.exists("/dev/zero"):
        pytest.skip("no /dev/zero")
    missed = []
    for where in sorted(w for w in (opened | written if kind == "fifo" else opened) if not _own(w)):
        path = member / where
        whole = hermes_api.read_whole(member, path) and where in opened
        if kind == "oversize" and not whole:
            continue                         # read in pages (SQLite), not whole: its kind is bounded, not its size
        saved = None
        if path.is_symlink() or path.exists():
            if path.is_dir():
                continue                     # Hermes opened it as a file in one round, it is a folder now
            saved = path.with_name(path.name + ".saved-by-test")
            os.replace(path, saved)
        path.parent.mkdir(parents=True, exist_ok=True)
        try:
            if kind == "fifo":
                os.mkfifo(path)
                expected = "a FIFO"
            elif kind == "dev-zero":
                path.symlink_to("/dev/zero")
                expected = "a character device"
            else:
                with open(path, "wb") as out:
                    out.truncate(OVERSIZE)
                expected = hermes_api.TOO_LARGE
            found = hermes_api.home_unreadable(member)
            if (path, expected) not in found:
                missed.append((where, found[:3]))
        finally:
            os.unlink(path)
            if saved is not None:
                os.replace(saved, path)
    assert not missed, missed


def test_a_folder_the_look_cannot_list_hides_no_file_hermes_opens_in_a_members_turn(recording, monkeypatch):
    """The independent review of 4.2.6 (executed on main, a gateway without root's rights): Hermes opens a file by its
    name in a folder it may search and not list, and the look, which lists the folder, passed a FIFO there. For every
    folder holding a file the turn opened, that folder made unlistable (stood in for: the tests run as root) either is
    named, or the file is one the look names by itself. Left out: ``backups/config/``, where Hermes finds its copies by
    listing the folder too. Red on 4.2.5: ``cache/``, ``bot-desktop/``, the top of the home."""
    from dsp import hermes_api

    _root, member, opened, written = recording
    folders = sorted({str(PurePosixPath(where).parent) for where in opened | written if not _own(where)})
    real = os.scandir
    missed = []
    for folder in folders:
        if folder in hermes_api.CONFIG_COPIES:
            continue
        target = member / folder if folder != "." else member

        def scandir(path=".", target=target):
            if os.fspath(path) == os.fspath(target):
                raise PermissionError(13, "Permission denied", os.fspath(path))
            return real(path)
        monkeypatch.setattr(os, "scandir", scandir)
        try:
            found = hermes_api.home_unreadable(member)
            named = {str(path.relative_to(member)) for path in hermes_api.home_paths(member)}
        finally:
            monkeypatch.setattr(os, "scandir", real)
        inside = [where for where in opened | written if not _own(where) and str(PurePosixPath(where).parent) == folder]
        if (target, hermes_api.UNLISTED) not in found and not all(where in named for where in inside):
            missed.append((folder, [where for where in inside if where not in named]))
    assert not missed, missed
