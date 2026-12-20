"""4.2.6 against Hermes' gateway: every folder of a member profile's home in which Hermes opens, writes or locks a file
while it dispatches a member's routed Discord message is one the look sweeps, or the file is one the look names, and
every such file spoiled is named before the dispatch reaches it (#738 point 1, as a class, on the dispatch path).

The class review of 4.2.6 (executed on main, 1.0.6 and 0.23.2) found two files outside every folder of the look that
the gateway opens on its event loop in a member's routed dispatch: ``runtime/active_sessions.json`` and its lock
(``hermes_cli/active_sessions.py``: ``flock`` without a time limit, at every message that starts a turn) and
``state/rich_sent_index.json`` (``gateway/rich_sent_store.py``, at a member's reply to the bot). A FIFO there, or the
lock held by another process, passed the check and stopped the gateway's event loop, every server and profile with it.
The contract test of 4.2.6 recorded the agent's turn only (``turn_probe.py``: an ``AIAgent`` built by hand), not the
gateway's dispatch, and could not see them.

Here a fresh Hermes process dispatches two messages of a member on Hermes' own path (``dispatch_probe.py``: a real
``GatewayRunner``, the handler it installs on the bot's adapter, ``_handle_message`` in the member profile's runtime
scope, the plugin's own gate, the session claim, the turn against a local stand-in for the model, the delivery; the
second message a reply to the bot's answer) while every file it opens, writes by its name or locks, every path it asks
about and every folder it lists under the member home is recorded. A candidate file is then put at every place it
asked about and found nothing, and the dispatch runs again, until no new place is asked about; the markers whose mere
presence stops the dispatch get a round each. The rule the look keeps is the folder, not the name: every folder
holding a file the dispatch touched is one the look sweeps (``hermes_api.STATE_FOLDERS`` and the top of the home:
every FIFO, device or link into /proc, /sys or /dev there is a finding), or the file is one the look names. A folder a
later Hermes touches in a member's dispatch shows here first.
"""

from __future__ import annotations

import fcntl
import json
import os
import subprocess
import sys
import threading
from http.server import ThreadingHTTPServer
from pathlib import Path, PurePosixPath

import pytest
from fakes.hermes_homes import PLUGIN, install_plugin

from contract.test_with_plugin import _store_activate
from contract.test_without_plugin import OP, _enable, _forget_plugin_modules, build_world

PROBE = Path(__file__).with_name("dispatch_probe.py")
TESTS = Path(__file__).resolve().parents[1]
PLUGIN_ROOT = TESTS.parent
ROUNDS = 6
SEEDS = {"status_phrases.yaml": "status: [one]\n", "SOUL.md": "You are the members' helper.\n"}
CANDIDATE_TEXT = {".json": '{"candidate": {}}', ".yaml": "{}\n", ".yml": "{}\n", ".md": "x\n"}
# Markers whose presence alone changes what the dispatch does, so no candidate goes there in the rounds above: each
# gets a round of its own. ``gateway.parked`` (``hermes_cli/profiles.py:profile_is_parked``, never opened) takes the
# profile out of the served set; ``ESTOP`` (``agent/estop.py``: read whole for its reason) pauses every turn.
MARKERS = {"gateway.parked": "", "ESTOP": '{"reason": "candidate"}'}
OVERSIZE = 64 << 20          # above every bound the look keeps for one file; a sparse file, no disk
ANSWER = "Hello from the stand-in model."


def _model_server():
    sys.path.insert(0, str(Path(__file__).parent))
    from standin_model import Model

    server = ThreadingHTTPServer(("127.0.0.1", 0), Model)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    return server


def _model_in(member: Path, port: int) -> None:
    """The member profile's model: the local stand-in (an OpenAI-compatible endpoint on this host, which Hermes reaches
    without credentials), written through Hermes' own writer."""
    from hermes_cli.config import atomic_config_replace, read_user_config_raw
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    path = member / "config.yaml"
    token = set_hermes_home_override(str(member))
    try:
        doc = read_user_config_raw(path)
        doc["model"] = {"default": "test-model", "base_url": f"http://127.0.0.1:{port}/v1"}
        atomic_config_replace(path, doc)
    finally:
        reset_hermes_home_override(token)


