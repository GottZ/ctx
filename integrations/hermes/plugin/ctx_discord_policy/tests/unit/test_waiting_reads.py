"""What the plugin reads of a profile's home, or has Hermes read, is looked at before anything opens it (#738, point 1).

Hermes opens its files without looking at what they are: a FIFO without a writer holds the caller, a device is read
without end. The look at a member profile's home names such a file at the places the check has Hermes open; what the plugin
reads outside that look (an operators' profile, the profiles ``release`` gives back) is refused where it is read; and what
only Hermes reads, state of its own, is named by its kind.
"""

from __future__ import annotations

import argparse
import os
import socket
import tempfile
from pathlib import Path

import pytest
from unit.test_manage import BOT, GUILD, OP, ROLE, roles, world  # noqa: F401  (fixture)
from unit.test_member_home_bounds import _in_time

from dsp import cli, hermes_api, manage
from dsp.managed import ledger, restricted

# Hermes' own state in a profile's home: what the independent check of #737 found a turn waiting on, what Hermes reads as
# it dispatches a message, and a name no release has.
STATE = ["models_dev_cache.json", "cache/prompt_cache_routes.json", "cache/local_endpoint_probes.json",
         "cache/image_token_costs.json", "cache/tool_discovery_cache.json", "bot-desktop/lease.json",
         "runtime/active_sessions.json", "state/rich_sent_index.json", "cache/something-new", "something-new"]


def _spoil(path, how):
    path.parent.mkdir(parents=True, exist_ok=True)
    if how == "a FIFO":
        os.mkfifo(path)
    else:
        path.symlink_to({"a character device": "/dev/zero", hermes_api.VIRTUAL: "/proc/self/status"}[how])


@pytest.mark.parametrize("how", ["a FIFO", "a character device", "a link into /proc, /sys or /dev"])
@pytest.mark.parametrize("name", [*STATE, ".managed", "SOUL.md"])
def test_a_file_hermes_would_wait_on_fails_the_member_profile_at_once(world, name, how):
    """Red on 4.2.8 but for ``SOUL.md``: the check passed, and the member's turn waited."""
    path = world.home("members") / name
    _spoil(path, how)
    result = _in_time(lambda: restricted.check("members", world.root), 30)
    assert len(result.problems) == 1 and result.problems[0].startswith(f"{path} is {how}"), result.problems


@pytest.mark.parametrize("name", STATE)
def test_state_of_hermes_as_it_really_is_fails_nothing(world, name):
    """A file, also a large one, a link to one or to ``/dev/null`` (a cache somebody turned off), a folder: no finding."""
    home = world.home("members")
    path = home / name
    path.parent.mkdir(parents=True, exist_ok=True)
    with open(path, "wb") as out:
        out.truncate(20 << 20)                                                  # the plugin catalog has 7 MB
    assert hermes_api.home_unreadable(home) == []
    path.rename(home.parent / "elsewhere")
    path.symlink_to(home.parent / "elsewhere")
    assert hermes_api.home_unreadable(home) == []
    path.unlink()
    path.symlink_to("/dev/null")
    assert hermes_api.home_unreadable(home) == []
    path.unlink()
    path.mkdir()
    (path.parent / "gone").symlink_to("nowhere")
    assert hermes_api.home_unreadable(home) == []


def test_a_socket_and_a_busy_state_folder_are_no_finding(world, monkeypatch):
    home = world.home("members")
    monkeypatch.chdir(home)                                                     # a socket's path is short
    with socket.socket(socket.AF_UNIX) as sock:
        sock.bind("gateway.sock")
        assert hermes_api.home_unreadable(home) == []
    monkeypatch.setattr(hermes_api, "HOME_ENTRIES", 200)                        # no bound here: each entry is looked at
    (home / "cache").mkdir()
    for n in range(300):
        (home / "cache" / f"f{n}").touch()
    assert hermes_api.home_unreadable(home) == []
    fifos = [home / "cache" / f"q{n}" for n in range(9)]
    for path in fifos:
        os.mkfifo(path)
    assert hermes_api.home_unreadable(home) == [(path, "a FIFO") for path in fifos]


