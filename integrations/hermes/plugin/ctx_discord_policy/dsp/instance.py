"""One profile's copy of the plugin: which profile it runs in and what that profile is for the policy.

Hermes loads the plugin once per profile that enables it, as a separate module; nothing is shared between
those copies except files under the default profile's ``plugin-data/ctx_discord_policy/`` (the policy store, the
configuration ledger, the per-message facts).
"""

from __future__ import annotations

import logging
from dataclasses import dataclass
from pathlib import Path
from typing import Any, Optional

from . import hermes_api

logger = logging.getLogger("ctx_discord_policy")


@dataclass(frozen=True)
class Instance:
    plugin_id: str
    profile: str
    home: Path
    root: Path

    @property
    def is_bot_profile(self) -> bool:
        """The default profile: its Discord bot is the one the plugin manages, and it holds the routes."""
        return self.profile == "default"

    def is_member_profile(self) -> Optional[bool]:
        """Whether this profile runs members' turns: the policy names it (general or per server), or the running
        gateway still routes members here until it restarts (``manage.serves_members``). None where that cannot be read;
        never for the default profile, which runs none. ``hooks.runs_as_member`` says what follows for a turn."""
        if self.is_bot_profile:
            return False
        from . import manage

        try:
            return manage.serves_members(self.profile, self.root)
        except Exception:
            logger.warning("ctx_discord_policy: whether profile %r is a member profile cannot be read", self.profile,
                           exc_info=True)
            return None

    @classmethod
    def from_ctx(cls, ctx: Any) -> "Instance":
        home = hermes_api.current_home()
        root = hermes_api.default_root()
        profile = str(getattr(ctx, "profile_name", "") or hermes_api.profile_name_for_home(home) or "default")
        if home.resolve() == root.resolve():
            profile = "default"
        return cls(plugin_id=str(getattr(ctx, "plugin_id", "") or hermes_api.PLUGIN), profile=profile,
                   home=home, root=root)
