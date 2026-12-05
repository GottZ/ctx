"""DP-05 (red until the wave lands) through Hermes' admission: the member profile carries the plugin's copy
(installed and enabled through Hermes' writer), the server's members are let in by the plugin's apply; then the
member profile's ``config.yaml`` goes. One check of the default profile's copy (``withdraw.run``, what the bot
profile's timer and the listener ask for) takes the member role out of Hermes' Discord allowlist, and the adapter
Hermes builds from the files refuses the member's next message (``_discord_message_admission``). Before the loss, a
check changes nothing; an operator stays admitted."""

from __future__ import annotations

import pytest
from fakes.hermes_homes import install_plugin

from contract.test_with_plugin import _enable, _store_activate
from contract.test_without_plugin import _hermes_objects, admit, build_world, message

pytestmark = pytest.mark.red("DP-05")


def test_a_lost_member_profile_config_takes_the_members_out_at_hermes_admission(hermes, tmp_path, monkeypatch):
    w = build_world(hermes, tmp_path, monkeypatch)
    _store_activate(w)                                                    # the policy store says what was applied
    member_home = w.root / "profiles" / "members"
    install_plugin(member_home / "plugins" / "ctx_discord_policy")
    _enable(member_home)
    from dsp.managed import withdraw

    assert withdraw.run(w.root).withdrawn == []                           # negative: nothing lost, nothing withdrawn
    assert admit(w, message(w, w.d.member, w.d.channel, 320, "hi"))[0]
    (member_home / "config.yaml").unlink()
    withdraw.run(w.root)
    fresh = _hermes_objects(w.root)
    assert not admit(fresh, message(fresh, fresh.d.member, fresh.d.channel, 321, "hi"))[0], \
        "Hermes still admits the member of a server whose member profile lost its config.yaml"
    assert admit(fresh, message(fresh, fresh.d.operator, fresh.d.channel, 322, "hi"))[0]
