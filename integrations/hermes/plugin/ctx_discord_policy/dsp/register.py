"""What one profile's copy of the plugin registers with Hermes, all through ``PluginContext``.

* every profile: the CLI (``hermes ctx-discord-policy``), the hooks ``pre_gateway_dispatch``, ``pre_llm_call``,
  ``pre_tool_call`` and ``transform_llm_output`` (``dsp.policy.hooks``; Hermes runs ``pre_gateway_dispatch`` with
  the plugins of the profile a message is routed to), the members' channel-history tool (``dsp.tools``);
* every profile but the default one also: the middleware ``llm_request`` and the hooks ``pre_api_request`` and
  ``post_api_request``, which keep the operator's machines and home channels out of what a member's turn asks the model
  (``dsp.turn.machines``, ``dsp.turn.homes``);
* a profile whose answers do not stream, as those for members, also: the hook ``on_stream_end``, which only listens;
* the default profile (the bot's) also: the Discord platform handler (``/policy``, the listener that prepares
  each message's facts, the timer that withdraws a server whose member profile lost the plugin's second line,
  ``dsp.managed.withdraw``, and, where a member profile is switched on for it, the relay to the second Hermes its members'
  turns run in, ``dsp.second``) and the read-only RPC methods of the settings page.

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
    # Static imports (Hermes' admission lints follow them), each in its own try: a part that fails to import
    # or to register leaves the others registered.
    try:
        from . import cli
        _step("the CLI", cli.register, ctx)
    except Exception:
        logger.exception("ctx_discord_policy: loading the CLI failed")
    try:
        from .policy import hooks
        _step("the hooks", hooks.register, ctx, instance)
    except Exception:
        logger.exception("ctx_discord_policy: loading the hooks failed")
    try:
        from . import tools
        _step("the channel-history tool", tools.register, ctx, instance)
    except Exception:
        logger.exception("ctx_discord_policy: loading the channel-history tool failed")
    if instance.is_bot_profile:
        _step("the end of the relay for members' turns", _when_unloaded, ctx, instance.root)
        _step("the Discord platform handler", ctx.register_platform_handler, "discord", platform_handler(instance))
        try:
            from . import rpc
            _step("the RPC methods", rpc.register, ctx, instance)
        except Exception:
            logger.exception("ctx_discord_policy: loading the RPC methods failed")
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
        try:
            from .discord_side import listener
            _step("the message listener", listener.install, native, bot_id, instance.root)
        except Exception:
            logger.exception("ctx_discord_policy: loading the message listener failed")
        try:
            from . import snapshot
            _step("the server directory", snapshot.install, native, bot_id, instance.root)
        except Exception:
            logger.exception("ctx_discord_policy: loading the server directory failed")
        try:
            from .ui import commands as ui_commands
            _step("/policy", ui_commands.install, native, bot_id, instance.root)
        except Exception:
            logger.exception("ctx_discord_policy: loading /policy failed")
        try:
            from .managed import withdraw
            _step("the check of the member profiles' second line", _second_line_check, withdraw, native,
                  instance.root)
        except Exception:
            logger.exception("ctx_discord_policy: loading the check of the member profiles' second line failed")
        try:
            from .second import relay
            _step("the relay for members' turns in a second Hermes", relay.start, instance.root)
        except Exception:
            logger.exception("ctx_discord_policy: loading the relay for members' turns failed")

    return discord_platform_handler


def _when_unloaded(ctx: Any, root: Any) -> None:
    """A copy of the plugin that goes takes its port and the broker with it; the next one opens them again."""
    from .second import relay

    on_unload = getattr(ctx, "on_unload", None)
    if callable(on_unload):
        on_unload(lambda: relay.stop(root))


def _second_line_check(withdraw: Any, native: Any, root: Any) -> None:
    """When the bot connects: how the check tells the operators, its timer (one per process and home), and one
    check now. Called through the module (``withdraw.start``, ``withdraw.nudge``)."""
    withdraw.set_messenger(root, _operator_messenger(native))
    withdraw.start(root)
    withdraw.nudge(root)


def _operator_messenger(native: Any) -> Any:
    """``send(text)`` from any thread: a direct message to every operator through ``/policy``'s notifier, on the event
    loop of the connected client; None outside a running loop."""
    import asyncio

    try:
        loop = asyncio.get_running_loop()
    except RuntimeError:
        return None

    def send(text: str) -> None:
        async def deliver() -> None:
            from .ui import items

            binding = items.binding_for(native)
            if binding is None:
                logger.warning("ctx_discord_policy: /policy is not installed, so the operators were not told that "
                               "members were taken out")
                return
            await binding.notify.dm_operators(text)

        asyncio.run_coroutine_threadsafe(deliver(), loop)

    return send
