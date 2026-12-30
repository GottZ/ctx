"""Mandatory scenario 8 (layer 2, D10, R19, R23, R25, DESIGN §10.1, TESTPLAN E8): the secrets denylist on a real
push. The laptop's repository holds an untracked ``.env``, a staged ``.env.local``, a private key in the untracked
``notes.txt``, a stash entry that took an untracked ``.env`` along (``stash -u``) next to a harmless stash entry, and
the harmless ``.env.example``; the transcript read an SSH key ``~/keys/id_ed25519``, a file with an API token
(``~/docs/settings.txt``, a suspected secret) and Hermes' own ``auth.json``.

Visible results: no secret byte arrives anywhere on the server (work tree, index, stash, extras, Hermes home, block
store), ``.env.example`` and the harmless stash entry do; the exclusions are named in the target's note and in the
job status. With a local ``--include-secret`` (confirmed) exactly the named files travel — but Hermes' own
credential file never, and a suspected secret only through that single release (never through a blanket yes).
The credential folders of ``%APPDATA%`` and those the running Hermes lists stay behind too, and are named, and so does
what lies where a link leads a credential folder of the home, or a folder in one."""

from __future__ import annotations

import os
import re
from pathlib import Path

import pytest

from ctx_handover.engine import jobs, policy, surfaces
from ctx_handover.engine.model import Mode, Options, PlanHints, SessionRef
from ctx_handover.tests.fakes.repo_builder import RepoBuilder
from ctx_handover.tests.integration._int3_helpers import arrival, run_job, surface
from ctx_handover.tests.integration.conftest import builder

KEY = (
    "-----BEGIN OPENSSH PRIVATE KEY-----\n"
    "b3BlbnNzaC1rZXktdjEAAAAABG5vbmUAAAAEbm9uZQAAAAAAAAABAAAAMwAAAAtzc2gtZW\n"
    "-----END OPENSSH PRIVATE KEY-----\n"
)


def _secrets(tag: str) -> dict[str, bytes]:
    """Distinct secret contents per scenario run (searched for byte-wise on the target)."""
    return {
        ".env": f"API_TOKEN=ctxh-int3-{tag}-dotenv-0f3a9c\n".encode(),
        ".env.local": f"DB_PASSWORD=ctxh-int3-{tag}-local-77e1b2\n".encode(),
        "stash .env": f"STASHED_TOKEN=ctxh-int3-{tag}-stash-5d20aa\n".encode(),
        "notes.txt": f"remember the deploy key\n{KEY}# ctxh-int3-{tag}-notes\n".encode(),
        "id_ed25519": f"{KEY}# ctxh-int3-{tag}-sshkey\n".encode(),
        "settings.txt": f"OPENAI_API_KEY=sk-proj-Int3{tag}AbCdEfGhIjKlMnOpQrStUvWxYz0123\n".encode(),
        "auth.json": f'{{"providers": {{"x": {{"api_key": "ctxh-int3-{tag}-hermes-auth"}}}}}}\n'.encode(),
    }


def _setup(laptop, tag: str) -> tuple[str, RepoBuilder, dict[str, bytes], dict[str, Path]]:
    s = _secrets(tag)
    r = RepoBuilder.init(laptop.home / f"proj-{tag}")
    r.write(".gitignore", "build/\n")
    r.write("README.md", "# app\n")
    r.write("src/app.py", "print('app')\n")
    r.add_all()
    r.commit("first")
    r.write("src/app.py", "print('harmless stash')\n")
    r.stash("harmless")
    r.write(".env", s["stash .env"])
    r.stash("secret in stash", untracked=True)
    r.write(".env", s[".env"])
    r.write(".env.local", s[".env.local"])
    r.add(".env.local")
    r.write("notes.txt", s["notes.txt"])
    r.write(".env.example", "API_TOKEN=\n")
    extras = {
        "id_ed25519": laptop.home / "keys" / "id_ed25519",
        "settings.txt": laptop.home / "docs" / "settings.txt",
        "auth.json": laptop.hermes_home / "auth.json",
    }
    for name, path in extras.items():
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(s[name])
    b = builder(laptop)
    sid = b.create(title=f"Secrets {tag}", cwd=str(r.root))
    b.user(sid, "check the keys and the settings")
    calls = [
        builder(laptop).tool_call("read_file", {"path": str(p)}, call_id=f"c{i}") for i, p in enumerate(extras.values())
    ]
    b.assistant(sid, "reading them", tool_calls=calls)
    for i, name in enumerate(extras):
        b.tool(sid, f"c{i}", f"contents of {name}", name="read_file")
    b.assistant(sid, "done")
    return sid, r, s, extras


