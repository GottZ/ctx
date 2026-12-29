"""The checker's process, from its first line to its end. Started by :mod:`.checker`, which sends the code: this file's
:func:`main` runs in a process that is the plugin's, but holds nothing of the gateway's.

Orders come in as lines of JSON on the standard input, what comes of them goes out on a descriptor of its own (what Hermes,
a plugin or a library prints goes to the standard error). The input stays open while the caller wants the process: its end
means the caller is gone, and the process ends with it. Where a reading holds the interpreter so that nothing of this
runs, the kernel ends the process at its alarm.
"""

from __future__ import annotations

import errno
import json
import logging
import os
import queue
import signal
import sys
import threading
import traceback
from typing import Any, Optional

GRACE = 5.0                 # seconds the caller has to end an order at its limit before the process's own alarm does
SPARE = 32                  # MiB beyond the limit, to say with that it was reached
_MIB = 1 << 20


def _bound(megabytes: int) -> bool:
    """Bound the memory of this process; False where the system has no limit that holds (macOS, Windows). On Linux the
    limit is on private data (``RLIMIT_DATA``): address space that is only reserved, as every thread and every allocator
    of a library reserves it, does not count, and mapped program files do not either."""
    try:
        import resource
    except ImportError:
        return False
    try:
        resource.setrlimit(resource.RLIMIT_CORE, (0, 0))
    except (OSError, ValueError):
        pass
    if not sys.platform.startswith("linux"):
        return False
    try:
        hard = resource.getrlimit(resource.RLIMIT_DATA)[1]
        most = (megabytes + SPARE) * _MIB
        if hard != resource.RLIM_INFINITY:
            most = min(most, hard)
        resource.setrlimit(resource.RLIMIT_DATA, (min(megabytes * _MIB, most), most))
    except (OSError, ValueError):
        return False
    return True


def _spare() -> None:
    try:
        import resource

        hard = resource.getrlimit(resource.RLIMIT_DATA)[1]
        resource.setrlimit(resource.RLIMIT_DATA, (hard, hard))
    except (ImportError, OSError, ValueError):
        pass


def _alarm(seconds: float) -> None:
    if hasattr(signal, "setitimer"):
        signal.signal(signal.SIGALRM, signal.SIG_DFL)
        signal.setitimer(signal.ITIMER_REAL, seconds + GRACE if seconds else 0)


def _rss() -> Optional[int]:
    """MiB this process has in memory (psutil, a library Hermes depends on), None where that is not known."""
    try:
        import psutil  # type: ignore

        return int(psutil.Process().memory_info().rss) // _MIB
    except Exception:  # noqa: BLE001
        return None


def _most_used() -> Optional[int]:
    """The most MiB this process ever had in memory (``VmHWM``: this program's alone, ``getrusage`` counts the caller's
    from before it was replaced)."""
    try:
        with open("/proc/self/status", encoding="ascii", errors="replace") as f:
            for line in f:
                if line.startswith("VmHWM:"):
                    return int(line.split()[1]) >> 10
    except (OSError, ValueError, IndexError):
        pass
    return None


class _OutOfMemory:
    """Ends the process when a reading runs out of memory, whoever would catch that: Hermes' readers and the plugin's take an
    error of one file for "nothing there", and a check that missed a skill for want of memory would pass a profile that has
    it. The end itself needs memory: where even that is refused, the mark stands, and no answer goes out (:meth:`look`)."""

    def __init__(self, megabytes: int, say: Any) -> None:
        self.megabytes = megabytes
        self.say = say
        self.hit = False
        monitoring = getattr(sys, "monitoring", None)           # Python 3.12 and newer
        if monitoring is not None:
            for tool in (4, 3, 5):
                try:
                    monitoring.use_tool_id(tool, "ctx_discord_policy")
                except ValueError:
                    continue
                monitoring.register_callback(tool, monitoring.events.RAISE, self._raise)
                monitoring.set_events(tool, monitoring.events.RAISE)
                break

    def _raise(self, code: Any, offset: int, exception: BaseException) -> None:
        if isinstance(exception, MemoryError) or isinstance(exception, OSError) and exception.errno == errno.ENOMEM:
            self.hit = True
            self.end()

    def end(self) -> None:
        _spare()
        self.say({"out_of_memory": _most_used() or _rss()})
        os._exit(0)

    def look(self) -> None:
        """Before an answer goes out: not after a refused allocation, nor from a process that came near its limit, where one
        may have been refused unseen (Python 3.11 has no watch at all, and on a newer one the watch can lack the memory to
        run). What is left on 3.11 is one allocation of more than a tenth of the limit, refused and passed over; the look at a
        home lets Hermes read nothing that asks for one (``hermes_api.home_unreadable``)."""
        if self.hit or (_most_used() or 0) >= self.megabytes * 9 // 10:
            self.end()