# Folders of a profile's home Hermes opens files in by their names: its state, the YAML of a turn, saved logins, plugins.
NAMED_IN = [*hermes_api.STATE_FOLDERS, *hermes_api.HOME_YAML_FOLDERS, *hermes_api.LEFT_CORE_FOLDERS, hermes_api.CONFIG_COPIES,
            "plugins", "plugins/platforms", "skills", "skills/.hub", "skills/notes"]


@pytest.mark.parametrize("name", NAMED_IN, ids=lambda name: name or "the home")
def test_a_folder_the_check_cannot_list_is_named_wherever_hermes_opens_a_file_by_its_name(world, monkeypatch, name):
    """A process may search a folder it cannot list (mode 0300), and Hermes opens what it keeps there by a name it knows: a
    FIFO there is waited on, and the look, which lists, saw nothing (the independent check of 4.2.9: a state folder; the
    reading of its fix: ``skills/.curator_state`` and ``skills/.hub/lock.json``, which name skills by their paths).
    Red before for each but ``weixin/accounts``. Simulated: root lists everything."""
    home = world.home("members")
    folder = home / name if name else home
    folder.mkdir(parents=True, exist_ok=True)
    os.mkfifo(folder / "known.yaml")
    real = os.scandir

    def scandir(path="."):
        if Path(path) == folder:
            raise PermissionError(13, "Permission denied", str(path))
        return real(path)
    monkeypatch.setattr(os, "scandir", scandir)
    assert hermes_api.home_unreadable(home) == [(folder, hermes_api.UNLISTED)]
    text, = restricted.home_blocked(home)
    assert text.startswith(f"{folder} is a folder the check cannot list: the check cannot see what kind of files are in it"), text
    assert text.endswith("let the gateway's user list the folder, or remove it"), text


@pytest.mark.skipif(not hasattr(os, "geteuid") or os.geteuid() == 0, reason="root may list any folder")
@pytest.mark.parametrize("name", ["cache", "skins", "backups/config"])
def test_a_folder_that_may_be_searched_and_not_listed_is_named_on_a_real_file_system(world, name):
    folder = world.home("members") / name
    folder.mkdir(parents=True, exist_ok=True)
    os.mkfifo(folder / "known.json")
    folder.chmod(0o300)
    try:
        assert os.path.exists(folder / "known.json")                            # by its name it is there
        assert hermes_api.home_unreadable(world.home("members")) == [(folder, hermes_api.UNLISTED)]
    finally:
        folder.chmod(0o700)


def test_a_folder_of_bundles_that_cannot_be_listed_is_none_without_bundles(tmp_path, monkeypatch):
    """``HERMES_BUNDLES_DIR`` may name any folder; a glob over one that cannot be listed finds nothing and says nothing."""
    monkeypatch.setenv("HERMES_BUNDLES_DIR", str(tmp_path / "bundles"))
    assert hermes_api.bundle_names(tmp_path) == frozenset()
    (tmp_path / "bundles").mkdir()
    assert hermes_api.bundle_names(tmp_path) == frozenset()

    def refuse(path=".", *args):
        raise PermissionError(13, "Permission denied", str(path))
    monkeypatch.setattr(os, "scandir", refuse)
    monkeypatch.setattr(os, "listdir", refuse)
    assert hermes_api.bundle_names(tmp_path) is None


@pytest.mark.parametrize("name", ["cache/revoked-skills.json", ".hub/lock.json", "skills/.hub/lock.json",
                                  "skills/notes/.hub/lock.json"])