def _files_with(root: Path, needle: bytes) -> list[str]:
    hits = []
    for dirpath, _dirs, files in os.walk(root):
        for name in files:
            path = os.path.join(dirpath, name)
            try:
                if not os.path.islink(path) and needle in Path(path).read_bytes():
                    hits.append(path)
            except OSError:
                continue
    return hits


def _status(laptop, job_id: str) -> dict:
    with laptop.active():
        return jobs.runner_for(None).status(job_id)["job"]


def _named(text: str, name: str) -> bool:
    return re.search(rf"(^|[/\s'\"(]){re.escape(name)}($|[\s,;)'\"])", text, re.MULTILINE) is not None


def test_int_scn_denylist_stay_behind_and_are_listed(online):
    """★ Scenario 8a: ``--yes`` (blanket confirmation) — every secret stays behind and is named.

    Red at ``a8fec516``: nothing leaks, but the pack's exclusions (untracked secrets,
    withheld stash entry) and the dropped suspected secret are named neither in the note nor in the job status."""
    server, laptop, _listener, peer = online
    sid, repo, s, _extras = _setup(laptop, "a")
    harmless = repo.stash_list()[1]
    res = run_job(laptop, Mode.PUSH, peer, SessionRef(id=sid), options=Options(refine="off", yes=True))
    assert res.rc == 0, res.why()
    dest = server.home / "hermes-handover" / repo.root.name
    leaked = {name: _files_with(server.root, data) for name, data in s.items()}
    assert {k: v for k, v in leaked.items() if v} == {}, "secret bytes arrived on the server"
    assert (dest / ".env.example").read_bytes() == b"API_TOKEN=\n"
    assert b".env.local" not in RepoBuilder(dest).index_entries(), "the staged secret is in the target index"
    assert RepoBuilder(dest).stash_list() == [harmless], "stash: the harmless entry must arrive, the secret one not"

    note = (arrival(server, res.job_id) or {}).get("note") or ""
    for name in (".env", ".env.local", "notes.txt", "id_ed25519", "settings.txt"):
        assert _named(note, name), (f"{name} is not named in the note", note)
    assert "stash entry withheld" in note, note
    status = _status(laptop, res.job_id)
    listed = " ".join(str(e.get("path")) for e in status["exclusions"])
    for name in (".env", ".env.local", "notes.txt", "id_ed25519", "settings.txt"):
        assert _named(listed, name), (f"{name} is not listed in the job status", status["exclusions"])
    assert status["withheld_stash"], status


def test_int_scn_include_secret_releases_exactly_the_named_files(online):
    """Scenario 8b: a local ``--include-secret`` for ``.env``, the suspected ``settings.txt`` and Hermes' own
    ``auth.json``, confirmed with *yes*: ``.env`` and ``settings.txt`` arrive byte-identical, ``auth.json`` never
    (R19), every other secret stays behind."""
    server, laptop, _listener, peer = online
    sid, repo, s, extras = _setup(laptop, "b")
    asked: list[dict] = []

    def confirm(info: dict) -> str:
        asked.append(info)
        return "yes"

    released = (str(repo.root / ".env"), str(extras["settings.txt"]), str(extras["auth.json"]))
    res = run_job(
        laptop,
        Mode.PUSH,
        peer,
        SessionRef(id=sid),
        options=Options(refine="off", yes=False),
        include_secret=released,
        confirm=confirm,
    )
    assert asked and "include_secret" in asked[0]["reasons"], "the local --include-secret was not confirmed"
    assert res.rc == 0, res.why()
    dest = server.home / "hermes-handover" / repo.root.name
    assert (dest / ".env").read_bytes() == s[".env"]
    assert _files_with(server.root, s["settings.txt"]), "the released suspected secret did not arrive"
    assert _files_with(server.root, s["auth.json"]) == [], "Hermes' own credential file left the machine (R19)"
    for name in (".env.local", "stash .env", "notes.txt", "id_ed25519"):
        assert _files_with(server.root, s[name]) == [], f"{name} arrived although it was not released"


