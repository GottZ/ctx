"""The gateway's process for ``test_withdraw_under_multiplexing.py``: ``python multiplexed_gateway.py <root> <case>``.

Hermes' configuration loaded as a starting gateway loads it (``gateway.run.load_gateway_config_for_runner``): with a member
profile there it multiplexes, and from then on Hermes refuses to read a credential or an allowlist from the environment
outside a profile's scope (``agent.secret_scope.UnscopedSecretError``). The gateway connects its bot without such a scope as
it starts (``GatewayRunner.start``), and every event of the bot runs like its connection: in :data:`CONNECTION`. With
``CONNECTED_AGAIN_WITH`` set the bot is connected anew in the scope of its profile, while ``.env`` says that. A process of its own, because Hermes keeps that mode, and the environment it froze
for it, as long as the process lives. With ``ALONE`` set it serves the bot's profile only, as where another profile has a
gateway of its own. Prints one line of JSON."""

from __future__ import annotations

import atexit
import contextvars
import json
import os
import shutil
import subprocess
import sys
import threading
import time
from pathlib import Path

HERE = Path(__file__).resolve().parent
PLUGIN_ROOT = HERE.parents[1]
sys.path[:0] = [os.environ["HERMES_SRC"], str(PLUGIN_ROOT), str(PLUGIN_ROOT / "tests")]

from agent.secret_scope import is_multiplex_active  # noqa: E402
from contract.test_without_plugin import _hermes_objects, admit, message  # noqa: E402
from fakes.hermes_homes import edit_config  # noqa: E402
from gateway.run import _profile_runtime_scope, load_gateway_config_for_runner  # noqa: E402
from hermes_cli import gateway_multiplex_mode  # noqa: E402

from dsp import cli, hermes_api, manage  # noqa: E402
from dsp.managed import ledger, running, withdraw  # noqa: E402
from dsp.managed.apply import Refused  # noqa: E402
from dsp.managed.liveness import GatewayStart  # noqa: E402
from dsp.store import ops  # noqa: E402

ROOT = Path(sys.argv[1])
MEMBERS = ROOT / "profiles" / "members"
BOT, GUILD = "910000000000000009", "920000000000000001"
ENV = ("DISCORD_ALLOWED_ROLES", "DISCORD_ALLOWED_USERS", "DISCORD_ALLOW_BOTS")


def in_a_thread(work) -> object:
    """``work`` in a thread of its own, which no scope of the caller reaches; what it returned, or what it raised."""
    out: list = []

    def run() -> None:
        try:
            out.append(work())
        except Exception as exc:  # noqa: BLE001 -- the test reads it
            out.append(f"{type(exc).__name__}: {exc}")
    thread = threading.Thread(target=run)
    thread.start()
    thread.join()
    return out[0]


def everywhere(work) -> dict:
    """``work`` where the plugin's code runs in a gateway: its own thread, a task of the bot, a turn of a member."""
    out = {"own thread": in_a_thread(work)}
    for name, home in (("bot's profile", ROOT), ("member profile", MEMBERS)):
        with _profile_runtime_scope(home):
            out[name] = work()
    return out


def roles() -> list:
    return (hermes_api.read_config_raw(ROOT).get("discord") or {}).get("allowed_roles") or []


CONNECTION = contextvars.copy_context()        # where the bot is connected, and each of its events runs


def connected_again(world) -> None:
    """After trouble on the line, or by Hermes' own watch over its adapters. The scope stays as long as the connection."""
    global CONNECTION
    (ROOT / ".env").write_text(os.environ["CONNECTED_AGAIN_WITH"], encoding="utf-8")
    CONNECTION = contextvars.copy_context()
    CONNECTION.run(_profile_runtime_scope(ROOT).__enter__)
    CONNECTION.run(world.adapter._derive_connect_gates)