def _world(hermes, tmp_path: Path, monkeypatch, port: int) -> tuple[Path, Path]:
    """``(root, member home)``: the contract world with the plugin in the default profile, the server activated in
    its store, the member profile on the stand-in model and a few files a member home holds; the member profile
    passes the plugin's check."""
    w = build_world(hermes, tmp_path, monkeypatch)
    root = Path(w.root)
    member = root / "profiles" / "members"
    install_plugin(root / "plugins" / PLUGIN)
    _enable(root, operators=(OP,))
    _store_activate(w)
    _model_in(member, port)
    for where, text in SEEDS.items():
        (member / where).parent.mkdir(parents=True, exist_ok=True)
        (member / where).write_text(text, encoding="utf-8")
    from dsp import manage
    from dsp.managed import restricted

    assert manage.serves_members("members", root)
    check = restricted.check("members", root)
    assert check.ok, check.problems
    _forget_plugin_modules()
    return root, member


def _dispatch(hermes, root: Path, member: Path, out: Path, port: int, gate: str = "on", timeout: int = 900) -> dict:
    """What the probe recorded; ``{"hung": True}`` where it did not end within ``timeout`` seconds."""
    env = {**os.environ, "HERMES_HOME": str(root),
           "PYTHONPATH": os.pathsep.join((str(hermes.src), str(PLUGIN_ROOT), str(TESTS))),
           "HERMES_DISABLE_LAZY_INSTALLS": "1"}
    try:
        proc = subprocess.run([sys.executable, str(PROBE), str(member), str(out), str(port), gate], env=env,
                              capture_output=True, text=True, timeout=timeout, check=False)
    except subprocess.TimeoutExpired:
        return {"hung": True}
    assert proc.returncode == 0 and out.exists(), (proc.stdout[-2000:], proc.stderr[-4000:])
    data = json.loads(out.read_text(encoding="utf-8"))
    data["stderr"] = proc.stderr[-6000:]
    return data


def _own(where: str) -> bool:
    """The plugin's own copy (its code: whoever can write the home can change it, as the check says) or its working
    directory, which the check holds empty but for its repository (``workspace.inspect``)."""
    return where.startswith(("plugins/ctx_discord_policy/", "ctx_discord_policy/workspace/"))


def _candidates(member: Path, data: dict) -> dict[str, str]:
    named = set(data["asked"]) | set(data["opened"]) | set(data["listed"])
    folders = {str(parent) for where in named for parent in PurePosixPath(where).parents if str(parent) != "."}
    out = {}
    for where in sorted(named - folders):
        if _own(where) or where in MARKERS or (member / where).exists() or (member / where).is_symlink():
            continue
        out[where] = CANDIDATE_TEXT.get(PurePosixPath(where).suffix, "")
    return out


KEYS = ("opened", "written", "locked", "tried", "sqlite")


@pytest.fixture(scope="module")
def dispatched(hermes, tmp_path_factory):
    """``(root, member home, {"opened", "written", "locked", "tried", "sqlite": sets of paths})``: two messages of a
    member dispatched on Hermes' own path, recorded until no new place is asked about, and once with each marker."""
    tmp_path = tmp_path_factory.mktemp("dispatch-reads")
    server = _model_server()
    port = server.server_address[1]
    with pytest.MonkeyPatch.context() as monkeypatch:
        root, member = _world(hermes, tmp_path, monkeypatch, port)
        found: dict[str, set] = {key: set() for key in KEYS}
        placed: set[str] = set()
        rounds = []

        def record(number, gate):
            data = _dispatch(hermes, root, member, tmp_path / f"round-{number}.json", port, gate)
            assert not data.get("hung") and data["error"] is None, data
            for key in KEYS:
                found[key] |= set(data[key])
            rounds.append({key: data[key] for key in KEYS + ("answers", "sent")})
            return data

        for number in range(ROUNDS):
            # the first round runs the whole path, the plugin's gate included; the later ones hold candidates the
            # plugin's check refuses (a gateway.json with settings, skill bundles), so its gate is not asked there
            data = record(number, "on" if number == 0 else "off")
            assert data["answers"] == [ANSWER, ANSWER], data["stderr"]      # both turns ran to the stand-in's answer
            put = _candidates(member, data)
            rounds[-1]["candidates"] = sorted(put)
            if not set(put) - placed:
                break
            placed |= set(put)
            for where, text in put.items():
                (member / where).parent.mkdir(parents=True, exist_ok=True)
                (member / where).write_text(text, encoding="utf-8")
        else:
            pytest.fail(f"Hermes asked about new places in each of {ROUNDS} rounds: {rounds[-1]['candidates']}")
        for number, (where, text) in enumerate(MARKERS.items(), start=ROUNDS):
            (member / where).write_text(text, encoding="utf-8")
            try:
                record(number, "off")
            finally:
                (member / where).unlink()
        hermes.write_report("dispatch-reads", {key: sorted(value) for key, value in found.items()} | {"rounds": rounds})
        yield root, member, found
        _forget_plugin_modules()
    server.shutdown()