def test_int_scn_credential_folders_of_the_running_hermes_stay_behind(online, monkeypatch):
    """★ Scenario 8c: what lies in ``AppData/Roaming/GitHub CLI``, ``gcloud`` and ``gnupg``, in the project and in the
    home, and in a folder that only the running Hermes lists. None of it has a name or a content a rule knows. It stays,
    under a second name in the project too, and the status names it all. The ``.codex`` of a project travels."""
    import agent.context_references as public

    monkeypatch.setattr(public, "HOME_CREDENTIAL_DIRS", (*public.HOME_CREDENTIAL_DIRS, "Some Tool/keys", ".codex"))
    server, laptop, _listener, peer = online
    r = RepoBuilder.init(laptop.home / "proj-c")
    r.write("README.md", "# app\n")
    r.add_all()
    r.commit("first")
    r.write(".codex/config.toml", "model = 'x'\n")
    held: dict[Path, bytes] = {}
    for n, folder in enumerate(
        ("AppData/Roaming/GitHub CLI", "AppData/Roaming/gcloud", "AppData/Roaming/gnupg", "Some Tool/keys")
    ):
        for m, base in enumerate((laptop.home, r.root) if folder.startswith("AppData") else (laptop.home,)):
            path = base / folder / f"store{n}{m}.db"
            path.parent.mkdir(parents=True)
            path.write_bytes(b"\x00ctxh-int3-c-%d%d" % (n, m))
            held[path] = path.read_bytes()
        os.link(laptop.home / folder / f"store{n}0.db", r.root / f"second{n}.db")
    b = builder(laptop)
    sid = b.create(title="Secrets c", cwd=str(r.root))
    b.user(sid, "look at these")
    reads = [p for p in held if not p.is_relative_to(r.root)]
    calls = [b.tool_call("read_file", {"path": str(p)}, call_id=f"c{i}") for i, p in enumerate(reads)]
    b.assistant(sid, "reading them", tool_calls=calls)
    for i, _path in enumerate(reads):
        b.tool(sid, f"c{i}", "binary", name="read_file")
    b.assistant(sid, "done")
    options = Options(refine="off", yes=True, extra_paths="auto")
    res = run_job(laptop, Mode.PUSH, peer, SessionRef(id=sid), options=options)
    assert res.rc == 0, res.why()
    assert {str(p): hits for p, data in held.items() if (hits := _files_with(server.root, data))} == {}
    assert (server.home / "hermes-handover" / "proj-c" / ".codex" / "config.toml").read_text() == "model = 'x'\n"
    note = (arrival(server, res.job_id) or {}).get("note") or ""
    assert "secrets excluded: " in note and _named(note, reads[0].name), note  # the first ones; the report has them all
    listed = " ".join(str(e.get("path")) for e in _status(laptop, res.job_id)["exclusions"])
    for name in (*(p.name for p in held), *(f"second{n}.db" for n in range(4))):
        assert _named(listed, name), (f"{name} is not listed in the job status", listed)


def test_int_scn_a_credential_folder_that_is_a_link_stays_behind(online):
    """★ Scenario 8d: ``~/.aws`` leads into the git project of the session, ``~/.config`` to a folder of the home with
    ``gh`` in it. Neither has a name or a content a rule knows where it lies. What git does not track in the project
    stays, and the file the conversation read; the status names both. What git tracks there travels with the project."""
    server, laptop, _listener, peer = online
    r = RepoBuilder.init(laptop.home / "proj-d")
    r.write("README.md", "# app\n")
    r.write("cloud/tracked.db", "tracked\n")
    r.add_all()
    r.commit("first")
    r.write("cloud/untracked.db", b"\x00ctxh-int3-d-0")
    r.write("notes.txt", "new\n")
    os.symlink(r.root / "cloud", laptop.home / ".aws")
    read = laptop.home / "settings" / "gh" / "read.db"
    read.parent.mkdir(parents=True)
    read.write_bytes(b"\x00ctxh-int3-d-1")
    os.symlink(laptop.home / "settings", laptop.home / ".config")
    b = builder(laptop)
    sid = b.create(title="Secrets d", cwd=str(r.root))
    b.user(sid, "look at this")
    b.assistant(sid, "reading it", tool_calls=[b.tool_call("read_file", {"path": str(read)}, call_id="c0")])
    b.tool(sid, "c0", "binary", name="read_file")
    b.assistant(sid, "done")
    options = Options(refine="off", yes=True, extra_paths="auto")
    res = run_job(laptop, Mode.PUSH, peer, SessionRef(id=sid), options=options)
    assert res.rc == 0, res.why()
    assert {n: hits for n in range(2) if (hits := _files_with(server.root, b"\x00ctxh-int3-d-%d" % n))} == {}
    dest = server.home / "hermes-handover" / "proj-d"
    assert sorted(p.name for p in (dest / "cloud").iterdir()) == ["tracked.db"]
    assert (dest / "notes.txt").read_text() == "new\n"
    listed = " ".join(str(e.get("path")) for e in _status(laptop, res.job_id)["exclusions"])
    for name in ("untracked.db", "read.db"):
        assert _named(listed, name), (f"{name} is not listed in the job status", listed)


