"""What Hermes' gateway touches in a member profile's home while it dispatches a member's routed Discord message, on
its real dispatch path: the handler Hermes installs on the bot's adapter (``GatewayRunner._primary_message_handler``;
with profiles multiplexed it runs ``_handle_message`` in the runtime scope of the profile the message is routed to),
through Hermes' ingress gates (the plugin's own ``pre_gateway_dispatch`` among them), the session claim, the inbound
step, the turn's agent against a local stand-in for the model, and the delivery of its answer. Two messages of one
member: one that starts a session, and a reply to the bot's answer (Hermes looks the answer up in its own index then).
Run by ``tests/contract/test_dispatch_reads.py`` in a process of its own; not a test itself.

argv: <member home> <out json> <stand-in model port> [gate]. ``HERMES_HOME`` names the root. With ``gate`` ``off`` no
plugin hook is asked (the test's later rounds put candidate files into the home, which the plugin's check refuses and
its hooks enforce; its first round runs the whole path, the plugin's gate and hooks included). Recorded under the
member home, from every thread: every file opened for reading (an audit hook: ``open``, ``os.open``), every file
opened for writing by its name (not exclusively, as a new temporary file is), every path asked about with ``os.stat``,
``os.lstat`` or ``os.access``, every folder listed, every SQLite database opened, every file a blocking lock is taken
on (``fcntl.flock``, ``fcntl.lockf``, ``fcntl.fcntl`` with ``F_SETLKW``: a lock another process holds there waits
without end) and every file a lock is tried on without waiting (``LOCK_NB``: Hermes' own time limits). Each open is
also marked when the plugin's own code is on the stack (its look, its check). Writes ``{"opened": [...], "written":
[...], "asked": [...], "listed": [...], "sqlite": [...], "locked": [...], "tried": [...], "by_plugin": [...],
"answers": [...], "sent": n, "error": ...}``, paths relative to the member home.

What is not real here: the Discord connection (discord.py objects live in a client cache; what the adapter sends,
types and edits is recorded, nothing leaves the process), the bot's earlier message a reply points at (its id and
text are set on the event as the adapter sets them from Discord's reference), and the model.
"""

import asyncio
import fcntl
import json
import logging
import os
import sys
import threading
from pathlib import Path
from types import SimpleNamespace

member = Path(sys.argv[1]).resolve()
out_path = Path(sys.argv[2])
port = int(sys.argv[3])
gate = sys.argv[4] if len(sys.argv) > 4 else "on"
prefix = str(member) + os.sep
seen = {"opened": set(), "written": set(), "asked": set(), "listed": set(), "sqlite": set(), "locked": set(),
        "tried": set(), "by_plugin": set()}
_PLUGIN_CODE = os.sep + os.path.join("ctx_discord_policy", "dsp") + os.sep
_BLOCKING_LOCK_CMDS = {getattr(fcntl, "F_SETLKW", -1), getattr(fcntl, "F_OFD_SETLKW", -2)}


def _under(path) -> "str | None":
    try:
        text = os.path.abspath(os.fsdecode(path))
    except Exception:  # noqa: BLE001 -- a descriptor or an odd value: not a path of the home
        return None
    return text[len(prefix):] if text.startswith(prefix) else None


def _of_fd(fd) -> "str | None":
    try:
        return _under(os.readlink(f"/proc/self/fd/{int(fd)}"))
    except (OSError, TypeError, ValueError):
        return None


def _by_plugin() -> bool:
    frame = sys._getframe(2)
    while frame is not None:
        if _PLUGIN_CODE in frame.f_code.co_filename:
            return True
        frame = frame.f_back
    return False


