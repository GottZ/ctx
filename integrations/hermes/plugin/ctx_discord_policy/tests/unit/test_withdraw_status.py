"""What ``status`` says about the withdrawal (DP-05) after a plugin update.

Hermes reloads an updated plugin's hooks at once; the bot's platform handler is wired anew from the new version only
where the update reaches the running gateway on Hermes 1.0.4 or newer: otherwise the timer of
``dsp.managed.withdraw`` that runs in the gateway stays the one of the version the gateway started with, until it
restarts, and a timer of an older version stays silent once the new version's apply has run
(``ledger.armed`` asks for the version). ``status`` says "on" only when the running gateway runs this version's
check, and "after the next gateway restart" otherwise. The test process plays the gateway: the timer's check
(``withdraw._check``) runs here, and the world's running gateway is this process."""

from __future__ import annotations

import os

import dsp
from unit.test_manage import BOT, GUILD, OP, ROLE, activate, roles, world  # noqa: F401  (fixture)

from dsp import cli, hermes_api, manage
from dsp.managed import withdraw


def _state(world) -> str:
    return cli._withdrawal_lines(world.root)[0]


def _let_in(world):
    activate(world)
    world.restart()
    manage.finish(BOT, GUILD, by=OP, root=world.root)     # an apply of this version: armed
    assert ROLE in roles(world)
    world.pid = os.getpid()                                # the running gateway is this process


def test_status_says_on_only_while_the_running_gateway_runs_this_versions_check(world, monkeypatch):
    _let_in(world)
    with monkeypatch.context() as old:
        old.setattr(dsp, "__version__", "4.1.9")             # the gateway still runs the version before the update
        withdraw._check(world.root)
    state = _state(world)
    assert "after the next gateway restart" in state and "checks every" not in state, state
    withdraw._check(world.root)                            # the gateway restarted with this version
    state = _state(world)
    assert "checks every" in state and "restart" not in state, state


def test_status_says_after_the_next_restart_when_another_gateway_process_runs(world):
    _let_in(world)
    withdraw._check(world.root)
    assert "checks every" in _state(world)
    world.restart()                                        # a new gateway process has not run the check yet
    state = _state(world)
    assert "after the next gateway restart" in state and "checks every" not in state, state


def test_a_gateway_process_that_reuses_the_pid_has_not_run_the_check(world):
    _let_in(world)
    withdraw._check(world.root)
    world.started_at = world.tick(60.0)                    # same pid, another process start
    state = _state(world)
    assert "after the next gateway restart" in state, state


def test_another_gateway_process_started_at_the_same_moment_has_not_run_the_check(world):
    _let_in(world)
    withdraw._check(world.root)
    world.pid = os.getpid() + 1                            # another process, same start time
    state = _state(world)
    assert "after the next gateway restart" in state, state


def test_status_before_the_first_apply_of_this_version_names_both_steps(world, monkeypatch):
    _let_in(world)
    monkeypatch.setattr(cli, "__version__", "9.9.9")       # a CLI of a newer version, nothing of it applied or run
    state = _state(world)
    assert "next apply of this version" in state and "restart" in state, state


def test_the_gateway_log_says_once_that_the_check_stands_still_after_an_update_without_an_apply(world, monkeypatch,
                                                                                                caplog):
    """After an update of the plugin and a restart without an apply, the ledger still names the version before
    (``armed_after``): the timer checks nothing (``ledger.armed``). The gateway's log says so once per process and
    home, not once per check (every 30 seconds), and again only after the check acted in between; nothing is said
    where no server is let in, or once an apply of the running version has completed (red before: the timer was
    silent)."""
    import logging

    monkeypatch.setattr(withdraw, "_IDLE_TOLD", set(), raising=False)
    caplog.set_level(logging.WARNING, logger="ctx_discord_policy")

    def told() -> list[str]:
        return [r.getMessage() for r in caplog.records if "are not taken out when their member profile" in r.getMessage()]

    with monkeypatch.context() as updated:
        updated.setattr(dsp, "__version__", "9.9.9")
        withdraw._check(world.root)                        # nothing let in yet: nothing to check, nothing said
    assert told() == []
    _let_in(world)
    with monkeypatch.context() as updated:
        updated.setattr(dsp, "__version__", "9.9.9")       # the updated plugin runs; its apply has not run
        for _ in range(3):
            withdraw._check(world.root)
    assert len(told()) == 1 and "no apply of version 9.9.9" in told()[0] and "after every update" in told()[0], told()
    withdraw._check(world.root)                            # the running version's apply has completed: it acts
    assert len(told()) == 1, told()
    with monkeypatch.context() as updated:
        updated.setattr(dsp, "__version__", "9.9.10")      # the next update without an apply: said again, once
        withdraw._check(world.root)
        withdraw._check(world.root)
    assert len(told()) == 2 and "9.9.10" in told()[1], told()