def test_int_scn_a_folder_in_a_credential_folder_that_is_a_link_stays_behind(online):
    """★ Scenario 8e: ``~/.ssh/config.d`` leads into the project of the session, which has no git, and ``~/.gnupg/k`` to
    a folder of the home. The file in the project and the one the conversation read stay, and the status names both."""
    server, laptop, _listener, peer = online
    root = laptop.home / "proj-e"
    held = [root / "hosts" / "one.db", laptop.home / "elsewhere" / "two.db"]
    for n, (path, link) in enumerate(zip(held, (".ssh/config.d", ".gnupg/k"), strict=True)):
        path.parent.mkdir(parents=True)
        path.write_bytes(b"\x00ctxh-int3-e-%d" % n)
        (laptop.home / link).parent.mkdir(parents=True, exist_ok=True)
        os.symlink(path.parent, laptop.home / link)
    (root / "notes.txt").write_text("new\n")
    b = builder(laptop)
    sid = b.create(title="Secrets e", cwd=str(root))
    b.user(sid, "look at this")
    b.assistant(sid, "reading it", tool_calls=[b.tool_call("read_file", {"path": str(held[1])}, call_id="c0")])
    b.tool(sid, "c0", "binary", name="read_file")
    b.assistant(sid, "done")
    options = Options(refine="off", yes=True, extra_paths="auto")
    res = run_job(laptop, Mode.PUSH, peer, SessionRef(id=sid), options=options)
    assert res.rc == 0, res.why()
    assert {n: hits for n in range(2) if (hits := _files_with(server.root, b"\x00ctxh-int3-e-%d" % n))} == {}
    assert (server.home / "hermes-handover" / "proj-e" / "notes.txt").read_text() == "new\n"
    listed = " ".join(str(e.get("path")) for e in _status(laptop, res.job_id)["exclusions"])
    for name in ("one.db", "two.db"):
        assert _named(listed, name), (f"{name} is not listed in the job status", listed)


def test_int_scn_links_at_credential_places_into_a_git_project(online):
    """★ Scenario 8f: ``~/.netrc`` and ``~/.ssh/config.d`` lead into the git project of the session, and so does
    ``pairing`` of the Hermes home. What git does not track there stays and the status names it; the change of a file it
    tracks stays, too. The rest of the project travels."""
    server, laptop, _listener, peer = online
    r = RepoBuilder.init(laptop.home / "proj-f")
    r.write("README.md", "# app\n")
    r.write("ssh/tracked.db", "committed\n")
    r.write("ssh/changed.db", "committed\n")
    r.add_all()
    r.commit("first")
    held = ["net.db", "ssh/untracked.db", "ssh/changed.db", "pair/one.db"]
    for n, rel in enumerate(held):
        r.write(rel, b"\x00ctxh-int3-f-%d" % n)
    r.write("notes.txt", "new\n")
    pairing = laptop.hermes_home / "pairing"
    if pairing.is_dir():
        pairing.rmdir()
    (laptop.home / ".ssh").mkdir(exist_ok=True)
    for at, rel in ((laptop.home / ".netrc", "net.db"), (laptop.home / ".ssh" / "config.d", "ssh"), (pairing, "pair")):
        os.symlink(r.root / rel, at)
    b = builder(laptop)
    sid = b.create(title="Secrets f", cwd=str(r.root))
    b.user(sid, "look at this")
    b.assistant(sid, "done")
    res = run_job(laptop, Mode.PUSH, peer, SessionRef(id=sid), options=Options(refine="off", yes=True))
    assert res.rc == 0, res.why()
    assert {n: hits for n in range(4) if (hits := _files_with(server.root, b"\x00ctxh-int3-f-%d" % n))} == {}
    dest = server.home / "hermes-handover" / "proj-f"
    assert {p.name: p.read_text() for p in (dest / "ssh").iterdir()} == {
        "tracked.db": "committed\n",
        "changed.db": "committed\n",
    }
    assert (dest / "notes.txt").read_text() == "new\n"
    listed = " ".join(str(e.get("path")) for e in _status(laptop, res.job_id)["exclusions"])
    for rel in held:
        assert _named(listed, Path(rel).name), (f"{rel} is not listed in the job status", listed)