def _touched(found: dict) -> set[str]:
    return {where for key in ("opened", "written", "locked", "sqlite") for where in found[key] if not _own(where)}


def test_every_file_the_gateway_reads_in_a_members_dispatch_is_one_the_look_names(dispatched):
    """Every file the gateway opens for reading in the dispatch (its own state, the registry of active sessions, the
    index of sent messages, the salt of its log, the session database) is one the look lists, so its kind, size and
    link are bounded. Red on 4.2.6 before the class review: ``runtime/active_sessions.json``,
    ``state/rich_sent_index.json``, ``log_hash_salt``, ``ESTOP``, ``state.db``."""
    from dsp import hermes_api

    _root, member, found = dispatched
    assert {"config.yaml", "runtime/active_sessions.json", "state/rich_sent_index.json"} <= found["opened"], \
        sorted(found["opened"])                                    # the recording sees the gateway's reads
    named = {str(path.relative_to(member)) for path in hermes_api.home_paths(member)}
    missed = sorted(where for where in found["opened"] | found["sqlite"] if not _own(where) and where not in named)
    assert not missed, missed


def test_every_folder_the_gateway_touches_in_a_members_dispatch_is_swept_or_its_files_named(dispatched):
    """The rule of the look: a folder in which the gateway opens, writes by its name or locks a file in a member's
    dispatch is one the look sweeps (the top of the home and ``hermes_api.STATE_FOLDERS``), or each file the dispatch
    touched there is one the look names by itself. Red on 4.2.6 before the class review: ``runtime``, ``state``."""
    from dsp import hermes_api

    _root, member, found = dispatched
    swept = {"."} | set(hermes_api.STATE_FOLDERS)
    named = {str(path.relative_to(member)) for path in hermes_api.home_paths(member)}
    missed = sorted(where for where in _touched(found)
                    if str(PurePosixPath(where).parent) not in swept and where not in named)
    assert not missed, missed


def test_every_blocking_lock_of_a_members_dispatch_is_one_the_look_asks(dispatched):
    """Every file on which the gateway takes a lock without a time limit in the dispatch is one of
    ``hermes_api.LOCKED_FILES``, whose lock the look asks without waiting. Red on 4.2.6 before the class review:
    ``runtime/active_sessions.lock``."""
    from dsp import hermes_api

    _root, _member, found = dispatched
    assert "runtime/active_sessions.lock" in found["locked"], sorted(found["locked"])
    assert not sorted(set(found["locked"]) - set(getattr(hermes_api, "LOCKED_FILES", ()))), sorted(found["locked"])


def _held_elsewhere(path: Path) -> subprocess.Popen:
    """A process of its own that holds ``path``'s ``flock`` until it is killed."""
    holder = subprocess.Popen([sys.executable, "-c", "import fcntl, sys, time; f = open(sys.argv[1], 'a+b'); "
                               "fcntl.flock(f, fcntl.LOCK_EX); print('held', flush=True); time.sleep(600)", str(path)],
                              stdout=subprocess.PIPE, text=True)
    assert holder.stdout.readline().strip() == "held"
    return holder