def who_comes_in(world, number: int) -> dict:
    """``stranger``: someone on no list and without a role, in a server the plugin does not manage."""
    out = {}
    for name, who, channel in (("member", world.d.member, world.d.channel), ("operator", world.d.operator, world.d.channel),
                               ("stranger", world.d.stranger, world.d.other_channel)):
        number += 1
        out[name] = CONNECTION.run(admit, world, message(world, who, channel, number, "hi"))[0]
    return out


def since_the_start() -> None:
    """What the test has written once the gateway runs: ``.env``, which Hermes reads again as it runs, and config.yaml, whose
    top-level values only the next gateway takes into its environment."""
    if "WRITTEN_SINCE_THE_START" in os.environ:
        (ROOT / ".env").write_text(os.environ["WRITTEN_SINCE_THE_START"], encoding="utf-8")
    if "PUT_BACK_SINCE_THE_START" in os.environ:                    # a copy of another day, with its time
        copy = ROOT / "copy-of-another-day"
        copy.write_text(os.environ["PUT_BACK_SINCE_THE_START"], encoding="utf-8")
        os.utime(copy, (time.time() - 86400,) * 2)
        os.replace(copy, ROOT / ".env")
    if "ADMINISTRATOR_SINCE_THE_START" in os.environ:
        (Path(os.environ["HERMES_MANAGED_DIR"]) / "config.yaml").write_text(os.environ["ADMINISTRATOR_SINCE_THE_START"], "utf-8")
    if "CONFIG_SINCE_THE_START" in os.environ:
        edit_config(ROOT, lambda doc: [doc["discord"].update(value) if key == "discord" else doc.update({key: value})
                                       for key, value in json.loads(os.environ["CONFIG_SINCE_THE_START"]).items()] and None)


def lost(world) -> dict:
    """The member profile's config.yaml goes while the bot profile's timer runs, on its own thread."""
    told: list = []
    withdraw.set_messenger(ROOT, told.append)
    if "CONNECTED_AGAIN_WITH" in os.environ:
        connected_again(world)
    before = who_comes_in(world, 320)
    since_the_start()
    (MEMBERS / "config.yaml").unlink()
    CONNECTION.run(withdraw.start, ROOT, interval=0.1)
    until = time.monotonic() + 90                                   # up to four processes that load Hermes, one after the other
    while time.monotonic() < until and not told:
        time.sleep(0.05)
    withdraw.stop(ROOT)
    after = who_comes_in(world, 330)
    led = ledger.load(hermes_api.plugin_data_dir(ROOT))
    return {"before": before["member"], "after": after["member"], "operator": after["operator"], "told": told,
            "stranger before": before["stranger"], "stranger after": after["stranger"],
            "roles": roles(),
            "withdrawn": sorted(ledger.withdrawn(led)), "let_in": sorted(ledger.let_in(led)),
            "status": cli._withdrawal_lines(ROOT)}


def reads(_world) -> dict:
    return everywhere(lambda: {"bot's": hermes_api.env_values(ROOT, ENV), "members'": hermes_api.env_values(MEMBERS, ENV)})


def started_with(world) -> dict:
    """The environment the gateway was started with, then the operator writes the value Hermes exported into ``.env``."""
    out = {"here": reads(world), "from outside": hermes_api.process_environ(os.getpid(), ENV)}
    (ROOT / ".env").write_text(f"DISCORD_ALLOWED_ROLES={GUILD}\n", encoding="utf-8")
    return {**out, "written since": hermes_api.env_values(ROOT, ENV)}


def applies(_world) -> dict:
    """What an apply from ``/policy`` would do, in the scope of the bot's own events."""
    start = GatewayStart(3, time.time() + 120, ("default", "members"))
    with _profile_runtime_scope(ROOT):
        report = manage.reconcile(BOT, root=ROOT, start=start, dry_run=True)
    return {"admitted": report.admitted, "pending": report.pending}