@pytest.mark.parametrize("git", [True, False], ids=["git", "no-git"])
def test_int_scn_a_project_where_a_folder_of_a_store_leads_is_asked_about(git, online):
    """★ Scenario 8g: ``~/.ssh/x`` leads to the folder above the project of the session. ``--yes`` alone ends before
    anything is locked or sent. Asked, the user agrees and the conversation goes alone, and so it
    does without a question with ``--no-workspace``."""
    server, laptop, _listener, peer = online
    root = laptop.home / "src" / "proj-g"
    if git:
        r = RepoBuilder.init(root)
        r.write("README.md", "# app\n")
        r.add_all()
        r.commit("first")
    root.mkdir(parents=True, exist_ok=True)
    (root / "notes.db").write_bytes(b"\x00ctxh-int3-g-0")
    (laptop.home / ".ssh").mkdir(exist_ok=True)
    os.symlink(laptop.home / "src", laptop.home / ".ssh" / "x")
    b = builder(laptop)

    def session(n: int) -> SessionRef:
        sid = b.create(title=f"Secrets g{n}", cwd=str(root))
        b.user(sid, "look at this")
        b.assistant(sid, "done")
        return SessionRef(id=sid)

    first = session(0)
    res = run_job(laptop, Mode.PUSH, peer, first, options=Options(refine="off", yes=True))
    assert res.rc == 1, res.why()
    assert "the session was not locked and nothing was sent" in str(res.why()), res.why()
    asked: list[dict] = []
    res = run_job(
        laptop, Mode.PUSH, peer, first, options=Options(refine="off"), confirm=lambda info: asked.append(info) or "yes"
    )
    assert res.rc == 0, res.why()
    assert [set(info["reasons"]) & {"workspace_excluded"} for info in asked] == [{"workspace_excluded"}]
    assert surfaces.workspace_excluded_text(asked[0]["summary"]["workspace_excluded"]) == (
        f"the working folder {root} stays here (it is on the secrets list)"
    )
    listed = [str(e.get("path")) for e in _status(laptop, res.job_id)["exclusions"]]
    assert str(root) in listed
    alone = Options(refine="off", yes=True, hints=PlanHints(no_workspace=True))
    res = run_job(laptop, Mode.PUSH, peer, session(1), options=alone)
    assert res.rc == 0, res.why()
    assert _files_with(server.root, b"\x00ctxh-int3-g-0") == []
    assert not (server.home / "hermes-handover" / "proj-g").exists()


@pytest.mark.parametrize("link", [".config/gh", ".kube", ".hermes-home"])
@pytest.mark.parametrize("to", ["the home", "above it"])
def test_int_scn_a_credential_folder_that_is_a_link_to_the_home(link, to, online):
    """★ Scenario 8h: a credential folder is a link to the home, or to the folder above it. What the conversation read
    there and what lies there in the folder of the session, without git, stays, is named, and is not on the other
    machine; so it is when ``home`` of the Hermes home is that link."""
    server, laptop, _listener, peer = online
    root = laptop.home / "sso"
    held = [laptop.home / "hosts.yml", laptop.home / "cli" / "cache" / "t.json", root / "cache" / "token.json"]
    for n, path in enumerate(held):
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(b"\x00ctxh-int3-h-%d" % n)
    at = laptop.hermes_home / "home" if link == ".hermes-home" else laptop.home / link
    at.parent.mkdir(parents=True, exist_ok=True)
    os.symlink(laptop.home if to == "the home" else laptop.home.parent, at)
    b = builder(laptop)
    sid = b.create(title="Secrets h", cwd=str(root))
    b.user(sid, "look at this")
    calls = [b.tool_call("read_file", {"path": str(p)}, call_id=f"c{n}") for n, p in enumerate(held[:2])]
    b.assistant(sid, "reading", tool_calls=calls)
    for n in range(2):
        b.tool(sid, f"c{n}", "contents", name="read_file")
    b.assistant(sid, "done")
    options = Options(refine="off", yes=True, extra_paths="auto")
    res = run_job(laptop, Mode.PUSH, peer, SessionRef(id=sid), options=options)
    assert res.rc == 0, res.why()
    assert {n: hits for n in range(3) if (hits := _files_with(server.root, b"\x00ctxh-int3-h-%d" % n))} == {}
    # a file of the project is named with the folder of the project, everything else with its path
    listed = {laptop.home / str(e.get("path")): e.get("why") for e in _status(laptop, res.job_id)["exclusions"]}
    assert {listed.get(p) for p in held} == {"hermes" if link == ".hermes-home" else "secret"}, listed


