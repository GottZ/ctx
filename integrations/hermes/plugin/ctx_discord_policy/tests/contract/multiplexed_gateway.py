"""The gateway's process for ``test_withdraw_under_multiplexing.py``: ``python multiplexed_gateway.py <root> <case>``.

Hermes' configuration loaded as a starting gateway loads it (``gateway.run.load_gateway_config_for_runner``): with a member
profile there it multiplexes, and from then on Hermes refuses to read a credential or an allowlist from the environment
outside a profile's scope (``agent.secret_scope.UnscopedSecretError``). The Discord adapter's gates are taken in the bot
profile's scope, as ``connect()`` does. A process of its own, because Hermes keeps that mode, and the environment it froze
for it, as long as the process lives. Prints one line of JSON."""

from __future__ import annotations

import json
import os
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

from dsp import cli, hermes_api, manage  # noqa: E402
from dsp.managed import ledger, withdraw  # noqa: E402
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


def lost(world) -> dict:
    """The member profile's config.yaml goes while the bot profile's timer runs, on its own thread."""
    told: list = []
    withdraw.set_messenger(ROOT, told.append)

    def comes_in(who, channel, number: int) -> bool:
        with _profile_runtime_scope(ROOT):                          # as every event of the connected adapter
            return admit(world, message(world, who, channel, number, "hi"))[0]

    def member(number: int) -> bool:
        return comes_in(world.d.member, world.d.channel, number)

    def stranger(number: int) -> bool:
        """Someone on no list and without a role, in a server the plugin does not manage."""
        return comes_in(world.d.stranger, world.d.other_channel, number)

    before, stranger_before = member(320), stranger(330)
    if "WRITTEN_SINCE_THE_START" in os.environ:                     # .env, which Hermes reads again as it runs
        (ROOT / ".env").write_text(os.environ["WRITTEN_SINCE_THE_START"], encoding="utf-8")
    if "TOP_LEVEL_SINCE_THE_START" in os.environ:                   # of config.yaml, which the next gateway exports
        edit_config(ROOT, lambda doc: doc.update({os.environ["TOP_LEVEL_SINCE_THE_START"]: True}))
    (MEMBERS / "config.yaml").unlink()
    withdraw.start(ROOT, interval=0.1)
    until = time.monotonic() + 20
    while time.monotonic() < until and not told:
        time.sleep(0.05)
    withdraw.stop(ROOT)
    with _profile_runtime_scope(ROOT):
        operator = admit(world, message(world, world.d.operator, world.d.channel, 322, "hi"))[0]
    led = ledger.load(hermes_api.plugin_data_dir(ROOT))
    return {"before": before, "after": member(321), "operator": operator, "told": told,
            "stranger before": stranger_before, "stranger after": stranger(331),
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


def main() -> None:
    config = load_gateway_config_for_runner()
    with _profile_runtime_scope(ROOT):
        world = _hermes_objects(ROOT, config)
    out = {"multiplexes": bool(config.multiplex_profiles) and is_multiplex_active(),
           **{"lost": lost, "reads": reads, "started_with": started_with, "applies": applies,
              "paused": paused}[sys.argv[2]](world)}
    print("\n" + json.dumps(out), flush=True)
    os._exit(0)


if __name__ == "__main__":
    main()
