"""A credential does not leave under a second name, whichever way a file is taken along, and an ordinary file with two
names is not lost for it.

Every place that picks or packs a file: a session folder of Hermes, a folder, a single extra file, the work tree of a
git repository. A link that is there when the policy looks, and one that takes the file's place between that look and
the read: the open file is judged, not its name. Stand-ins for credentials and links lie in the test's own homes only.
"""

from __future__ import annotations

import hashlib
import os
import shutil
from pathlib import Path

import pytest

from ctx_handover.engine import filetree, gitpack, hermes_files, materialize, policy
from ctx_handover.engine.errors import PolicyDenied
from ctx_handover.engine.model import HermesPaths, Include, ItemKind, ItemRole, Origin, PlanItem
from ctx_handover.tests.fakes.repo_builder import RepoBuilder
from ctx_handover.tests.unit.E._support import make_cfg, windows_listings

SECRET = b"SECOND-NAME-SECRET\n"
FOLDERS = {
    "spillover": ("cache/spillover/r1.txt", "Full output saved to: {}"),
    "terminal_output": ("cache/terminal-output/out-1.log", '{{"full_output_path": "{}"}}'),
    "pruned": ("cache/pruned/s_1_read_ab.txt", "[read_file] read /x — full result: {}"),
    "exec_output": ("cache/exec/stdout-0123456789ab.txt", '{{"stdout_spill_path": "{}"}}'),
    "subagent_output": ("cache/delegation/subagent-summary-0-1.txt", "Full subagent output saved to: {}"),
    "hook_outputs": ("hook_outputs/S/h.txt", "[x truncated — 9 chars; full content saved to {}]"),
    "native_inputs": (f"cache/documents/native-inputs/{'a' * 64}/p.png", "[Image attached at: {}]"),
}
CREDENTIALS = {"proxy_token": "hermes", "auth.json": "hermes", ".env": "hermes", "~/.ssh/id_ed25519": "secret"}


@pytest.fixture
def place(user_home, hermes_home):
    def make(name: str) -> Path:
        path = user_home / name[2:] if name.startswith("~/") else hermes_home / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(SECRET)
        return path

    return make


@pytest.fixture
def pack(git, store, cfg, tmp_path):
    def run(kind: ItemKind, path: Path, *, use=None, session_kind: str = "") -> materialize.PackedItem:
        item = PlanItem(
            item_id="i",
            kind=kind,
            source_path=str(path),
            role=ItemRole.PRIMARY if kind in (ItemKind.FILE_TREE, ItemKind.GIT_REPO) else ItemRole.EXTRA,
            origin=Origin.USER,
            include=Include.YES,
            reasons=("include",),
            size_estimate=1,
            hermes_kind=session_kind or None,
        )
        return materialize.pack_plan_item(
            item, git=git, store=store, cfg=use or cfg, workdir=tmp_path / "w", created_at=1.0
        )

    return run


def _discover(kind: str, path: Path, hermes_home: Path, cfg) -> tuple[list, dict]:
    paths = HermesPaths(home=str(hermes_home), document_cache=str(hermes_home / "cache" / "documents"))
    refused: list[tuple[str, str]] = []
    rows = [{"role": "tool", "content": FOLDERS[kind][1].format(path)}]
    return hermes_files.discover(rows, ["S"], paths, cfg, rejected=refused), dict(refused)


def _stored(store) -> bytes:
    return b"".join(p.read_bytes() for p in Path(store.root).rglob("*") if p.is_file())


def _link(target: Path, name: Path) -> Path:
    name.parent.mkdir(parents=True, exist_ok=True)
    os.link(target, name)
    return name


def _swap(module, name: str, monkeypatch, change) -> None:
    """After ``module.name`` has answered for the first time, ``change`` puts something else in place."""
    real, done = getattr(module, name), []

    def wrapped(*args, **kwargs):
        out = real(*args, **kwargs)
        if not done:
            done.append(1)
            change()
        return out

    monkeypatch.setattr(module, name, wrapped)


# -- session folders ------------------------------------------------------------------------------------------------


@pytest.mark.parametrize("credential", CREDENTIALS)
@pytest.mark.parametrize("kind", FOLDERS)
def test_a_link_in_a_session_folder_is_refused_and_named(kind, credential, place, pack, store, hermes_home, cfg):
    """★ Neither planned nor packed, and the reason is the one the credential itself would get."""
    link = _link(place(credential), hermes_home / FOLDERS[kind][0])
    assert _discover(kind, link, hermes_home, cfg) == ([], {str(link): CREDENTIALS[credential]})
    packed = pack(ItemKind.HERMES_FILE, link, session_kind=kind)
    assert (packed.doc["object"], packed.doc["skipped"]) == (None, CREDENTIALS[credential])
    assert SECRET not in _stored(store)


