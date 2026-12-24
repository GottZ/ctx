"""Hermes plugin ``ctx_discord_policy``: members of your Discord servers talk to the bot in a restricted Hermes
profile; the operators keep their own.

The protection is Hermes' own configuration (``profile_routes`` with a catch-all route into a restricted
profile, a member role in Discord's allowlist, admin lists, ``approvals.approvers``), written by this plugin
only when an operator acts (``/policy`` or ``hermes ctx-discord-policy``). At runtime the plugin adds the turn
context of each server and its own tools through public hooks; it changes nothing in Hermes.

Hermes imports this file once per profile that enables the plugin, each time as a separate module; the
package below is imported relatively, so every profile gets its own copy and no state is shared through the
process.
"""

from __future__ import annotations

from typing import Any

PLUGIN_VERSION = "4.2.13"   # the docs tests check it against plugin.yaml and dsp.__version__


def register(ctx: Any) -> None:
    from .dsp.register import register as _register

    _register(ctx)
