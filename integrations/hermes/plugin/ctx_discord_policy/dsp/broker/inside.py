"""The second Hermes' own first lines: set its limits (``confine.py``), then run Hermes in this very process.

Started by the keeper as ``python -P inside.py``, with what to do as JSON in one environment variable (no key among
it). Hermes is run the documented way, ``python -m hermes_cli.main gateway run``, from here instead of from a shell: a
process that was once started without its limits cannot be given them later, and this process is no ``hermes gateway
run`` to anything that looks for one by its command line (``hermes gateway stop --all`` ends the gateway, and this
with it).
"""

import importlib.util
import json
import os
import runpy
import sys
from pathlib import Path

ORDERS = "CTX_DISCORD_POLICY_INSIDE"


def _confine():
    spec = importlib.util.spec_from_file_location("ctx_discord_policy_confine", Path(__file__).with_name("confine.py"))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def main() -> None:
    orders = json.loads(os.environ.pop(ORDERS))
    confine = _confine()
    confine.end_with(int(orders["parent"]))
    os.umask(0o077)
    done = confine.limits(int(orders["memory_bytes"]), int(orders["nice"]))
    done.update(landlock=0, left_open=[])
    if orders["confinement"] != "off":
        try:
            done["landlock"] = confine.landlock(orders["reads"], orders["writes"])
            done["left_open"] = confine.left_open([*orders["reads"], *orders["writes"]], orders["keep_out"])
        except OSError as exc:
            done["landlock_error"] = str(exc)
    report = orders.get("report_fd")
    if report is not None:
        with os.fdopen(int(report), "w", encoding="utf-8") as out:
            out.write(json.dumps(done) + "\n")
    if orders["confinement"] == "required" and (not done["landlock"] or done["left_open"]):
        sys.exit("ctx_discord_policy: this process cannot be confined to its own folder, and the settings require it")
    sys.argv = list(orders["argv"])
    if orders.get("module"):
        runpy.run_module(orders["module"], run_name="__main__", alter_sys=True)
    else:
        runpy.run_path(orders["path"], run_name="__main__")


if __name__ == "__main__":
    main()