@pytest.mark.parametrize("credential", CREDENTIALS)
def test_a_link_that_replaces_a_session_file_after_the_check_is_not_read(
    credential, place, pack, store, hermes_home, monkeypatch
):
    """★ The check at the open file. Mutant: ``open_source_file`` without its judgement of the descriptor."""
    path = hermes_home / FOLDERS["exec_output"][0]
    path.parent.mkdir(parents=True)
    path.write_text("ordinary\n", encoding="utf-8")
    target = place(credential)
    _swap(materialize, "check_session_file", monkeypatch, lambda: (path.unlink(), os.link(target, path)))
    packed = pack(ItemKind.HERMES_FILE, path, session_kind="exec_output")
    assert packed.doc["skipped"] == CREDENTIALS[credential]
    assert SECRET not in _stored(store)


def test_a_folder_that_becomes_a_link_after_the_check_is_not_followed(
    place, pack, store, user_home, hermes_home, monkeypatch
):
    path = hermes_home / "cache" / "exec" / "id.txt"
    path.parent.mkdir(parents=True)
    path.write_text("ordinary\n", encoding="utf-8")
    place("~/.ssh/id.txt")

    def change():
        shutil.rmtree(path.parent)
        path.parent.symlink_to(user_home / ".ssh")

    _swap(materialize, "check_session_file", monkeypatch, change)
    packed = pack(ItemKind.HERMES_FILE, path, session_kind="exec_output")
    assert (packed.doc["object"], packed.doc["skipped"]) == (None, "hermes")
    assert SECRET not in _stored(store)


def test_two_names_of_an_ordinary_session_file_do_not_hold_it_back(
    pack, user_home, hermes_home, cfg, store, monkeypatch
):
    """An ordinary file with two names travels: where the credential places were read, wherever its other name lies;
    where they could not all be read (a browser profile is enough), when both names lie in the session folder. Otherwise
    it is refused by name, and ``--include-secret`` on its path releases it."""
    folder = hermes_home / "cache" / "exec"
    folder.mkdir(parents=True)
    inside, outside = folder / "inside.txt", folder / "outside.txt"
    for path, other in ((inside, folder / "copy.txt"), (outside, user_home / "backup.txt")):
        path.write_text(f"ordinary {path.name}\n", encoding="utf-8")
        os.link(path, other)
    for path in (inside, outside):
        assert [f.source_path for f in _discover("exec_output", path, hermes_home, cfg)[0]] == [str(path)]
    monkeypatch.setattr(policy, "LINKED_SCAN_MAX", 60 + len(policy.HERMES_CREDENTIAL_PATHS))
    crowd = user_home / ".mozilla" / "profile"
    crowd.mkdir(parents=True)
    for i in range(200):
        (crowd / f"{i}.js").write_bytes(b"")
    assert _discover("exec_output", inside, hermes_home, cfg)[1] == {}
    assert _discover("exec_output", outside, hermes_home, cfg) == ([], {str(outside): "secret"})
    assert pack(ItemKind.HERMES_FILE, inside, session_kind="exec_output").doc["object"]
    assert pack(ItemKind.HERMES_FILE, outside, session_kind="exec_output").doc["skipped"] == "secret"
    released = make_cfg(user_home, hermes_home, include_secret=(str(outside),))
    assert _discover("exec_output", outside, hermes_home, released)[1] == {}
    assert pack(ItemKind.HERMES_FILE, outside, use=released, session_kind="exec_output").doc["object"]


def test_a_session_folder_elsewhere_holds_no_secret_by_name(user_home, hermes_home, cfg):
    """Outside the Hermes home the names of files and folders count, as for every other file there."""
    config = user_home / ".config"
    (config / "gh").mkdir(parents=True)
    (hermes_home / "cache").mkdir(exist_ok=True)
    (hermes_home / "cache" / "exec").symlink_to(config)
    for rel, allowed in (("plain.txt", True), ("rclone.conf", False), ("gh/hosts.yml", False)):
        (config / rel).write_bytes(SECRET)
        verdict = policy.check_session_file(hermes_home / "cache" / "exec" / rel, "exec_output", cfg)
        assert (verdict.allowed, verdict.reason) == ((True, None) if allowed else (False, "secret")), rel
    path = hermes_home / "cache" / "exec" / "rclone.conf"
    released = make_cfg(user_home, hermes_home, include_secret=(str(path),))
    assert policy.check_session_file(path, "exec_output", released).allowed