def _lose(world) -> None:
    (world.home("members") / "config.yaml").unlink()


def test_a_check_that_fails_is_named_by_status_and_told_once_until_one_gets_through(world, monkeypatch, caplog):
    """Red before: up to 4.2.13 the timer logged a failed check every 30 seconds and ``status`` said "on" all the while."""
    import logging

    _let_in(world)
    _lose(world)
    told: list[str] = []
    withdraw.set_messenger(world.root, told.append)
    monkeypatch.setattr(withdraw, "_FAILING", {})
    caplog.set_level(logging.WARNING, logger="ctx_discord_policy")

    numbers = iter(range(1, 9))

    def unreadable(home, keys):                            # the text differs each time, as with a temporary file's name
        raise RuntimeError(f"no profile scope ({next(numbers)})")

    def logged(part: str) -> int:
        return sum(part in r.getMessage() for r in caplog.records)

    with monkeypatch.context() as broken:
        broken.setattr(hermes_api, "env_values", unreadable)
        for _ in range(3):
            withdraw._check(world.root)
    assert ROLE in roles(world)                            # they are still let in: that is what has to be said
    state = _state(world)
    assert "NOT WORKING" in state and "RuntimeError: no profile scope (1)" in state and "keep their access" in state, state
    assert "checks every 30 s and" not in state, state
    assert len(told) == 1 and "no profile scope" in told[0] and "discord.allowed_roles" in told[0], told
    assert logged("lost the second line failed") == 1
    world.restart()                                        # what the gateway before it met says nothing about this one
    assert "NOT WORKING" not in _state(world) and "after the next gateway restart" in _state(world), _state(world)
    world.pid = os.getpid()
    withdraw._check(world.root)
    assert ROLE not in roles(world)
    assert "checks every" in _state(world) and "NOT WORKING" not in _state(world), _state(world)
    assert len(told) == 2 and "I took the members" in told[1], told
    assert logged("works again") == 1
    withdraw.set_messenger(world.root, None)


def test_status_names_a_server_whose_members_could_not_be_taken_out(world):
    _let_in(world)
    _lose(world)
    world.env["DISCORD_ALLOWED_ROLES"] = ROLE              # an entry the plugin did not write
    withdraw._check(world.root)
    lines = cli._withdrawal_lines(world.root)
    assert "checks every" in lines[0], lines
    assert [line for line in lines[1:] if line.startswith(f"  server {GUILD}: NOT taken out") and "stays in Hermes'" in line]
    del world.env["DISCORD_ALLOWED_ROLES"]
    withdraw._check(world.root)
    lines = cli._withdrawal_lines(world.root)
    assert not any("NOT taken out" in line for line in lines), lines


def test_status_says_that_nobody_is_taken_out_while_the_plugins_record_cannot_be_read(world):
    from dsp.managed import ledger

    _let_in(world)
    (hermes_api.plugin_data_dir(world.root) / ledger.FILENAME).write_text("{", encoding="utf-8")
    withdraw._check(world.root)                            # says so in the log, and does not raise
    state = _state(world)
    assert "NOT WORKING" in state and "managed.json cannot be read" in state, state


def test_status_says_so_while_the_gateway_cannot_record_its_checks(world, monkeypatch):
    """A full disk: the record keeps what the last good check left there, and ``status`` said "on". Red on 4.2.14."""
    from dsp.managed import ledger

    _let_in(world)
    withdraw._check(world.root)
    assert "checks every" in _state(world)
    _lose(world)

    def full(directory, data):
        raise ledger.LedgerNotSaved("managed.json cannot be saved", reason="cannot be saved (No space left on device)")
    with monkeypatch.context() as disk:
        disk.setattr(ledger, "save", full)
        withdraw._check(world.root)
    state = _state(world)
    assert "NOT KNOWN" in state and "managed.json" in state and "keep their access" in state and "checks every" not in state
    withdraw._check(world.root)
    assert "checks every" in _state(world) and ROLE not in roles(world)