def _hook(event, args):
    try:
        if event == "open" and args and isinstance(args[0], (str, bytes, os.PathLike)):
            mode = args[1] if len(args) > 1 else None
            flags = args[2] if len(args) > 2 and isinstance(args[2], int) else 0
            reading = ("r" in mode and not any(c in mode for c in "wax+")) if isinstance(mode, str) \
                else (flags & 3) == os.O_RDONLY
            where = _under(args[0])
            if where is None:
                return
            if reading:
                seen["opened"].add(where)
            elif not (flags & getattr(os, "O_EXCL", 0)) and "x" not in str(mode or ""):
                seen["written"].add(where)        # opened for writing by its name (not a new temporary file)
            else:
                return
            if _by_plugin():
                seen["by_plugin"].add(where)
        elif event in ("os.listdir", "os.scandir") and args and args[0] is not None:
            where = _under(args[0])
            if where is not None:
                seen["listed"].add(where or ".")
        elif event == "sqlite3.connect" and args:
            where = _under(args[0])
            if where is not None:
                seen["sqlite"].add(where)
        elif event in ("fcntl.flock", "fcntl.lockf") and len(args) >= 2 \
                and args[1] & (fcntl.LOCK_SH | fcntl.LOCK_EX):
            where = _of_fd(args[0])
            if where is not None:
                seen["tried" if args[1] & fcntl.LOCK_NB else "locked"].add(where)
        elif event == "fcntl.fcntl" and len(args) >= 2 and args[1] in _BLOCKING_LOCK_CMDS:
            where = _of_fd(args[0])
            if where is not None:
                seen["locked"].add(where)
    except Exception:  # noqa: BLE001 -- the hook never fails Hermes' call
        pass


def _asking(original):
    def ask(path, *args, **kwargs):
        if isinstance(path, (str, bytes, os.PathLike)):
            where = _under(path)
            if where is not None:
                seen["asked"].add(where)
        return original(path, *args, **kwargs)
    return ask


logging.basicConfig(level=logging.WARNING, stream=sys.stderr)   # Hermes' warnings, for a failing test's message
_originals = (os.stat, os.lstat, os.access)
os.stat, os.lstat, os.access = (_asking(f) for f in _originals)
sys.addaudithook(_hook)

answers: list = []
sent: list = []
error = None
# ``DISPATCH_TEXTS`` (texts apart by \x1f): the messages of one member in place of the two above, each a message of its
# own (no reply to the bot), each given up to 120 s; one that raises or does not end is recorded and the next runs
# (``tests/contract/test_command_reads.py``: the commands an operator may let members run)
TEXTS = [text for text in os.environ.get("DISPATCH_TEXTS", "").split("\x1f") if text]
failures: list = []


def _hermes_objects():
    """A real ``GatewayRunner`` built from the root's configuration, the Discord adapter Hermes builds from it, wired as
    ``GatewayRunner.start`` wires them (by hand: the adapter registry, the runner link, the handlers), with the
    discord.py objects of the contract world and the adapter's sending recorded."""
    from contract.test_without_plugin import BOT, _discord_objects
    from gateway.config import Platform, load_gateway_config
    from gateway.platforms.helpers import MessageDeduplicator
    from gateway.run import GatewayRunner
    try:
        from plugins.platforms.discord.adapter import DiscordAdapter
    except ImportError:  # an older Hermes
        from gateway.platforms.discord import DiscordAdapter

    config = load_gateway_config()
    runner = GatewayRunner(config)
    adapter = DiscordAdapter(config.platforms[Platform.DISCORD])
    runner.adapters = {Platform.DISCORD: adapter}
    adapter.gateway_runner = runner
    adapter._dedup = getattr(adapter, "_dedup", None) or MessageDeduplicator()
    d = _discord_objects()
    adapter._client = SimpleNamespace(user=d.client.user, application_id=int(BOT), get_guild=d.client.get_guild,
                                      get_channel=d.client.get_channel)
    adapter._derive_connect_gates()
    captured: list = []

    async def capture(event):
        captured.append(event)

    async def no_media(_attachments, files_only=()):
        return [], [], [], None

    async def send(chat_id, content=None, reply_to=None, metadata=None, **_kwargs):
        from gateway.platforms.base import SendResult
        sent.append((str(chat_id), str(content)[:200]))
        return SendResult(success=True, message_id=str(800000000000000000 + len(sent)))

    async def edit(chat_id, message_id, content=None, *args, **_kwargs):
        from gateway.platforms.base import SendResult
        sent.append((str(chat_id), str(content)[:200]))
        return SendResult(success=True, message_id=str(message_id))

    async def nothing(*_args, **_kwargs):
        return None

    adapter.handle_message = capture
    adapter._collect_attachment_media = no_media
    adapter.send = send
    adapter.edit_message = edit
    adapter.send_typing = nothing
    adapter.stop_typing = nothing
    if gate == "off":
        # plumbing (by hand): no plugin hook is asked (Hermes' own observers still are), so a check the candidates
        # fail ends neither the dispatch (pre_gateway_dispatch) nor the turn (pre_llm_call)
        from hermes_cli import plugins

        async def no_plugin_hooks(_hook_name, **_kwargs):
            return []
        plugins.invoke_hook = lambda _hook_name, **_kwargs: []
        plugins.ainvoke_hook = no_plugin_hooks
    adapter.set_message_handler(runner._primary_message_handler())
    if hasattr(runner, "_primary_busy_session_handler"):
        adapter.set_busy_session_handler(runner._primary_busy_session_handler())
    return runner, adapter, d, captured