def test_an_attached_file_keeps_the_name_its_user_gave_it(pack, tmp_path, hermes_home, cfg):
    """The cache on another disk: what was attached lies under its content's hash, and may be called anything."""
    disk = tmp_path / "disk"
    disk.mkdir()
    (hermes_home / "cache").symlink_to(disk)
    folder = hermes_home / "cache" / "documents" / "native-inputs" / ("a" * 64)
    folder.mkdir(parents=True)
    for name in ("server.pem", "credentials.json"):
        (folder / name).write_bytes(b"attached")
        assert _discover("native_inputs", folder / name, hermes_home, cfg)[1] == {}
        assert pack(ItemKind.HERMES_FILE, folder / name, session_kind="native_inputs").doc["object"]


def test_a_credential_with_two_names_in_a_session_folder_is_still_one(place, hermes_home, user_home, cfg, monkeypatch):
    """Two of three names in the folder: the third is counted, not guessed. Also when nothing could be read."""
    link = _link(place("auth.json"), hermes_home / "cache" / "exec" / "a.txt")
    os.link(link, link.with_name("b.txt"))
    for bound in (policy.LINKED_SCAN_MAX, 0):
        monkeypatch.setattr(policy, "LINKED_SCAN_MAX", bound)
        assert _discover("exec_output", link, hermes_home, cfg) == ([], {str(link): "hermes"})


def test_the_second_name_hermes_gives_an_attached_image_does_not_hold_it_back(hermes_home, cfg, monkeypatch):
    """★ Hermes v1.1.0 links each retained image into ``files`` beside ``native-inputs`` under a short name. Without a
    look there, no image travels from a home whose credential places are too large to read."""
    media = pytest.importorskip("gateway.session_ingress_media")
    if not hasattr(media, "short_media_path"):
        pytest.skip("this Hermes gives images no second name")
    from gateway.platforms.base import get_document_cache_dir

    data = b"\x89PNG image"
    image = Path(get_document_cache_dir()) / "native-inputs" / hashlib.sha256(data).hexdigest() / "p.png"
    image.parent.mkdir(parents=True)
    image.write_bytes(data)
    short = media.short_media_path(image, publish=True)
    assert short is not None and os.path.samefile(short, image) and os.stat(image).st_nlink == 2
    monkeypatch.setattr(policy, "LINKED_SCAN_MAX", 0)
    found, refused = _discover("native_inputs", image, hermes_home, cfg)
    assert ([f.source_path for f in found], refused) == ([str(image)], {})


@pytest.mark.parametrize("leads_to", ["ssh", "home", "hermes", "sessions", "system"])
def test_a_session_folder_that_leads_to_a_credential_place_holds_no_session_files(
    leads_to, pack, user_home, hermes_home, cfg, monkeypatch, tmp_path
):
    target = {
        "ssh": user_home / ".ssh",
        "home": user_home,
        "hermes": hermes_home,
        "sessions": hermes_home / "sessions",
        "system": tmp_path / "system",
    }[leads_to]
    if leads_to == "system":  # a stand-in: no test links to a real one
        monkeypatch.setattr(policy, "_system_denied", lambda path: Path(path) == target)
    target.mkdir(exist_ok=True)
    (target / "plain.txt").write_bytes(SECRET)
    (hermes_home / "cache").mkdir(exist_ok=True)
    (hermes_home / "cache" / "exec").symlink_to(target)
    path = hermes_home / "cache" / "exec" / "plain.txt"
    assert _discover("exec_output", path, hermes_home, cfg) == ([], {str(path): "hermes"})
    assert pack(ItemKind.HERMES_FILE, path, session_kind="exec_output").doc["skipped"] == "hermes"


def test_a_session_folder_on_another_disk_is_one(pack, tmp_path, hermes_home, cfg):
    """The cache as a whole, or one folder alone, moved behind a link."""
    cache = tmp_path / "disk" / "hermes-cache"
    cache.mkdir(parents=True)
    (hermes_home / "cache").symlink_to(cache)
    alone = tmp_path / "disk" / "scripts"
    alone.mkdir()
    (cache / "exec").symlink_to(alone)
    for kind in ("spillover", "exec_output"):
        path = hermes_home / FOLDERS[kind][0]
        path.parent.mkdir(exist_ok=True)
        path.write_text("ordinary\n", encoding="utf-8")
        assert _discover(kind, path, hermes_home, cfg)[1] == {}
        assert pack(ItemKind.HERMES_FILE, path, session_kind=kind).doc["object"]