def test_what_an_earlier_check_met_is_not_said_of_one_that_could_not_be_recorded(world, monkeypatch):
    """Red on 4.2.15: ``status`` went on naming the reason of the check before, as if it were the last one's."""
    from dsp.managed import ledger

    _let_in(world)
    _lose(world)
    folder = hermes_api.plugin_data_dir(world.root)
    monkeypatch.setattr(withdraw, "_FAILING", {})

    def fails(home, keys):
        raise RuntimeError("the reason of an earlier check")
    with monkeypatch.context() as broken:
        broken.setattr(hermes_api, "env_values", fails)
        withdraw._check(world.root)
    assert "NOT WORKING" in _state(world)
    ledger.checked(folder, False)                          # the next check met something else, and could not write it down
    state = _state(world)
    assert "NOT KNOWN" in state and "NOT WORKING" not in state, state
    assert "The last one recorded failed (RuntimeError: the reason of an earlier check)" in state, state

    world.env["DISCORD_ALLOWED_ROLES"] = ROLE              # an entry the plugin did not write
    withdraw._check(world.root)
    line, = [line for line in cli._withdrawal_lines(world.root) if f"server {GUILD}" in line]
    assert "NOT taken out" in line, line
    ledger.checked(folder, False)
    line, = [line for line in cli._withdrawal_lines(world.root) if f"server {GUILD}" in line]
    assert "not taken out at the last check recorded" in line and "still let in" not in line, line


def test_a_check_not_recorded_counts_as_none_where_the_folder_keeps_the_mark_of_the_last(world, monkeypatch):
    from dsp.managed import ledger

    folder = hermes_api.plugin_data_dir(world.root)
    ledger.checked(folder, True)
    assert ledger.record_holds(folder, 120)

    def kept(self, missing_ok=False):
        raise PermissionError(13, "Permission denied")
    monkeypatch.setattr(type(folder), "unlink", kept)
    ledger.checked(folder, False)
    assert (folder / ledger.CHECKED).exists() and not ledger.record_holds(folder, 120)


def test_status_says_so_when_no_check_has_run_for_a_while(world):
    """The folder is read-only, or the timer is gone: nothing can say so but the time of the last check."""
    from dsp.managed import ledger

    _let_in(world)
    withdraw._check(world.root)
    mark = hermes_api.plugin_data_dir(world.root) / ledger.CHECKED
    old = mark.stat().st_mtime - 5 * withdraw.INTERVAL
    os.utime(mark, (old, old))
    assert "NOT KNOWN" in _state(world) and "none ran for 120 s" in _state(world), _state(world)


# The review bot's major point on README.md:645 at 118a66f9 (PR #714): an apply from /policy in a gateway that loaded
# the plugin before an update runs the old version's code and stamps that version; after the restart the new version's
# check waits for an apply of its own. The apply says so now (the stamp stays the running version's).

def _installed(monkeypatch, tmp_path, version: str) -> None:
    """The plugin on disk at ``version``: ``plugin.yaml`` beside the code this process runs."""
    from dsp.managed import apply as apply_mod

    folder = tmp_path / f"installed-{version}"
    folder.mkdir(exist_ok=True)
    (folder / "plugin.yaml").write_text(f"name: ctx_discord_policy\nversion: {version}\n", encoding="utf-8")
    monkeypatch.setattr(apply_mod, "PLUGIN_ROOT", folder)


def test_an_apply_in_a_process_that_runs_an_older_version_than_is_installed_says_restart_then_apply(world, monkeypatch,
                                                                                                tmp_path):
    """The gateway runs 4.2.4 (it loaded the plugin before the update), 4.2.5 is on disk. A run from /policy goes ahead
    (an operator's change takes effect now), stamps 4.2.4 (whose check runs in this process until the restart: the
    stamp arms it), and its first note, also in the dry run the panel shows, says that after the restart 4.2.5 takes
    nobody out until it has applied: restart the gateway, then apply. After the restart (4.2.5 runs and is installed)
    the note is gone and the apply stamps 4.2.5. Red before: nothing was said."""
    from dsp.managed import apply as apply_mod
    from dsp.managed import ledger

    _let_in(world)
    monkeypatch.setattr(apply_mod, "__version__", "4.2.4")
    _installed(monkeypatch, tmp_path, "4.2.5")
    preview = manage.reconcile(BOT, root=world.root, dry_run=True)
    report = manage.reconcile(BOT, root=world.root)
    for shown in (preview, report):
        assert shown.installed_version == "4.2.5"
        assert shown.notes[0] == apply_mod.version_note("4.2.4", "4.2.5"), shown.notes
        assert "4.2.5 takes no member out" in shown.notes[0] and shown.notes[0].endswith("then restart the "
                                                                                          "gateway, then apply")
    led = ledger.load(world.root / "plugin-data" / "ctx_discord_policy")
    assert led[ledger.ARMED_AFTER]["version"] == "4.2.4"                 # the running version's check is armed
    monkeypatch.setattr(apply_mod, "__version__", "4.2.5")               # the gateway restarted with 4.2.5
    report = manage.reconcile(BOT, root=world.root)
    assert report.installed_version is None and not any("is installed" in n for n in report.notes), report.notes
    assert ledger.load(world.root / "plugin-data" / "ctx_discord_policy")[ledger.ARMED_AFTER]["version"] == "4.2.5"


