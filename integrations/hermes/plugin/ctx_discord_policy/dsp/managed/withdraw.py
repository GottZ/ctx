"""Take a server's members out of Hermes' Discord allowlist when its member profile loses the second line.

A member profile without its ``config.yaml`` (missing or unreadable) runs members' turns with the platform's
default tools, and without the plugin's copy there (not installed, or not in ``plugins.enabled``) nothing of the
plugin checks those turns (``README``: what holds only while the plugin is loaded). The default profile's copy
then takes the server's own entries out of the two admission lists (its member role from
``discord.allowed_roles``, its conversation channels from ``discord.free_response_channels``, only what the
ledger says the plugin added), records the server under ``withdrawn`` in the ledger, tells the operators in one
direct message per check, and the next apply lets the members in again once the profile passes its check.

Narrow on purpose: only a lost second line withdraws (:func:`lost_second_line`); any other finding of the check
is the copy in the member profile's business. Nothing happens before an apply of the running plugin version has
completed (``ledger.armed``), while the setting ``withdraw_on_lost_second_line`` is off, under
``plugins.isolation: host`` (no listener, no timer), in a package-managed Hermes (nothing is written there; the
report says so), or for a server :func:`skip` names.

Wave DP-05 builds this; until then every function here is inert: nothing calls them, :func:`run` withdraws
nothing, :func:`nudge`, :func:`start` and :func:`stop` do nothing, :func:`notice` has no text. :func:`skip` is the
hook point of a later wave (a server the running gateway governs itself is never withdrawn by the plugin); for now
it says ``False`` for every server.
"""

from __future__ import annotations

from dataclasses import dataclass, field
from pathlib import Path
from typing import Callable, Optional

SETTING = "withdraw_on_lost_second_line"   # plugins.entries.ctx_discord_policy.settings; default DEFAULT
DEFAULT = True
INTERVAL = 30.0                            # seconds between two checks of the bot profile's timer


@dataclass(frozen=True)
class Withdrawal:
    """One server taken out: its member profile, why (:func:`lost_second_line`), and the entries removed."""
    guild_id: str
    profile: str
    reason: str
    roles: tuple[str, ...] = ()
    channels: tuple[str, ...] = ()


@dataclass
class WithdrawReport:
    withdrawn: list[Withdrawal] = field(default_factory=list)
    skipped: dict[str, str] = field(default_factory=dict)    # server -> why it was left as it is
    armed: bool = False                                        # an apply of the running version has completed
    written: bool = False                                      # the default profile's config.yaml was written


def skip(guild_id: str, root: Optional[Path] = None) -> bool:
    """Whether the plugin leaves ``guild_id`` to the running gateway: True only for a server the **running**
    gateway governs itself (never decided from the ledger). For now: no server."""
    return False


def lost_second_line(profile: str, root: Optional[Path] = None) -> Optional[str]:
    """Why member profile ``profile`` has lost the second line, or None: its ``config.yaml`` is missing or cannot be
    read, or ``restricted.second_line_problems`` names something (the plugin not installed in its home, or not in
    its ``plugins.enabled``). Any other finding of the member-profile check is None here. Stub: always None."""
    return None


def run(root: Optional[Path] = None, *, now: Optional[Callable[[], float]] = None,
        lock_held: bool = False) -> WithdrawReport:
    """One check: every server whose members Hermes' configuration lets in (``ledger.let_in``) and whose member
    profile :func:`lost_second_line`, unless :func:`skip` names it, is withdrawn in **one** write of the default
    profile (``apply.write_default``), and recorded under ``ledger.WITHDRAWN``. ``lock_held``: the caller holds
    ``apply.configuration_lock``. Stub: withdraws nothing, writes nothing."""
    return WithdrawReport()


def notice(report: WithdrawReport) -> Optional[str]:
    """The one direct message to the operators for ``report`` (every server withdrawn in this check, with its
    member profile and why, and what brings it back), or None when nothing was withdrawn. The caller in the
    gateway process sends it when ``notify_operators`` is on. Stub: None."""
    return None


def nudge(root: Optional[Path] = None, guild_id: Optional[str] = None) -> None:
    """Ask for a :func:`run` soon, off the event loop, at most once per :data:`INTERVAL` (the listener on a
    non-operator's message in a configured server; the platform handler when the bot connects). Never raises,
    never blocks. Stub: does nothing."""
    return None


def start(root: Optional[Path] = None, *, interval: Optional[float] = None) -> None:
    """Start the bot profile's timer: :func:`run` every ``interval`` seconds (default :data:`INTERVAL`), off the
    event loop, once per process and home (a second call keeps the running timer). The platform handler starts it
    when the bot connects. Stub: does nothing."""
    return None


def stop(root: Optional[Path] = None) -> None:
    """Stop the timer :func:`start` started for ``root`` (tests; a plugin reload). Stub: does nothing."""
    return None


__all__ = ["DEFAULT", "INTERVAL", "SETTING", "Withdrawal", "WithdrawReport", "lost_second_line", "notice", "nudge",
           "run", "skip", "start", "stop"]