def test_a_session_folder_is_one_whatever_names_its_hermes_home(pack, user_home, hermes_home):
    """The home itself given as a link, and a folder two profiles share."""
    named = user_home / "named-home"
    named.symlink_to(hermes_home)
    profile = hermes_home / "profiles" / "work"
    (profile / "cache").mkdir(parents=True)
    (hermes_home / "cache" / "exec").mkdir(parents=True)
    (profile / "cache" / "exec").symlink_to(hermes_home / "cache" / "exec")
    for home in (named, profile):
        path = home / "cache" / "exec" / "out.txt"
        path.write_text("ordinary\n", encoding="utf-8")
        own = make_cfg(user_home, home)
        assert _discover("exec_output", path, home, own)[1] == {}
        assert pack(ItemKind.HERMES_FILE, path, use=own, session_kind="exec_output").doc["object"]


# -- folders and single files ---------------------------------------------------------------------------------------


@pytest.mark.parametrize("credential", CREDENTIALS)
def test_a_file_of_a_folder_is_judged_as_it_is_read(credential, place, pack, store, user_home, monkeypatch):
    """★ Three changes between the scan and the read: a link in a file's place, a folder that is now a link, a key
    written into a file. Each is named as left behind, the rest travels."""
    root = user_home / "proj"
    for rel in ("keep.txt", "swapped.txt", "sub/id.txt", "key.txt"):
        (root / rel).parent.mkdir(parents=True, exist_ok=True)
        (root / rel).write_text(f"{rel}\n", encoding="utf-8")
    target = place(credential)
    place("~/.ssh/id.txt")

    def change():
        (root / "swapped.txt").unlink()
        os.link(target, root / "swapped.txt")
        shutil.rmtree(root / "sub")
        (root / "sub").symlink_to(user_home / ".ssh")
        (root / "key.txt").write_text("-----BEGIN OPENSSH PRIVATE KEY-----\nSECOND-NAME-SECRET\n", encoding="utf-8")

    _swap(filetree, "scan", monkeypatch, change)
    packed = pack(ItemKind.FILE_TREE, root)
    left = {n.path: n.why for n in packed.excluded}
    assert left == {"swapped.txt": CREDENTIALS[credential], "sub/id.txt": "secret", "key.txt": "secret"}
    assert SECRET not in _stored(store) and b"keep.txt" in _stored(store)


@pytest.mark.parametrize("credential", CREDENTIALS)
@pytest.mark.parametrize("late", [False, True])
def test_a_single_file_is_judged_as_it_is_read(late, credential, place, pack, store, user_home, monkeypatch):
    path = user_home / "extra.txt"
    path.write_text("ordinary\n", encoding="utf-8")
    target = place(credential)

    def change():
        path.unlink()
        os.link(target, path)

    if late:
        _swap(materialize, "check_source_file", monkeypatch, change)
    else:
        change()
    assert pack(ItemKind.EXTRA_FILE, path).doc["skipped"] == CREDENTIALS[credential]
    assert SECRET not in _stored(store)


def test_what_is_opened_is_a_regular_file_at_its_place(user_home, cfg):
    """No pipe, no folder, no link at the name or on the way, and the descriptor stands at the beginning."""
    root = user_home / "proj"
    (root / "real").mkdir(parents=True)
    (root / "real" / "a.txt").write_bytes(b"content")
    fd = policy.open_source_file(root / "real" / "a.txt", cfg, item_root=root)
    try:
        assert os.read(fd, 100) == b"content"
    finally:
        os.close(fd)
    os.mkfifo(root / "pipe")
    (root / "name").symlink_to("real/a.txt")
    for name, why in (("pipe", "special"), ("real", "special"), ("name", "symlink")):
        with pytest.raises(PolicyDenied) as refused:
            policy.open_source_file(root / name, cfg, item_root=root)
        assert refused.value.details["reason"] == why
    with pytest.raises(FileNotFoundError):
        policy.open_source_file(root / "none", cfg, item_root=root)
    cache = policy.SourceCheckCache()
    os.close(policy.open_source_file(root / "real" / "a.txt", cfg, item_root=root, cache=cache))
    (root / "real").rename(root / "moved")
    (root / "real").symlink_to("moved")
    with pytest.raises(PolicyDenied) as refused:  # the cache still says "real" is a folder; the open does not
        policy.open_source_file(root / "real" / "a.txt", cfg, item_root=root, cache=cache)
    assert refused.value.details["reason"] == "symlink"