def paused(_world) -> dict:
    """The operator pauses the only server in ``/policy``."""
    ops.set_state(manage.store(ROOT), BOT, GUILD, "paused", by="discord")
    start = GatewayStart(3, time.time() + 120, ("default", "members"))
    with _profile_runtime_scope(ROOT):
        try:
            said = str(manage.reconcile(BOT, root=ROOT, start=start).problems)
        except Refused as exc:
            said = f"refused: {exc}"
    return {"said": said, "roles": roles()}


# The command line beside the gateway: Hermes' record of a running gateway is this one's, or it names none (pid 0).
PAUSE = """
import os, sys
sys.path[:0] = %r
if "MINUTES_LATER" in os.environ:                    # by Hermes' clock for the last sign of a gateway
    import datetime, gateway.status
    class Later(datetime.datetime):
        now = classmethod(lambda cls, tz=None: datetime.datetime.now(tz) + datetime.timedelta(minutes=float(os.environ["MINUTES_LATER"])))
    gateway.status.datetime = Later
from pathlib import Path
from dsp import hermes_api, manage
from dsp.managed import apply, liveness
pid = %d
if pid:
    start = liveness.GatewayStart(pid, hermes_api.process_started_at(pid), ("default", "members"))
    liveness.gateway_start = manage.gateway_start = apply.gateway_start = lambda root: start
try:
    print("paused", manage.pause(%r, %r, by="cli", root=Path(%r)).written)
except apply.Refused as exc:
    print("refused:", str(exc).replace(chr(10), " "))
"""


def on_the_command_line(pid: int) -> str:
    import psutil

    done = subprocess.run([sys.executable, "-c", PAUSE % (sys.path[:3], pid, BOT, GUILD, str(ROOT))], capture_output=True,
                          text=True, timeout=150, env=psutil.Process(os.getpid()).environ())
    return done.stdout.strip() or done.stderr[-2000:]


ANOTHER = """
import sys, time
sys.path.insert(0, %r)
from gateway.status import acquire_gateway_runtime_lock, write_pid_file, write_runtime_status
assert acquire_gateway_runtime_lock()
write_pid_file()
write_runtime_status(gateway_state="running")
time.sleep(600)
"""


