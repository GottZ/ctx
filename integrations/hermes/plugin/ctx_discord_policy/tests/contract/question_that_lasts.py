"""Hermes asked whom it lets in (``dsp.hermes_api.who_gets_in``), in a process of its own, while something happens to the files
between its reading them and the question to its adapter:

    question_that_lasts.py <case> <how the gateway that runs reads what it reads, "" for one that starts>

Hermes tells whether a file changed by its times, and by what is in it as long as it is new, so the same file is another one to it
once it is old enough. The clock of this process therefore says that config.yaml was written just now, whenever Hermes reads it,
and an hour later while the adapter is asked: no test has to wait, and none hangs on how fast the machine is."""

from __future__ import annotations

import contextlib
import io
import json
import os
import sys
import time
from pathlib import Path

sys.path[:0] = [os.environ["HERMES_SRC"], str(Path(__file__).resolve().parents[2])]
CASE, RUNNING = sys.argv[1], sys.argv[2] or None
HOME = Path(os.environ["HERMES_HOME"])
HOUR = 3600 * 10**9

import gateway.run  # noqa: E402, F401  (the import takes seconds, and is none of the question's time here)
from plugins.platforms.discord.adapter import DiscordAdapter  # noqa: E402

from dsp import hermes_api  # noqa: E402

later = 0


def _now() -> int:
    info = (HOME / "config.yaml").stat()
    return max(info.st_mtime_ns, info.st_ctime_ns) + later


def _asked(self, *args, **kwargs):
    global later
    if CASE == "the file grows old":
        later = HOUR
    elif CASE != "the name is another one":
        os.utime(HOME / "config.yaml")
    if CASE == "it reads its lists again by another way":
        had = self._allowed_user_ids
        refresh(self)
        had |= self._allowed_user_ids                       # into the set it has, as it may
        self._allowed_user_ids = had
    try:
        return decide(self, *args, **kwargs)
    finally:
        later = 0


refresh, decide = DiscordAdapter._refresh_live_gates, DiscordAdapter._is_allowed_user
DiscordAdapter._is_allowed_user = _asked
time.time_ns, time.time = _now, lambda: _now() / 1e9
if CASE == "the name is another one":
    owner = next(each for each in DiscordAdapter.__mro__ if "_refresh_live_gates" in vars(each))
    del owner._refresh_live_gates
try:
    with contextlib.redirect_stdout(io.StringIO()):         # Hermes says there which names it looks for
        told = hermes_api.who_gets_in(HOME, RUNNING, {"DISCORD_ALLOW_ALL_USERS": "true"})
except hermes_api.HermesUnavailable as exc:
    told = {"unknown": str(exc)}
print(json.dumps(told))