def test_what_hermes_asks_about_revoked_skills_is_looked_at_and_may_grow(tmp_path, name):
    """Hermes main (a223631c1d15) reads the list of revoked skills and the hub's record of installed ones while the check
    runs. It writes both itself and they grow: only what it may read of the home together bounds them. Red on 4.2.9: the
    record was not looked at but below ``skills/``, and there not for its size."""
    home = tmp_path / "members"
    path = home / name
    path.parent.mkdir(parents=True)
    assert name.startswith("skills/notes") or path in hermes_api.home_paths(home)       # Hermes opens it without asking
    with path.open("wb") as grown:
        grown.truncate(4 * hermes_api.SMALL_FILE_LIMIT)
    assert path in hermes_api.home_paths(home) and hermes_api.home_paths(home).count(path) == 1
    assert hermes_api.home_unreadable(home) == []
    with path.open("wb") as grown:
        grown.truncate(hermes_api.HOME_READ_BYTES + 1)
    assert hermes_api.home_unreadable(home) == [(path, hermes_api.TOO_MUCH)]
    path.unlink()
    path.symlink_to("/proc/version")
    assert hermes_api.home_unreadable(home) == [(path, hermes_api.VIRTUAL)]
    path.unlink()
    os.mkfifo(path)
    assert hermes_api.home_unreadable(home) == [(path, "a FIFO")]


def test_json_hermes_could_not_hold_is_named_and_other_large_files_are_not(world):
    home = world.home("members")
    for name in ("state.db", "cache/thumbs.bin", "cache/routes.json"):
        (home / name).parent.mkdir(exist_ok=True)
        with open(home / name, "wb") as out:                                    # sparse: no disk
            out.truncate(hermes_api.HOME_READ_BYTES + 1)
    (home / "cache" / "linked.bin").symlink_to(home / "state.db")
    assert hermes_api.home_unreadable(home) == [(home / "cache" / "routes.json", hermes_api.TOO_MUCH)]
    with open(home / ".managed", "wb") as out:                                  # read whole while the check runs
        out.truncate(hermes_api.SMALL_FILE_LIMIT + 1)
    assert hermes_api.home_unreadable(home) == [(home / ".managed", hermes_api.TOO_LARGE)]


@pytest.mark.parametrize("name", ["config.yaml", ".managed"])
def test_a_configuration_hermes_would_wait_on_is_refused_where_it_is_read_and_written(tmp_path, name):
    """The one reader and the one writer of a profile's configuration, for every caller. Without Hermes here: refused
    before Hermes is needed; the contract suite shows Hermes waiting. Red on 4.2.8: no refusal."""
    for how in ("a FIFO", "a character device", hermes_api.VIRTUAL):
        home = tmp_path / how.replace(" ", "-").replace("/", "")
        _spoil(home / name, how)
        with pytest.raises(hermes_api.ConfigNotWritable, match="Hermes would wait on it"):
            _in_time(lambda home=home: hermes_api.read_config_raw(home), 30)
    hermes_api._refuse_what_waits(tmp_path / "nothing-there")
    folder = tmp_path / "a-folder"
    (folder / name).mkdir(parents=True)
    hermes_api._refuse_what_waits(folder)                                       # nothing waits on it: Hermes' open fails
    if os.path.isdir("/dev/shm") and os.access("/dev/shm", os.W_OK):            # files as in any other folder
        with tempfile.TemporaryDirectory(dir="/dev/shm") as shared:
            (Path(shared) / "real").write_text("{}", encoding="utf-8")
            (tmp_path / "linked").mkdir()
            (tmp_path / "linked" / name).symlink_to(Path(shared) / "real")
            hermes_api._refuse_what_waits(tmp_path / "linked")
    home = tmp_path / "large"
    home.mkdir()
    with open(home / name, "wb") as out:                                        # sparse: no disk
        out.truncate(hermes_api.HOME_READ_BYTES + 1)
    with pytest.raises(hermes_api.ConfigNotWritable, match="would read it whole"):
        hermes_api.read_config_raw(home)