def test_a_credential_that_gets_its_second_name_after_the_walk_is_known(place, pack, store, user_home, monkeypatch):
    """★ An ordinary pair makes the pack look at the credential places; only then the link appears. The credential had
    one name when it was seen."""
    root = user_home / "proj"
    root.mkdir()
    (root / "a.txt").write_text("ordinary\n", encoding="utf-8")
    os.link(root / "a.txt", root / "b.txt")
    (root / "z.txt").write_text("ordinary\n", encoding="utf-8")
    target = place("auth.json")

    def change():
        (root / "z.txt").unlink()
        os.link(target, root / "z.txt")

    _swap(filetree, "open_source_file", monkeypatch, change)
    packed = pack(ItemKind.FILE_TREE, root)
    assert {n.path: n.why for n in packed.excluded} == {"z.txt": "hermes"}
    assert SECRET not in _stored(store)


def test_what_is_left_out_for_its_size_comes_before_what_is_ignored(pack, user_home, hermes_home, monkeypatch):
    """The list in the pack is cut at a length: a file the copy lacks is not lost behind the ignored ones."""
    root = user_home / "proj"
    root.mkdir()
    for i in range(5):
        (root / f"{i}.log").write_text("x", encoding="utf-8")
    (root / ".gitignore").write_text("*.log\n", encoding="utf-8")
    (root / "z.bin").write_bytes(b"x" * 2000)
    monkeypatch.setattr(materialize, "DOC_LIST_CAP", 2)
    packed = pack(ItemKind.FILE_TREE, root, use=make_cfg(user_home, hermes_home, max_file_bytes=1000))
    assert [e["why"] for e in packed.doc["skipped"]] == ["size", "ignored"]


def test_windows_listings_carry_no_identity(place, pack, store, user_home, monkeypatch):
    """There ``DirEntry.stat`` answers 0 for the device, the file and its names: the walk asks the file itself."""
    root = user_home / "proj"
    names = {"~/.aws/credentials": "secret", "~/.netrc": "secret", "mcp-tokens/x.json": "hermes"}
    for i, name in enumerate(names):
        _link(place(name), root / f"{i}.txt")
    windows_listings(monkeypatch)
    packed = pack(ItemKind.FILE_TREE, root)
    assert {n.path: n.why for n in packed.excluded} == {f"{i}.txt": why for i, why in enumerate(names.values())}
    assert SECRET not in _stored(store)


def test_a_folder_that_may_be_passed_but_not_read_does_not_hide_a_file(user_home, cfg, monkeypatch):
    """Where the platform has no flag to open a folder for passing only (macOS): the file is opened by its name."""
    path = user_home / "sub" / "a.txt"
    path.parent.mkdir()
    path.write_bytes(b"content")
    real = os.open

    def refuse(name, flags, *args, **kwargs):
        if name == "sub":
            raise PermissionError(13, "not readable", name)
        return real(name, flags, *args, **kwargs)

    monkeypatch.setattr(policy.os, "open", refuse)
    monkeypatch.setattr(policy.os, "supports_dir_fd", {refuse})
    with pytest.raises(PermissionError):
        policy.open_source_file(path, cfg)
    monkeypatch.setattr(policy, "_BY_NAME", None)
    fd = policy.open_source_file(path, cfg)
    assert os.read(fd, 9) == b"content"
    os.close(fd)


# -- git ------------------------------------------------------------------------------------------------------------


@pytest.mark.parametrize("credential", CREDENTIALS)
@pytest.mark.parametrize("state", ["untracked", "staged", "tracked", "first", "late"])
def test_a_link_in_a_work_tree_stays_out_of_the_pack(
    state, credential, place, pack, git, user_home, tmp_path, monkeypatch
):
    """★ ``staged`` and ``tracked`` travelled before: only untracked files were compared with the credentials; so did
    whatever is staged in a repository without a commit (``first``). ``late`` appears after the check, before git reads
    the work tree."""
    r = RepoBuilder.init(user_home / "proj")
    r.write("keep.txt", "a\n")
    r.write("notes.txt", "committed\n")
    r.add_all()
    if state != "first":
        r.commit("one")
    target = place(credential)
    name = "notes.txt" if state == "tracked" else "new.txt"

    def change():
        (r.root / name).unlink(missing_ok=True)
        os.link(target, r.root / name)

    if state == "late":
        _swap(gitpack, "_scan_all", monkeypatch, change)
    else:
        change()
    if state in ("staged", "first"):
        r.add(name)
    packed = pack(ItemKind.GIT_REPO, r.root)
    assert (name, CREDENTIALS[credential]) in {(n.path, n.why) for n in packed.excluded}
    repo = ["--git-dir", str(tmp_path / "w" / "repo")]
    for commit in (packed.doc["index_commit"], packed.doc["worktree_commit"]):
        listed = git.out([*repo, "ls-tree", "-r", "--name-only", commit], cwd=None, spec=gitpack.RECEIVED).split()
        assert (name in listed) == (state == "tracked")
        if state == "tracked":
            text = git.out([*repo, "cat-file", "blob", f"{commit}:{name}"], cwd=None, spec=gitpack.RECEIVED)
            assert text.strip() == "committed"


