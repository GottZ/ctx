"""DP-10 (red until the wave lands) on real Hermes: the plugin's configuration for a server on the general
member profile with operators in ``default`` holds no route of the server's own, and Hermes still routes the
server's member to the member profile (catch-all route) and the operator to ``default`` (global operator route),
with the member admitted through the member role as before (``_discord_message_admission``)."""

from __future__ import annotations

import pytest

from contract.test_without_plugin import GUILD, build_world, event_for, message

pytestmark = pytest.mark.red("DP-10")


def test_hermes_routes_a_server_on_the_fallback_without_routes_of_its_own(hermes, tmp_path, monkeypatch):
    w = build_world(hermes, tmp_path, monkeypatch)
    from hermes_yaml import safe_load

    doc = safe_load((w.root / "config.yaml").read_text(encoding="utf-8"))
    own = [r.get("name") for r in doc.get("profile_routes") or []]
    assert not [n for n in own if str(n).startswith(f"ctx_discord_policy:server:{GUILD}:")], own
    # negative: Hermes' routing and admission are what they were with the server's routes
    member = message(w, w.d.member, w.d.channel, 301, "hello")
    operator = message(w, w.d.operator, w.d.channel, 302, "hello")
    assert event_for(w, member).source.profile == "members"             # event_for asserts the admission
    assert event_for(w, operator).source.profile in (None, "default")