async def _dispatch() -> None:
    from contract.test_without_plugin import message

    runner, adapter, d, captured = _hermes_objects()
    world = SimpleNamespace(d=d)
    previous = None
    for number, text in enumerate(TEXTS or ("hello there", "and one more thing")):
        msg = message(world, d.member, d.channel, 700 + number, text)
        admitted, role = adapter._discord_message_admission(msg, claim=True)
        if not admitted:
            raise RuntimeError("Hermes' Discord admission refused the member's message")
        before = len(captured)
        await adapter._handle_message(msg, role_authorized=role)
        if len(captured) != before + 1:
            raise RuntimeError("the adapter dispatched no event")
        event = captured[-1]
        if TEXTS:
            try:
                answer = await asyncio.wait_for(adapter._message_handler(event), timeout=120)
                answers.append(None if answer is None else str(answer)[:300])
            except BaseException as exc:  # noqa: BLE001 -- recorded; the next command runs
                failures.append(f"{text!r}: {type(exc).__name__}: {exc}"[:300])
                answers.append(None)
            for _ in range(20):
                pending = [task for task in asyncio.all_tasks() if task is not asyncio.current_task() and not task.done()]
                if not pending:
                    break
                await asyncio.wait(pending, timeout=0.25)
            continue
        if previous is not None:
            # plumbing (by hand): a reply to the bot's answer, as the adapter sets it from Discord's reference
            event.reply_to_message_id = previous
            event.reply_to_text = "Hello from the stand-in model."
            if hasattr(event, "reply_to_is_own_message"):
                event.reply_to_is_own_message = True
        answer = await adapter._message_handler(event)
        answers.append(None if answer is None else str(answer)[:300])
        previous = str(800000000000000000 + max(1, len(sent)))
        for _ in range(20):
            pending = [task for task in asyncio.all_tasks() if task is not asyncio.current_task() and not task.done()]
            if not pending:
                break
            await asyncio.wait(pending, timeout=0.25)


try:
    asyncio.run(_dispatch())
except BaseException as exc:  # noqa: BLE001 -- recorded; the test decides
    error = f"{type(exc).__name__}: {exc}"[:800]

os.stat, os.lstat, os.access = _originals
if error is None and not any(answers) and not sent:
    try:      # why no turn ran: the plugin's check as its gate asks it (for the failing test's message)
        from dsp import manage
        from hermes_constants import reset_hermes_home_override, set_hermes_home_override
        token = set_hermes_home_override(str(member))
        try:
            print("serves_members", manage.serves_members("members"), "check",
                  manage.check_member_profile("members").problems, file=sys.stderr)
        finally:
            reset_hermes_home_override(token)
    except Exception as exc:  # noqa: BLE001 -- a diagnosis only
        print("no diagnosis:", type(exc).__name__, exc, file=sys.stderr)
data = {key: sorted(value) for key, value in seen.items()}
data.update(answers=answers, sent=len(sent), error=error, failures=failures,
            threads=[t.name for t in threading.enumerate()][:20])
out_path.write_text(json.dumps(data, indent=1), encoding="utf-8")
print("ok", len(data["opened"]), len(data["written"]), len(data["locked"]), flush=True)
os._exit(0)