@pytest.mark.parametrize("commits", [0, 1])
def test_a_key_that_only_the_index_holds_stays_out_of_the_pack(commits, pack, store, git, user_home, tmp_path):
    """★ Staged, then overwritten or deleted, also behind git's back: the work tree looks harmless, the index would have
    carried the key. What is staged and harmless travels, also a file that is only announced (``git add -N``)."""
    r = RepoBuilder.init(user_home / "proj")
    if commits:
        r.write("base.txt", "base\n")
        r.commit_all("one")
    key = "-----BEGIN PRIVATE KEY-----\nSECOND-NAME-SECRET\n"
    for name in ("over.txt", "gone.txt", "assumed.txt", "skipped.txt"):
        r.write(name, key)
    r.write("fine.txt", "staged\n")
    r.write("announced.txt", "announced\n")
    r.write("folder/a.txt", "x\n")
    r.write("folder/b.pem", "x\n")
    r.add("over.txt", "gone.txt", "fine.txt", "folder/a.txt", "folder/b.pem", "assumed.txt", "skipped.txt")
    r.run("add", "-N", "announced.txt")
    r.run("update-index", "--assume-unchanged", "assumed.txt")
    r.run("update-index", "--skip-worktree", "skipped.txt")
    for name in ("over.txt", "assumed.txt", "skipped.txt"):
        r.write(name, "harmless\n")
    r.write("fine.txt", "edited\n")
    r.remove("gone.txt")
    shutil.rmtree(r.root / "folder")
    r.write("folder", "a file now\n")
    packed = pack(ItemKind.GIT_REPO, r.root)
    withheld = {"over.txt", "gone.txt", "assumed.txt", "skipped.txt", "folder/b.pem"}
    assert {(n.path, n.why) for n in packed.excluded} == {(name, "secret") for name in withheld}
    assert (r.root / "over.txt").read_text(encoding="utf-8") == "harmless\n"
    repo = ["--git-dir", str(tmp_path / "w" / "repo")]
    base = ["base.txt"] if commits else []
    for commit, names in (
        (packed.doc["index_commit"], [*base, "fine.txt", "folder/a.txt"]),
        (packed.doc["worktree_commit"], ["announced.txt", *base, "fine.txt", "folder"]),
    ):
        listed = git.out([*repo, "ls-tree", "-r", "--name-only", commit], cwd=None, spec=gitpack.RECEIVED).split()
        assert listed == names


@pytest.mark.parametrize("commits", [0, 1])
def test_a_link_that_takes_the_place_of_a_tracked_folder_does_not_end_the_pack(commits, place, pack, git, user_home):
    r = RepoBuilder.init(user_home / "proj")
    r.write("a/x.txt", "x\n")
    r.add_all()
    if commits:
        r.commit("one")
    shutil.rmtree(r.root / "a")
    os.link(place("auth.json"), r.root / "a")
    packed = pack(ItemKind.GIT_REPO, r.root)
    assert {(n.path, n.why) for n in packed.excluded} == {("a", "hermes")}


def test_a_tracked_file_with_a_second_name_elsewhere_travels(place, pack, git, user_home, tmp_path, monkeypatch):
    """★ A backup by ``cp -al``, and credential places too large to read: what is left out of a repository arrives as
    the last commit has it, and on the way back that would replace the work where it came from. So a doubt is not
    enough, but it is said, once for all of them. A known credential beside them stays."""
    r = RepoBuilder.init(user_home / "proj")
    r.write("a.txt", "committed\n")
    r.commit_all("one")
    r.write("a.txt", "work of today\n")
    r.write("new.txt", "staged today\n")
    r.add("new.txt")
    (user_home / "backup").mkdir()
    for name in ("a.txt", "new.txt"):
        os.link(r.root / name, user_home / "backup" / name)
    os.link(place("proxy_token"), r.root / "token.txt")
    r.add("token.txt")
    packed = pack(ItemKind.GIT_REPO, r.root)
    assert ({(n.path, n.why) for n in packed.excluded}, packed.warnings) == ({("token.txt", "hermes")}, ())
    monkeypatch.setattr(policy, "LINKED_SCAN_MAX", len(policy.HERMES_CREDENTIAL_PATHS))
    packed = pack(ItemKind.GIT_REPO, r.root)
    assert {(n.path, n.why) for n in packed.excluded} == {("token.txt", "hermes")}
    (warning,) = packed.warnings
    assert warning.startswith("a.txt and 1 more went along although a second name (hard link)")
    repo = ["--git-dir", str(tmp_path / "w" / "repo")]
    text = git.out(
        [*repo, "cat-file", "blob", packed.doc["worktree_commit"] + ":a.txt"], cwd=None, spec=gitpack.RECEIVED
    )
    assert text.strip() == "work of today"


