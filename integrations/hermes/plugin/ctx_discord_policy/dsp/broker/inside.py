"""The second Hermes' own first lines: set its limits (``confine.py``), then run Hermes in this very process.

Started by the keeper as ``python -I inside.py``, with what to do as JSON in one environment variable (no key among
it). ``-I``: until the limits are set, Python itself takes nothing from the environment or from a home folder. The
second Hermes' own folder holds both, a place for compiled files (``PYTHONPYCACHEPREFIX``) and one Python runs files of
at every start (``~/.local/lib/python…/site-packages/*.pth``), so what an earlier one left there would run in here
without its limits. Both are given to Hermes after that (:func:`_as_hermes_has_it`), and only then does the process go
to work in that folder: an empty entry in ``LD_LIBRARY_PATH`` means the folder it starts in. Hermes is run the documented way, ``python -m hermes_cli.main gateway run``, from here instead of from a shell: a
process that was once started without its limits cannot be given them later, and this process is no ``hermes gateway
run`` to anything that looks for one by its command line (``hermes gateway stop --all`` ends the gateway, and this
with it).
"""

import importlib.util
import json
import os
import runpy
import socket
import sys
from pathlib import Path

ORDERS = "CTX_DISCORD_POLICY_INSIDE"


def _confine():
    spec = importlib.util.spec_from_file_location("ctx_discord_policy_confine", Path(__file__).with_name("confine.py"))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _as_hermes_has_it(python: dict) -> None:
    """What ``PYTHONPATH`` and the like would have done at the start, and for the processes Hermes starts."""
    os.environ.update(python["environ"])
    sys.path[:0] = python["path"]
    sys.pycache_prefix = python["environ"].get("PYTHONPYCACHEPREFIX")
    os.chdir(python["cwd"])


def _close(confine, orders: dict, done: dict) -> list:
    """Landlock, as far as it goes: the rules for connections are many, and where the kernel has no memory for them the
    others count for more. What is open for that reason."""
    done["landlock"] = 0
    for shut in dict.fromkeys((tuple(orders["shut"]), ())):
        try:
            done["landlock"] = confine.landlock(orders["reads"], orders["writes"], orders["port"],
                                                orders.get("for_sockets", ()), shut)
            return [] if shut or not orders["shut"] else [f"{confine.OTHERS_CONNECTIONS} ({done['landlock_error']})"]
        except OSError as exc:
            done["landlock_error"] = str(exc)
    return []


def _share(confine, orders: dict, done: dict) -> "tuple[list, list]":
    """Its part of the machine's ports (``confine.ask_for_sockets``): the open file for its keeper, and what is open where
    there is none."""
    try:
        if not orders["ports"]:
            raise OSError("the system does not say which ports it gives out")
        asked = confine.ask_for_sockets(orders["ports"])
        done["ports"] = orders["ports"]
        return [asked], []
    except OSError as exc:
        done["ports_error"] = str(exc)
        return [], [f"{confine.ALL_PORTS} ({exc})"]


def main() -> None:
    orders = json.loads(os.environ.pop(ORDERS))
    confine = _confine()
    confine.end_with(int(orders["parent"]))
    os.umask(0o077)
    done = confine.limits(int(orders["memory_bytes"]), int(orders["nice"]), int(orders["open_files"]))
    unprivileged = confine.give_up_privileges()
    connects = _close(confine, orders, done)
    asked, ports = _share(confine, orders, done)
    done["filtered"] = confine.refuse_calls()
    # What it can do all the same, for the state and for a setting that asks for everything. Nothing here: confined.
    done["open"] = confine.missing(done["landlock"], done["filtered"], unprivileged) + connects + ports + [
        f"read {path}, which lies in a folder Hermes needs"
        for path in confine.left_open([*orders["reads"], *orders["writes"]], orders["keep_out"]) if done["landlock"]]
    report = orders.get("report_fd")
    if report is not None:
        with socket.socket(fileno=int(report)) as out:
            socket.send_fds(out, [json.dumps(done).encode() + b"\n"], asked)
    for file in asked:                                  # its keeper has it; whoever had it here could give away every port
        os.close(file)
    if orders["confinement_required"] and done["open"]:
        sys.exit("ctx_discord_policy: not started, as the settings require that it is confined to its own folder. "
                 "It could still " + "; ".join(done["open"]))
    _as_hermes_has_it(orders["python"])
    sys.argv = list(orders["argv"])
    if orders.get("module"):
        runpy.run_module(orders["module"], run_name="__main__", alter_sys=True)
    else:
        runpy.run_path(orders["path"], run_name="__main__")


if __name__ == "__main__":
    main()
