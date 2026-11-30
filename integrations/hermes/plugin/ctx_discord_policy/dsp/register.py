"""What one profile's copy of the plugin registers with Hermes, all through ``PluginContext``.

* every profile: the CLI (``hermes ctx-discord-policy``), the hooks ``pre_llm_call``, ``pre_tool_call`` and
  ``transform_llm_output`` (``dsp.policy.hooks``), the members' channel-history tool (``dsp.tools``);
* the default profile (the bot's) also: ``pre_gateway_dispatch``, the Discord platform handler (``/policy``
  and the listener that prepares each message's facts) and the read-only RPC methods of the settings page.

Each part registers on its own; a part that fails is logged and the others still register. Nothing here
protects members' access: that is Hermes' configuration (``dsp.managed``).
"""

from __future__ import annotations

import logging
from typing import Any

from .instance import Instance

logger = logging.getLogger("ctx_discord_policy")


def _step(name: str, fn: Any, *args: Any) -> None:
    try:
        fn(*args)
    except Exception:
        logger.exception("ctx_discord_policy: registering %s failed", name)


def register(ctx: Any) -> None:
    instance = Instance.from_ctx(ctx)
    from . import cli, tools
    from .policy import hooks

    _step("the CLI", cli.register, ctx)
    _step("the hooks", hooks.register, ctx, instance)
    _step("the channel-history tool", tools.register, ctx, instance)
    if instance.is_bot_profile:
        from . import rpc

        _step("the Discord platform handler", ctx.register_platform_handler, "discord", platform_handler(instance))
        _step("the RPC methods", rpc.register, ctx, instance)
    logger.info("ctx_discord_policy loaded in profile %s", instance.profile)


def platform_handler(instance: Instance) -> Any:
    """``factory(native, adapter)``: Hermes calls it when the default profile's Discord bot connects."""

    def discord_platform_handler(native: Any, adapter: Any) -> None:
        from . import manage
        from .store.schema import snowflake

        bot_id = snowflake(getattr(native, "application_id", None)) or \
            snowflake(getattr(getattr(native, "user", None), "id", None))
        if not bot_id:
            logger.warning("ctx_discord_policy: the connected Discord bot has no application id yet")
            return
        _step("the bot id", manage.record_bot, bot_id, instance.root)
        from .discord_side import listener
        from .ui import commands as ui_commands

        _step("the message listener", listener.install, native, bot_id, instance.root)
        _step("/policy", ui_commands.install, native, bot_id, instance.root)

    return discord_platform_handler