def another_gateway() -> subprocess.Popen:
    """One that serves no bot, by all Hermes looks at: its command line, the lock, and its files. Hermes' dashboard starts such a
    one since 1.0.6 (``gateway run --sessions-only``), where nobody holds the lock that is there."""
    program = ROOT.parent / "hermes_cli" / "main.py"
    program.parent.mkdir(exist_ok=True)
    program.write_text(ANOTHER % os.environ["HERMES_SRC"], encoding="utf-8")
    (ROOT / "gateway.pid").unlink()
    other = subprocess.Popen([sys.executable, str(program), "gateway", "run"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    atexit.register(other.kill)
    until = time.monotonic() + 60
    while time.monotonic() < until and hermes_api.live_gateway_pid(ROOT) != other.pid:
        time.sleep(0.1)
    assert hermes_api.live_gateway_pid(ROOT) == other.pid, "Hermes does not take it for a gateway"
    return other


def paused_outside(world) -> dict:
    """The operator pauses the only server on the command line, once the timer has run in the gateway. ``NOT_NAMED``: this
    process holds the gateway's lock and has written Hermes' files, and Hermes, which finds no gateway by its command line, names
    none. ``TAKEN_AWAY``: the names of the files somebody removes then, ``PUT_BACK``: of the ones a copy takes the place of."""
    before = who_comes_in(world, 340)
    if "NOT_NAMED" in os.environ:
        from gateway.status import acquire_gateway_runtime_lock, write_pid_file, write_runtime_status

        if "gateway_state.json" in os.environ.get("PUT_BACK", ""):              # what an earlier one left as it ended
            write_runtime_status(gateway_state="stopped")
            shutil.copy2(ROOT / "gateway_state.json", ROOT / "gateway_state.json.copy")
            time.sleep(2 * hermes_api.MARGIN)
        assert acquire_gateway_runtime_lock()
        write_pid_file()
        write_runtime_status(gateway_state="running")
        assert hermes_api.live_gateway_pid(ROOT) is None
    CONNECTION.run(withdraw.start, ROOT, interval=0.1)
    record = hermes_api.plugin_data_dir(ROOT) / running.FILENAME
    until = time.monotonic() + 20
    while time.monotonic() < until and not record.exists():
        time.sleep(0.05)
    withdraw.stop(ROOT)
    if "NO_RECORD" in os.environ:
        record.unlink()
    for name in os.environ.get("TAKEN_AWAY", "").split():
        (ROOT / name).unlink()
    for name in os.environ.get("PUT_BACK", "").split():
        if not (ROOT / f"{name}.copy").exists():
            shutil.copy2(ROOT / name, ROOT / f"{name}.copy")
        os.replace(ROOT / f"{name}.copy", ROOT / name)
    other = another_gateway() if "WITHOUT_A_BOT" in os.environ else None
    since_the_start()
    said = on_the_command_line(0 if "NOT_NAMED" in os.environ else os.getpid())
    if other is not None:
        other.kill()
    return {"said": said, "before": before, "after": who_comes_in(world, 350), "roles": roles()}


def once_it_is_over(_world) -> dict:
    """The command line beside what the gateway of ``paused_outside`` left; this process is none, and holds no lock.
    ``STOPPED``: that one ended by itself, not by the end of its process alone; ``NO_RECORD``: with an older version of the
    plugin."""
    if "STOPPED" in os.environ:
        from gateway.status import write_runtime_status

        (ROOT / "gateway.pid").unlink()
        write_runtime_status(gateway_state="stopped")
    if "NO_RECORD" in os.environ:
        (hermes_api.plugin_data_dir(ROOT) / running.FILENAME).unlink()
    return {"said": on_the_command_line(0), "roles": roles()}


def keeps_house(_world) -> dict:
    """What Hermes' own housekeeping of a gateway does with its state file, once it is there and once it was taken away: how
    often it runs by itself, how long it may stay away (``runtime_status_is_stale``), and how often the file was written."""
    import inspect

    from gateway import run, status

    state, stop, written = ROOT / hermes_api.STATE_FILE, threading.Event(), []
    status.write_runtime_status(gateway_state="running")
    thread = threading.Thread(target=run._start_gateway_housekeeping, args=(stop,), kwargs={"interval": 0.2}, daemon=True)
    for taken_away in (False, True, True):
        if taken_away:
            state.unlink()
        before = None if taken_away else state.stat().st_mtime_ns
        if not thread.is_alive():
            thread.start()
        until = time.monotonic() + 20
        while time.monotonic() < until and (state.stat().st_mtime_ns if state.exists() else None) == before:
            time.sleep(0.02)
        written.append((state.stat().st_mtime_ns if state.exists() else None) != before)
    stop.set()
    return {"every": inspect.signature(run._start_gateway_housekeeping).parameters["interval"].default,
            "within": inspect.signature(status.runtime_status_is_stale).parameters["ttl_s"].default, "written": written}


def main() -> None:
    if "ALONE" in os.environ:
        gateway_multiplex_mode.implicit_multiplex_blocker = lambda *_, **__: "a profile has a gateway of its own"
    config = load_gateway_config_for_runner()
    world = CONNECTION.run(_hermes_objects, ROOT, config)
    out = {"multiplexes": bool(config.multiplex_profiles) and is_multiplex_active(),
           **{"lost": lost, "reads": reads, "started_with": started_with, "applies": applies,
              "paused": paused, "paused_outside": paused_outside, "once_it_is_over": once_it_is_over,
              "keeps_house": keeps_house}[sys.argv[2]](world)}
    print("\n" + json.dumps(out), flush=True)
    os._exit(0)


if __name__ == "__main__":
    main()