class _Forward(logging.Handler):
    """The plugin's log records, for the caller's log."""

    def __init__(self, say: Any) -> None:
        super().__init__(logging.INFO)
        self.say = say

    def emit(self, record: logging.LogRecord) -> None:
        try:
            self.say({"log": record.levelno, "text": self.format(record)})
        except Exception:  # noqa: BLE001 -- a log line never ends a check
            pass


def main(header: dict[str, Any], lines: Any) -> None:
    """Answer the orders of ``lines`` until it ends. Limits first, then everything else."""
    seconds, megabytes = float(header["seconds"]), int(header["megabytes"])
    _alarm(seconds)
    bounded = _bound(megabytes)
    out = os.fdopen(os.dup(1), "w", encoding="utf-8", buffering=1)
    os.dup2(2, 1)
    lock = threading.Lock()

    def say(message: dict[str, Any]) -> None:
        text = json.dumps(message)
        with lock:
            out.write(text + "\n")
            out.flush()

    orders: queue.Queue = queue.Queue()

    def read() -> None:
        for line in lines:
            orders.put(line)
        os._exit(0)                       # the caller closed the input or is gone

    threading.Thread(target=read, name="orders", daemon=True).start()
    if not bounded:
        threading.Thread(target=_watch, args=(megabytes, say), name="memory", daemon=True).start()
    memory = _OutOfMemory(megabytes, say)
    try:
        _serve(header, orders, say, memory)
    except MemoryError:
        memory.end()
    except BaseException:  # noqa: BLE001 -- said on the standard error; the interpreter's own end would wait for the input
        traceback.print_exc()
        sys.stderr.flush()
        os._exit(1)


def _serve(header: dict[str, Any], orders: queue.Queue, say: Any, memory: "_OutOfMemory") -> None:
    plugin_log = logging.getLogger("ctx_discord_policy")
    plugin_log.addHandler(_Forward(say))
    plugin_log.setLevel(logging.INFO)
    plugin_log.propagate = False
    say({"stage": "loading Hermes"})
    from .. import hermes_api
    from . import admission, examine, seen

    leave_out = _code_folders(header)
    while True:
        order = json.loads(orders.get())
        _alarm(float(order["seconds"]))
        if "admission" in order:
            say({"stage": "asking Hermes who gets in"})
            told = admission.answer(order)
            memory.look()
            say({"answer": told})
            _alarm(0)
            continue
        hermes_api.registered_toolsets(order.get("toolsets"))
        with seen.noting(leave_out) as notes:
            answer = examine.examine(order, lambda text: say({"stage": text}))
        answer["seen"] = notes.seen().plain()
        answer["most"] = _most_used() or _rss()
        memory.look()
        say({"answer": answer})
        _alarm(0)


def _watch(megabytes: int, say: Any) -> None:
    """Where the system bounds nothing: end this process once it holds more than ``megabytes``."""
    import time

    while True:
        time.sleep(0.1)
        now = _rss()
        if now is not None and now > megabytes:
            say({"out_of_memory": now})
            os._exit(0)


def _code_folders(header: dict[str, Any]) -> list[str]:
    """Where code lives: the interpreter, its packages and Hermes, and the plugin's own data (:mod:`.seen` leaves them out);
    never a folder that holds the profiles themselves."""
    import site
    import sysconfig

    folders = [sys.prefix, sys.base_prefix, sysconfig.get_path("stdlib"), *site.getsitepackages(), sys.pycache_prefix,
               header["data"]]
    try:
        import hermes_constants  # type: ignore

        folders.append(os.path.dirname(os.path.abspath(str(hermes_constants.__file__))))
    except ImportError:
        pass
    root = os.path.join(os.path.abspath(header["root"]), "")
    return [str(f) for f in folders if f and not root.startswith(os.path.join(os.path.abspath(str(f)), ""))]
