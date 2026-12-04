"""Who and where a running Discord turn is, from Hermes' task-local session variables (public seam:
``gateway.session_context.get_session_env``). Nothing here comes from the plugin's own bookkeeping."""

from __future__ import annotations

from dataclasses import dataclass
from typing import Optional

from .. import hermes_api


@dataclass(frozen=True)
class Turn:
    platform: str
    guild_id: str
    chat_id: str
    thread_id: str
    parent_chat_id: str
    message_id: str
    actor_id: str            # who wrote what this turn answers (Hermes' actor; the session user otherwise)
    profile: str

    @property
    def is_discord(self) -> bool:
        return self.platform == "discord"

    @property
    def channel_id(self) -> str:
        """The channel the turn is in: the thread's parent for a thread, else the chat."""
        return self.parent_chat_id or self.chat_id


def current(platform_hint: Optional[str] = None) -> Turn:
    env = hermes_api.session_env
    platform = (env("HERMES_SESSION_PLATFORM") or str(platform_hint or "")).strip().lower()
    return Turn(
        platform=platform,
        guild_id=env("HERMES_SESSION_SCOPE_ID"),
        chat_id=env("HERMES_SESSION_CHAT_ID"),
        thread_id=env("HERMES_SESSION_THREAD_ID"),
        parent_chat_id=env("HERMES_SESSION_PARENT_CHAT_ID"),
        message_id=env("HERMES_SESSION_MESSAGE_ID"),
        actor_id=env("HERMES_SESSION_ACTOR_ID") or env("HERMES_SESSION_USER_ID"),
        profile=env("HERMES_SESSION_PROFILE"),
    )