def test_an_operators_profile_that_cannot_be_read_keeps_its_servers_out_and_the_run_goes_on(world, monkeypatch):
    """The look is for member profiles; an operators' profile is refused by the reader, and the apply names it."""
    manage.activate(BOT, GUILD, by=OP, member_role=ROLE, members_profile="members", root=world.root)
    world.make_profile("owner", {"model": {"default": "m"}})
    real = hermes_api.read_config_raw

    def read(home):
        hermes_api._refuse_what_waits(home)                # the fake world has its own reader; this is Hermes' door
        return real(home)
    monkeypatch.setattr(hermes_api, "read_config_raw", read)
    (world.home("owner") / "config.yaml").unlink()
    os.mkfifo(world.home("owner") / "config.yaml")
    report = _in_time(lambda: manage.set_profiles(BOT, GUILD, by=OP, operators="owner", root=world.root), 30)
    assert any("profile 'owner'" in p and "is a FIFO" in p for p in report.problems), report.problems


@pytest.mark.parametrize("fails", ["read", "write", "write, once the file is replaced"])
def test_release_gives_back_every_profile_it_can_and_keeps_the_record_of_the_others(world, monkeypatch, fails):
    """One profile whose file cannot be read or written ended the release, and what it had given back before was not
    recorded. Red on 4.2.8: the error ended it. Hermes' writer can also fail after it wrote: the report says so."""
    manage.activate(BOT, GUILD, by=OP, member_role=ROLE, members_profile="members", root=world.root)
    from fakes.managed_world import member_profile_config
    world.make_profile("another", member_profile_config())
    config = world.read("another")
    del config["memory"]                                    # the plugin writes it again, and the release takes it out
    world.write("another", config)
    manage.set_general_profile(BOT, "another", by=OP, root=world.root)
    world.restart()
    manage.uninstall(BOT, by=OP, root=world.root, force=True)
    world.restart()
    real = hermes_api.read_config_raw

    def read(home):
        if home == world.home("another") and fails == "read":
            raise hermes_api.ConfigNotWritable(f"{home}/config.yaml is a FIFO, not a regular file")
        return real(home)
    monkeypatch.setattr(hermes_api, "read_config_raw", read)
    world.fail_write = {"another"} if fails == "write" else set()
    written = hermes_api.write_config_raw

    def write(home, document):
        written(home, document)
        if home == world.home("another") and fails.startswith("write, "):
            raise hermes_api.ConfigNotWritable(f"{home}/config.yaml: simulated failure")
    monkeypatch.setattr(hermes_api, "write_config_raw", write)
    before = world.read("another")
    record = ledger.load(hermes_api.plugin_data_dir(world.root))["files"]["another"]
    report = manage.release(root=world.root)
    assert report.written == ["members"], report.lines()
    assert not any(c.profile == "another" for c in report.changes), report.lines()
    assert len(report.problems) == 1 and "profile 'another'" in report.problems[0], report.problems
    assert ("is a FIFO" if fails == "read" else "simulated failure") in report.problems[0], report.problems
    replaced = fails.startswith("write, ")
    assert ("memory" in before, "memory" in world.read("another")) == (True, not replaced)
    assert ("the file was changed all the same" if replaced else "wrote there stays") in report.problems[0], report.problems
    files = ledger.load(hermes_api.plugin_data_dir(world.root))["files"]
    assert files["another"] == record and "members" not in files, files
    monkeypatch.setattr(cli, "_root", lambda: world.root)
    assert cli._release(argparse.Namespace(dry_run=False)) == 1                 # a script does not go on as if it were done
    monkeypatch.setattr(hermes_api, "read_config_raw", real)
    monkeypatch.setattr(hermes_api, "write_config_raw", written)
    world.fail_write = set()
    assert cli._release(argparse.Namespace(dry_run=False)) == 0
    assert ledger.load(hermes_api.plugin_data_dir(world.root))["files"] == {}