@pytest.mark.parametrize("kind", ["fifo", "dev-zero", "oversize", "held"])
def test_the_look_names_each_file_of_a_members_dispatch_spoiled(dispatched, monkeypatch, kind):
    """At every file the dispatch touched, a FIFO (an open for reading or writing waits for the other end: the
    dispatch hangs, on the event loop for the gateway's own files); at every file it read, a link to /dev/zero (read
    without end) and, where it read the file whole, one larger than every bound; at every file it locked without a time
    limit, the lock held by another process: each is named by the look, so the check fails before the dispatch
    reaches the file. Red on 4.2.6 before the class review: the files of ``runtime/`` and ``state/``,
    ``log_hash_salt``, ``ESTOP`` (too large), the held lock."""
    from dsp import hermes_api

    _root, member, found = dispatched
    if kind == "dev-zero" and not os.path.exists("/dev/zero"):
        pytest.skip("no /dev/zero")
    held = getattr(hermes_api, "HELD", "held by another process")
    monkeypatch.setattr(hermes_api, "HELD_AFTER_OTHER", 2.0, raising=False)  # how long it must last: test_registry_lock
    places = {"fifo": _touched(found), "dev-zero": found["opened"], "oversize": found["opened"],
              "held": found["locked"]}[kind]
    missed = []
    for where in sorted(w for w in places if not _own(w)):
        path = member / where
        if kind == "oversize" and not hermes_api.read_whole(member, path):
            continue                         # read in pages (SQLite), not whole: its kind is bounded, not its size
        saved = None
        if kind != "held" and (path.is_symlink() or path.exists()):
            if path.is_dir():
                continue                     # opened as a file in one round, a folder now
            saved = path.with_name(path.name + ".saved-by-test")
            os.replace(path, saved)
        path.parent.mkdir(parents=True, exist_ok=True)
        holder = None
        try:
            if kind == "fifo":
                os.mkfifo(path)
                expected = "a FIFO"
            elif kind == "dev-zero":
                path.symlink_to("/dev/zero")
                expected = "a character device"
            elif kind == "oversize":
                with open(path, "wb") as out:
                    out.truncate(OVERSIZE)
                expected = hermes_api.TOO_LARGE
            else:
                holder = _held_elsewhere(path)
                expected = held
            found_now = hermes_api.home_unreadable(member)
            if (path, expected) not in found_now:
                missed.append((where, found_now[:3]))
        finally:
            if holder is not None:
                holder.kill()
                holder.wait()
            elif path.is_symlink() or path.exists():
                os.unlink(path)
            if saved is not None:
                os.replace(saved, path)
    assert not missed, missed


def test_a_folder_the_look_cannot_list_hides_no_file_of_a_members_dispatch(dispatched, monkeypatch):
    """For every folder holding a file the dispatch touched, that folder made unlistable (stood in for: the tests run
    as root) is named, or the files are ones the look names by themselves (the gateway opens them by name, which a
    process that may search a folder and not list it can do)."""
    from dsp import hermes_api

    _root, member, found = dispatched
    touched = _touched(found)
    real = os.scandir
    missed = []
    for folder in sorted({str(PurePosixPath(where).parent) for where in touched}):
        target = member / folder if folder != "." else member

        def scandir(path=".", target=target):
            if os.fspath(path) == os.fspath(target):
                raise PermissionError(13, "Permission denied", os.fspath(path))
            return real(path)
        monkeypatch.setattr(os, "scandir", scandir)
        try:
            found_now = hermes_api.home_unreadable(member)
            named = {str(path.relative_to(member)) for path in hermes_api.home_paths(member)}
        finally:
            monkeypatch.setattr(os, "scandir", real)
        inside = [where for where in touched if str(PurePosixPath(where).parent) == folder]
        if (target, hermes_api.UNLISTED) not in found_now and not all(where in named for where in inside):
            missed.append((folder, [where for where in inside if where not in named]))
    assert not missed, missed


@pytest.mark.parametrize("spoil", ["fifo at runtime/active_sessions.json", "lock of runtime/active_sessions.lock held",
                                   "fifo at state/rich_sent_index.json"])