def test_the_installed_version_is_read_from_the_plugin_yaml_beside_the_running_code(monkeypatch, tmp_path):
    """``installed_version``: the ``plugin.yaml`` of the folder the running code was loaded from, as it is on disk now
    (the shipped one names ``dsp.__version__``); None where it cannot be read, also for a FIFO in its place, which is
    not waited on."""
    from dsp.managed import apply as apply_mod

    assert apply_mod.installed_version() == dsp.__version__
    _installed(monkeypatch, tmp_path, "9.9.9")
    assert apply_mod.installed_version() == "9.9.9"
    (apply_mod.PLUGIN_ROOT / "plugin.yaml").unlink()
    assert apply_mod.installed_version() is None
    fifo = apply_mod.PLUGIN_ROOT / "plugin.yaml"
    os.mkfifo(fifo)
    import threading

    box: list = []
    reading = threading.Thread(target=lambda: box.append(apply_mod.installed_version()), daemon=True)
    reading.start()
    reading.join(10)
    try:
        assert not reading.is_alive(), "installed_version waited on a FIFO"        # a blocking read fails here
        assert box == [None]
    finally:
        while reading.is_alive():                                                  # let a waiting read finish
            try:
                os.close(os.open(fifo, os.O_WRONLY | os.O_NONBLOCK))
            except OSError:
                pass
            reading.join(0.1)


def test_the_apply_button_of_policy_says_restart_then_apply_when_another_version_is_installed(monkeypatch):
    """``/policy`` → Apply configuration: the notice that the configuration was written carries the note."""
    import asyncio
    import types

    from dsp.managed import apply as apply_mod
    from dsp.ui import panels

    shown: list[str] = []
    note = apply_mod.version_note("4.2.4", "4.2.5")

    class Ctx:
        binding = types.SimpleNamespace(bot_id=BOT, root=None)

        async def run_config(self, setting, job, *, precheck, page):
            return apply_mod.Report(changes=[], notes=[note, "another note"], installed_version="4.2.5")

        async def show_page(self, page, notice=""):
            shown.append(notice)

    asyncio.run(panels._cfg_apply(Ctx()))
    assert len(shown) == 1 and shown[0].endswith("\n⚠️ " + note), shown


def test_log_message_and_status_say_that_an_apply_brings_the_members_back(world, monkeypatch, caplog):
    """#731, point 3: a member profile's ``config.yaml`` that passes a bound of the look (here: too large) counts as
    lost, the timer takes the members out, and repairing the file alone changes nothing: the check only takes out. The
    log line named the reason only, and ``status`` said an apply lets them in "once the profile passes its check"; each
    now names the bound and says that an apply is needed after the repair. Red on 4.2.6."""
    import logging

    from dsp import hermes_api

    _let_in(world)
    said: list[str] = []
    withdraw.set_messenger(world.root, said.append)
    caplog.set_level(logging.WARNING, logger="ctx_discord_policy")
    path = world.home("members") / "config.yaml"
    sound = path.read_text(encoding="utf-8")
    path.write_text("# " + "x" * hermes_api.SMALL_FILE_LIMIT + "\n" + sound, encoding="utf-8")
    try:
        withdraw._check(world.root)
    finally:
        withdraw.set_messenger(world.root, None)
    logged = [r.getMessage() for r in caplog.records if "took the members of server" in r.getMessage()]
    status = [line for line in cli._withdrawal_lines(world.root) if "taken out" in line]
    assert len(logged) == len(said) == len(status) == 1, (logged, said, status)
    for text in (logged[0], said[0], status[0]):
        assert f"larger than {hermes_api.SMALL_FILE_LIMIT} bytes" in text, text
        assert "does not let them in again by itself" in text and "then apply" in text, text
    path.write_text(sound, encoding="utf-8")                             # repaired: still out ...
    withdraw._check(world.root)
    assert ROLE not in roles(world)
    manage.reconcile(BOT, root=world.root)                                 # ... until an apply
    assert ROLE in roles(world)