@pytest.mark.parametrize("git", [True, False], ids=["git", "no git"])
@pytest.mark.parametrize("link", ["", ".kube", ".hermes-home"], ids=["no link", "a link", "a link of Hermes"])
def test_int_scn_the_first_message_says_what_stays(link, git, online, monkeypatch, capsys):
    """★ Scenario 8i: the message before anything is sent counts the files the final one names: those of a project
    without git, what the conversation read, and a session file. While a credential folder is a link to a home that is
    larger than the check reads, every file the plugin opens stays, and that message names the link. The new and the
    changed file of a git project that a link deep in a credential folder leads to, or that has a second name, stay."""
    server, laptop, _listener, peer = online
    monkeypatch.setattr(policy, "LINKED_SCAN_MAX", 400)
    root = laptop.home.parent / "disk" / "proj-i"
    marks = {n: b"\x00ctxh-int3-i-" + n.encode() for n in ("new", "changed", "led", "read", "plain", "key")}
    read, key = laptop.home / "x" / "t.json", laptop.home / ".aws" / "a" / "b" / "k"
    crowd = [laptop.home / "voll" / f"{n}.txt" for n in range(500 if link else 5)]
    for path in (*crowd, read, key, root / "a.txt"):
        path.parent.mkdir(parents=True, exist_ok=True)
        path.touch()
    read.write_bytes(marks["read"])
    if git:
        r = RepoBuilder.init(root)
        r.add_all()
        r.commit("first")
    (root / "led.db").write_bytes(marks["led"])
    (root / "plain.db").write_bytes(marks["plain"])
    (root / ".env").write_bytes(marks["key"])
    key.write_bytes(marks["new"] + marks["changed"])
    (root / "a.txt").unlink()
    for name in ("a.txt", "n.db"):
        os.link(key, root / name)
    os.symlink(root / "led.db", key.parent / "l")
    if link:
        at = laptop.hermes_home / "home" if link == ".hermes-home" else laptop.home / link
        os.symlink(laptop.home, at)
    b = builder(laptop)
    sid = b.create(title="Secrets i", cwd=str(root))
    b.user(sid, "look at this")
    b.assistant(sid, "reading", tool_calls=[b.tool_call("read_file", {"path": str(read)}, call_id="c0")])
    b.tool(sid, "c0", "contents", name="read_file")
    b.assistant(sid, "done")
    laptop.write_settings({"refine": "off", "extra_paths": "auto"})
    capsys.readouterr()
    call, _plugin = surface(laptop, f"to {peer.name} --session {sid} --yes", answers=None)
    assert call.exit_code == 0, call.out
    status = _status(laptop, call.data["job_id"])
    said = capsys.readouterr()
    first = next(line for line in (said.out + said.err).splitlines() if "secret files left out" in line)
    there = {n for n, mark in marks.items() if _files_with(server.root, mark)}
    assert there == ({"plain"} if git else set()) | ({"read"} if not link else set()) | (
        {"plain"} if not link else set()
    )
    named = {str(e.get("path")).rsplit("/", 1)[-1] for e in status["exclusions"]}
    assert named >= {"led.db", "n.db", "a.txt", ".env"} | ({"t.json"} if link else set())
    if not git:
        assert f"{len(status['excluded_secrets'])} secret files left out" in first, (first, status["excluded_secrets"])
    assert ("leads to a home folder, and the plugin did not read all of it" in first) == bool(link)
