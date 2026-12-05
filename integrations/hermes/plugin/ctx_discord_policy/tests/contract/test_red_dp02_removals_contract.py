"""DP-02 (red until the wave lands; issue #588 of this repository) on real Hermes: a pause in a run whose
member-profile write fails still takes the member role out of the default profile's ``config.yaml`` (Hermes' own
reader and writer), and Hermes' admission (``_discord_message_admission`` on the adapter built from the files) then
refuses the member. The failing write is stood in by hand (the suite runs as root in places, where file modes do not
stop a write)."""

from __future__ import annotations

import time

import pytest

from contract.test_without_plugin import GUILD, _hermes_objects, admit, build_world, message

pytestmark = pytest.mark.red("DP-02")


def test_a_pause_reaches_hermes_admission_although_the_member_profiles_write_fails(hermes, tmp_path, monkeypatch):
    w = build_world(hermes, tmp_path, monkeypatch)
    assert admit(w, message(w, w.d.member, w.d.channel, 310, "hi"))[0]       # the control: admitted
    from hermes_cli.config import atomic_config_replace, read_user_config_raw
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    from dsp import hermes_api
    from dsp.capabilities import Capabilities
    from dsp.managed.apply import apply
    from dsp.managed.desired import Desired, Server
    from dsp.managed.liveness import GatewayStart

    member_home = w.root / "profiles" / "members"
    path = member_home / "config.yaml"
    token = set_hermes_home_override(str(member_home))
    try:
        doc = read_user_config_raw(path)
        doc["gateway"].pop("strict", None)              # the run has something to write into the member profile
        atomic_config_replace(path, doc)
    finally:
        reset_hermes_home_override(token)
    written = hermes_api.write_config_raw
    failed = []

    def failing(home, document):
        if str(home) == str(member_home):
            failed.append(str(home))
            raise hermes_api.ConfigNotWritable(f"{home}/config.yaml: simulated failure")
        return written(home, document)

    # plumbing (by hand): the member profile's write fails
    monkeypatch.setattr(hermes_api, "write_config_raw", failing)
    paused = Desired(operators=("910000000000000001",), general_profile="members", caps=Capabilities(),
                     servers=(Server(GUILD, "paused", "members", member_roles=(GUILD,)),))
    try:
        apply(paused, root=w.root, start=GatewayStart(2, time.time() - 30, ("default", "members")))
    except Exception:                                    # noqa: BLE001 -- whether and how it raises: the wave's choice
        pass
    assert failed, "the run never tried to write the member profile"
    fresh = _hermes_objects(w.root)                     # Hermes' objects from the files, as the role gate reads them
    assert not admit(fresh, message(fresh, fresh.d.member, fresh.d.channel, 311, "hi"))[0], \
        "the pause was not written: Hermes still admits the member"
    # negative: the operator is still admitted (allow_from), and the member profile's file is as it was
    assert admit(fresh, message(fresh, fresh.d.operator, fresh.d.channel, 312, "hi"))[0]
    assert "strict" not in (hermes_api.read_config_raw(member_home).get("gateway") or {})