def test_blobs_are_judged_in_one_reading(git, user_home):
    """Large, empty, binary, and more of them than a pipe holds the names of; a blob git does not have is an error, not
    harmless."""
    r = RepoBuilder.init(user_home / "proj")
    key = b"-----BEGIN PRIVATE KEY-----\n"
    for i in range(3000):
        r.write(f"n{i}.txt", b"%d\n" % i if i % 100 else key + b"%d" % i)
    r.write("empty", b"")
    r.write("late", b"\0" * gitpack._SNIFF_BYTES + b"\n" + key)
    r.write("large", key + b"x\n" * 2_000_000)
    r.add_all()
    entries = [line.split() for line in r.out("ls-files", "-s").splitlines()]
    oids = {parts[3]: parts[1] for parts in entries}
    assert len(oids) == 3003
    secret = {*(f"n{i}.txt" for i in range(0, 3000, 100)), "large"}
    assert gitpack._secret_blobs(git, r.root, oids.values()) == {oids[name] for name in secret}
    with pytest.raises(gitpack.GitCommandError):
        gitpack._secret_blobs(git, r.root, [oids["n1.txt"], "0123456789abcdef0123456789abcdef01234567"])


def test_what_was_withheld_once_stays_withheld(pack, user_home, monkeypatch):
    """Two names that take turns: the pack ends, and both are out of it and named."""
    r = RepoBuilder.init(user_home / "proj")
    r.write("a.txt", "a\n")
    r.commit_all("one")
    real, looks = gitpack._scan_all, []

    def scan(*args, **kwargs):
        looks.append(1)
        assert len(looks) < 9
        for i in (0, 1):
            (r.root / f"{i}.pem").unlink(missing_ok=True)
        r.write(f"{len(looks) % 2}.pem", "x\n")
        return real(*args, **kwargs)

    monkeypatch.setattr(gitpack, "_scan_all", scan)
    packed = pack(ItemKind.GIT_REPO, r.root)
    assert {(n.path, n.why) for n in packed.excluded} == {("0.pem", "secret"), ("1.pem", "secret")}


def test_a_pack_looks_at_the_credential_places_before_and_after_git_reads(pack, user_home, monkeypatch):
    """★ Once for the new and the changed files together, and once more when git has read them: what became a credential
    in between is known then."""
    r = RepoBuilder.init(user_home / "proj")
    r.write("a.txt", "a\n")
    r.commit_all("one")
    r.write("a.txt", "b\n")
    late = r.write("n.txt", "x\n")
    (user_home / ".ssh").mkdir()
    real, state, walks = policy._credential_identities, gitpack.compute_state, []
    monkeypatch.setattr(policy, "_credential_identities", lambda *a: walks.append(1) or real(*a))

    def read(*args, **kwargs):
        result = state(*args, **kwargs)
        (user_home / ".ssh" / "k").symlink_to(late)
        return result

    monkeypatch.setattr(gitpack, "compute_state", read)
    packed = pack(ItemKind.GIT_REPO, r.root)
    assert ({(n.path, n.why) for n in packed.excluded}, len(walks)) == ({("n.txt", "secret")}, 2)


def test_a_tracked_folder_that_became_a_link_is_not_held_back(pack, git, user_home, tmp_path):
    """git reads nothing through the link: the files are deleted, the link travels as one, whatever it leads to."""
    r = RepoBuilder.init(user_home / "proj")
    r.write("sub/a.txt", "a\n")
    r.commit_all("one")
    (user_home / "other").mkdir()
    (user_home / "other" / "a.txt").write_text("-----BEGIN PRIVATE KEY-----\n", encoding="utf-8")
    shutil.rmtree(r.root / "sub")
    r.symlink("sub", str(user_home / "other"))
    packed = pack(ItemKind.GIT_REPO, r.root)
    assert (packed.excluded, packed.skipped, packed.warnings) == ((), (), ())
    listed = git.out(
        ["--git-dir", str(tmp_path / "w" / "repo"), "ls-tree", "-r", packed.doc["worktree_commit"]],
        cwd=None,
        spec=gitpack.RECEIVED,
    )
    assert listed.split() == ["120000", "blob", listed.split()[2], "sub"]