def test_a_members_dispatch_with_the_gateways_own_files_spoiled_is_refused_and_does_not_hang(hermes, tmp_path,
                                                                                            monkeypatch, spoil):
    """End to end, on Hermes' own dispatch path with the plugin's gate: the member's messages (the second a reply to
    the bot, which reads the index of sent messages) with the gateway's own registry, its lock or its index spoiled
    are refused by the plugin before the gateway reaches the file, and the dispatch ends; no turn runs. Red on 4.2.6
    before the class review: the dispatch hangs (the class review: the gateway's event loop stops)."""
    server = _model_server()
    port = server.server_address[1]
    holder = None
    try:
        root, member = _world(hermes, tmp_path, monkeypatch, port)
        control = _dispatch(hermes, root, member, tmp_path / "control.json", port)
        assert control.get("answers") == [ANSWER, ANSWER], control         # the world serves the member's turns
        where = spoil.split(" at ")[-1] if " at " in spoil else "runtime/active_sessions.lock"
        path = member / where
        path.parent.mkdir(parents=True, exist_ok=True)
        if spoil.startswith("fifo"):
            if path.exists():
                path.unlink()
            os.mkfifo(path)
        else:
            holder = _held_elsewhere(path)
        spoiled = _dispatch(hermes, root, member, tmp_path / "spoiled.json", port, timeout=120)
        assert not spoiled.get("hung"), f"the dispatch hung with {spoil}"
        assert spoiled["error"] is None and not any(spoiled["answers"]), spoiled
    finally:
        if holder is not None:
            holder.kill()
            holder.wait()
        server.shutdown()
        _forget_plugin_modules()


def _leased_elsewhere(path: Path, kind: str) -> "subprocess.Popen | None":
    """A process of its own that holds a lease of ``kind`` (``F_RDLCK``, ``F_WRLCK``) on ``path`` and ignores the
    kernel's signal to let it go; None where the kernel grants none here."""
    flags = "os.O_RDONLY" if kind == "F_RDLCK" else "os.O_WRONLY"
    holder = subprocess.Popen([sys.executable, "-c", "import fcntl, os, signal, sys, time; "
                               "signal.signal(signal.SIGIO, signal.SIG_IGN); "
                               f"fd = os.open(sys.argv[1], {flags}); fcntl.fcntl(fd, fcntl.F_SETLEASE, fcntl.{kind}); "
                               "print('held', flush=True); time.sleep(600)", str(path)],
                              stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    if holder.stdout.readline().strip() == "held":
        return holder
    holder.kill()
    holder.wait()
    return None


def test_a_lease_another_process_holds_is_seen_by_an_open_that_does_not_wait_and_not_by_f_getlease(tmp_path):
    """A write lease another process holds on a file Hermes reads in a member's turn (a blocking open for reading waits
    for it 45 s, ``/proc/sys/fs/lease-break-time``, again at every take; the class review of 4.2.6, executed on main,
    at ``SOUL.md``) is named by the look, which asks with an open that does not wait. Not with ``F_GETLEASE``: that
    names the lease of the caller's own open file only (``F_UNLCK`` while another process holds a read lease), and
    asking it about a write lease needs an open, which waits. A read lease holds Hermes' writes, not its reads, and
    passes. Executed where the kernel grants leases (as root, or as the file's owner). Red on 4.2.6 before the class
    review: no finding."""
    if not hasattr(fcntl, "F_SETLEASE"):
        pytest.skip("no leases on this platform")
    from dsp import hermes_api

    home = tmp_path / "members"
    home.mkdir()
    path = home / "SOUL.md"
    path.write_text("x\n", encoding="utf-8")
    holder = _leased_elsewhere(path, "F_RDLCK")
    if holder is None:
        pytest.skip("the kernel grants no lease here")
    try:
        fd = os.open(path, os.O_RDONLY)
        try:
            assert fcntl.fcntl(fd, fcntl.F_GETLEASE) == fcntl.F_UNLCK
        finally:
            os.close(fd)
        assert hermes_api.home_unreadable(home) == []
    finally:
        holder.kill()
        holder.wait()
    holder = _leased_elsewhere(path, "F_WRLCK")
    if holder is None:
        pytest.skip("the kernel grants no write lease here")
    try:
        assert hermes_api.home_unreadable(home) == [(path, getattr(hermes_api, "HELD", "held by another process"))]
    finally:
        holder.kill()
        holder.wait()
        _forget_plugin_modules()