def test_files_that_come_and_go_do_not_send_git_back_to_the_start(pack, user_home, monkeypatch):
    """Only what the policy withholds does: a build that writes and deletes files all the time ends the pack all the
    same."""
    r = RepoBuilder.init(user_home / "proj")
    r.write("a.txt", "a\n")
    r.commit_all("one")
    real, looks = gitpack._scan_all, []

    def scan(*args, **kwargs):
        out = real(*args, **kwargs)
        looks.append(1)
        assert len(looks) < 9
        out.pathspecs.add(gitpack.encode_pathspec(b"tmp-%d" % len(looks)))
        return out

    monkeypatch.setattr(gitpack, "_scan_all", scan)
    pack(ItemKind.GIT_REPO, r.root)
    assert len(looks) == 2


# -- the open file, not its name --------------------------------------------------------------------------------------


@pytest.mark.parametrize("other_names", [0, 1])
@pytest.mark.parametrize("kind", ["folder", "extra", "session"])
def test_a_link_that_is_there_only_while_the_file_is_opened_is_known(
    kind, other_names, place, pack, store, user_home, hermes_home, monkeypatch
):
    """★ The name leads to the credential when it is opened and to the ordinary file before and after. Mutants:
    ``os.lstat(path)`` for ``os.fstat(fd)`` in ``open_source_file``; no comparison for a file with one name."""
    target = place("proxy_token")
    if other_names:
        _link(target, user_home / "one more name")
    path = {"folder": user_home / "plain/a.txt", "extra": user_home / "a.txt"}.get(
        kind, hermes_home / FOLDERS["exec_output"][0]
    )
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text("ordinary\n", encoding="utf-8")
    real, swapped = policy._open_place, []

    def opened(name: str) -> int:
        if os.path.basename(name) != path.name or swapped:
            return real(name)
        aside = user_home / "aside"
        path.rename(aside)
        os.link(target, path)
        try:
            return real(name)
        finally:
            path.unlink()
            aside.rename(path)
            swapped.append(name)

    monkeypatch.setattr(policy, "_open_place", opened)
    item = {"folder": ItemKind.FILE_TREE, "extra": ItemKind.EXTRA_FILE}.get(kind, ItemKind.HERMES_FILE)
    packed = pack(item, path.parent if kind == "folder" else path, session_kind="exec_output")
    assert swapped and SECRET not in _stored(store)
    assert "hermes" in {
        packed.doc["skipped"] if kind != "folder" else e["why"] for e in packed.doc.get("excluded", [0])
    }


def test_secrets_that_keep_appearing_do_not_keep_git_reading(pack, git, user_home, tmp_path, monkeypatch):
    """★ A process that writes a new key all the time: every look finds one more. One reading by git is enough: what the
    policy refuses afterwards leaves the trees again. Mutant: read the work tree again while something is refused."""
    repo = RepoBuilder.init(user_home / "proj")
    repo.write("a.txt", "one\n")
    repo.write("tracked.txt", "one\n")
    repo.commit_all("one")
    repo.write("a.txt", "two\n")
    real, looks = gitpack._scan_all, []

    def look(*args, **kwargs):
        out = real(*args, **kwargs)
        assert len(looks) < 5, "it reads on and on"
        looks.append(1)
        repo.write(f"key{len(looks)}.pem", "-----BEGIN PRIVATE KEY-----\n")
        repo.write("tracked.txt", "-----BEGIN PRIVATE KEY-----\n")
        return out

    monkeypatch.setattr(gitpack, "_scan_all", look)
    packed = pack(ItemKind.GIT_REPO, repo.root)
    assert len(looks) == 2
    where = ["--git-dir", str(tmp_path / "w" / "repo")]
    tree = git.out(
        [*where, "ls-tree", "-r", "--name-only", packed.doc["worktree_tree"]], cwd=None, spec=gitpack.RECEIVED
    )
    assert tree.split() == ["a.txt", "tracked.txt"]
    blob = [*where, "cat-file", "blob", packed.doc["worktree_tree"] + ":tracked.txt"]
    assert git.out(blob, cwd=None, spec=gitpack.RECEIVED) == "one"
    assert {(n.path, n.why) for n in packed.excluded} == {("key1.pem", "secret"), ("tracked.txt", "secret")}
