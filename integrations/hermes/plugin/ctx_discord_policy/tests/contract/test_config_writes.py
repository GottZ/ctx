"""The configuration manager's writes through Hermes' own writer: foreign entries keep their bytes, the way
back gives the file back, a managed install and a read-only configuration get nothing written, a key in two
places is refused."""

from __future__ import annotations

import time

import pytest
from fakes.hermes_homes import gateway_ended

from contract.test_without_plugin import install_in

OP, GUILD, ROLE = "910000000000000001", "920000000000000001", "940000000000000001"

ORIGINAL = """\
# the operator's own notes stay where they are
model:
  default: test-model   # trailing comment
discord:
  allow_from: ['910000000000000001']
  allowed_roles:
    - '940000000000000099'    # a role the operator added by hand
  typing_indicator: true
approvals:
  smart:
    reviewers: 2
profile_routes:
  - name: theirs
    platform: telegram
    chat_id: '5'
    profile: members
platforms:
  discord:
    enabled: true
"""


@pytest.fixture
def root(hermes, tmp_path, monkeypatch):
    root = tmp_path / "root"
    root.mkdir()
    monkeypatch.setenv("HERMES_HOME", str(root))
    for name in ("DISCORD_ALLOWED_ROLES", "DISCORD_HISTORY_BACKFILL", "GATEWAY_MULTIPLEX_PROFILES"):
        monkeypatch.delenv(name, raising=False)
    (root / "config.yaml").write_text(ORIGINAL, encoding="utf-8")
    from hermes_cli.profiles import create_profile

    create_profile("members", no_alias=True, no_skills=True, seed_model=False)
    install_in(root / "profiles" / "members")
    gateway_ended(root)
    return root


def _desired(state="active"):
    from dsp.capabilities import Capabilities
    from dsp.managed.desired import Desired, Server

    servers = (Server(GUILD, state, "members", member_roles=(ROLE,)),) if state else ()
    return Desired(operators=(OP,), general_profile="members", servers=servers, caps=Capabilities())


def _start(after: bool):
    from dsp.managed.liveness import GatewayStart

    return GatewayStart(7, time.time() + (60 if after else -60), ("default", "members"))


def test_foreign_entries_keep_their_bytes_and_the_way_back_restores_the_file(root):
    from dsp.managed.apply import apply

    apply(_desired(), root=root, start=_start(False))
    report = apply(_desired(), root=root, start=_start(True))
    assert report.admitted == [GUILD]
    written = (root / "config.yaml").read_text(encoding="utf-8")
    for line in ("# the operator's own notes stay where they are", "default: test-model   # trailing comment",
                 "- '940000000000000099'    # a role the operator added by hand", "  - name: theirs"):
        assert line in written, line
    apply(_desired(state=None), root=root, start=_start(True))          # every server out
    assert (root / "config.yaml").read_text(encoding="utf-8") == ORIGINAL


def test_a_managed_install_gets_nothing_written(root, monkeypatch):
    from hermes_cli import config as hc

    from dsp.managed.apply import Refused, apply

    monkeypatch.setattr(hc, "is_managed", lambda: True)
    with pytest.raises(Refused, match="managed"):
        apply(_desired(), root=root, start=_start(False))
    assert (root / "config.yaml").read_text(encoding="utf-8") == ORIGINAL


def test_a_discord_key_in_two_places_is_refused(root):
    from dsp.managed.apply import Refused, apply

    (root / "config.yaml").write_text(ORIGINAL.replace("    enabled: true\n", "    enabled: true\n    extra:\n"
                                                        "      allowed_roles: ['940000000000000098']\n"),
                                      encoding="utf-8")
    before = (root / "config.yaml").read_text(encoding="utf-8")
    with pytest.raises(Refused, match="2 places"):
        apply(_desired(), root=root, start=_start(False))
    assert (root / "config.yaml").read_text(encoding="utf-8") == before


def test_a_read_only_configuration_is_refused_with_the_systems_reason_and_nothing_is_written(root, monkeypatch):
    """A config.yaml on a read-only file system: Hermes' own writer fails, the plugin says why, no file
    changes and nobody is let in. (Injected at ``os.replace`` for config.yaml only: the suite may run as root,
    where permissions do not stop a write.)"""
    import errno
    import os

    from dsp import hermes_api
    from dsp.managed.apply import apply

    real_replace = os.replace

    def read_only(src, dst, *args, **kwargs):
        if os.path.basename(os.fspath(dst)) == "config.yaml":
            raise OSError(errno.EROFS, os.strerror(errno.EROFS), os.fspath(dst))
        return real_replace(src, dst, *args, **kwargs)

    members = root / "profiles" / "members" / "config.yaml"
    members_before = members.read_bytes() if members.exists() else None
    monkeypatch.setattr(os, "replace", read_only)
    with pytest.raises(hermes_api.ConfigNotWritable, match=os.strerror(errno.EROFS)):
        apply(_desired(), root=root, start=_start(False))
    monkeypatch.setattr(os, "replace", real_replace)
    assert (root / "config.yaml").read_text(encoding="utf-8") == ORIGINAL
    assert (members.read_bytes() if members.exists() else None) == members_before
    report = apply(_desired(), root=root, start=_start(True))
    assert report.admitted == []                     # the route was never in force: written only now


def test_with_the_ledger_lost_a_member_role_in_the_allowlist_keeps_the_routes_hermes_loads(root):
    """The ledger is lost after members were let in; the server is then deactivated. Its member role stays in
    Hermes' allowlist (the plugin no longer owns that entry), so its routes, the catch-all route and multiplexing
    stay too, read back through Hermes' own loader: the role's holders keep running in the member profile."""
    from dataclasses import replace

    from dsp import hermes_api
    from dsp.managed.apply import apply
    from dsp.managed.desired import Server
    from dsp.managed.docpath import read_list

    apply(_desired(), root=root, start=_start(False))
    assert apply(_desired(), root=root, start=_start(True)).admitted == [GUILD]
    (hermes_api.plugin_data_dir(root) / "managed.json").unlink()
    gone = replace(_desired(state=None), dormant=(Server(GUILD, "unbound", "members", member_roles=(ROLE,)),))
    report = apply(gone, root=root, start=_start(True))
    assert any(ROLE in p and "by hand" in p for p in report.problems), report.problems
    cfg = hermes_api.effective_gateway_config(root)
    names = [r.name for r in cfg.profile_routes]
    assert "ctx_discord_policy:catch-all" in names and f"ctx_discord_policy:server:{GUILD}:members" in names
    assert cfg.multiplex_profiles is True
    discord = next(pc for key, pc in cfg.platforms.items() if str(getattr(key, "value", key)) == "discord")
    assert ROLE in read_list((getattr(discord, "extra", None) or {}).get("allowed_roles"))[0]


def test_with_the_store_and_the_ledger_lost_the_routes_hermes_loads_stay_while_the_allowlist_holds_its_entries(root):
    """The plugin's data directory is lost after members were let in (store and ledger together): the plugin's
    routes stand in config.yaml without a record, and the member role is an entry of the allowlist the plugin did
    not write now. Runs with nothing configured (no general member profile either) keep the routes, the catch-all
    route and multiplexing, read back through Hermes' own loader, and the hooks count the configuration as
    managed."""
    import shutil
    from dataclasses import replace

    from dsp import hermes_api
    from dsp.managed.apply import apply
    from dsp.managed.docpath import read_list
    from dsp.policy import hooks

    apply(_desired(), root=root, start=_start(False))
    assert apply(_desired(), root=root, start=_start(True)).admitted == [GUILD]
    shutil.rmtree(hermes_api.plugin_data_dir(root))
    lost = replace(_desired(state=None), general_profile=None)
    for _ in range(2):
        report = apply(lost, root=root, start=_start(True))
        assert any("managed.json" in p and "by hand" in p for p in report.problems), report.problems
    cfg = hermes_api.effective_gateway_config(root)
    routes = {r.name: r.profile for r in cfg.profile_routes}
    assert routes.get("ctx_discord_policy:catch-all") == "members"
    assert routes.get(f"ctx_discord_policy:server:{GUILD}:members") == "members"     # the trace of the member role
    assert routes.get(f"ctx_discord_policy:operator:{OP}") == "default"            # operators in default: no own route
    assert cfg.multiplex_profiles is True
    discord = next(pc for key, pc in cfg.platforms.items() if str(getattr(key, "value", key)) == "discord")
    assert ROLE in read_list((getattr(discord, "extra", None) or {}).get("allowed_roles"))[0]
    assert hooks.managing(root)


# Files Hermes' writer makes larger or smaller when it lays them out anew: comments, one-space indentation, lists at the
# column of their key, flow collections without spaces, anchors, quotes, a long line, text beyond ASCII.
LAYOUTS = {
    "comments": ORIGINAL,
    "one-space indentation": "a:\n b:\n  c:\n   d:\n    e:\n     f: 1\n" + "g:\n" + "".join(f" k{i}: 1\n" for i in range(300)),
    "lists at the key's column": "personalities:\n p:\n" + "".join(f" - {i % 10}\n" for i in range(600)),
    "nested lists": "x:\n" + "- - - - - 1\n" * 300,
    "lists nested by one space": "x:\n" + "".join(" " * i + "-\n" for i in range(1, 90)) + (" " * 90 + "- a\n") * 300,
    "flow without spaces": "x: [" + ",".join("1" for _ in range(2000)) + "]\ny: {" + ",".join(f"k{i}: 1" for i in range(400)) + "}\n",
    "anchors": "a: &a {k: 1, l: 2}\n" + "".join(f"b{i}: *a\n" for i in range(300)),
    "quotes and escapes": "".join(f'q{i}: "\\u0001\\u0002 é ☃"\n' for i in range(300)),
    "a long line": "personalities:\n  p: " + "word " * 4000 + "\n",
    "empty": "",
}


@pytest.mark.parametrize("name", sorted(LAYOUTS))
def test_the_file_as_it_would_be_written_is_what_hermes_writer_then_writes(root, name):
    """#731, point 2: the look at a prepared ``config.yaml`` takes the bytes Hermes' writer would leave
    (``hermes_api.config_as_written``), laid out in a copy, before the file is written. They are the bytes the write then
    leaves, the file is not touched and no copy stays; and the stand-in for the file that spares the copy
    (``prepared_unreadable``) is larger than what the writer makes of any of these (``_WRITER_GROWTH``)."""
    import json

    from dsp import hermes_api
    from dsp.managed.reconcile import reconcile
    from dsp.managed.desired import member_wish

    home = root / "profiles" / "members"
    path = home / "config.yaml"
    path.write_text(LAYOUTS[name], encoding="utf-8")
    before = path.read_bytes()
    doc = hermes_api.read_config_raw(home)
    assert reconcile(doc, {"lists": {}, "scalars": {}}, member_wish("members", home, {"notes"}, {"terminal"}))
    laid_out = hermes_api.config_as_written(home, doc)
    assert path.read_bytes() == before
    assert not list(hermes_api.plugin_data_dir().glob("as-written-*"))
    held = len(json.dumps(hermes_api.to_plain(doc), ensure_ascii=False).encode("utf-8"))
    assert len(laid_out) < hermes_api._WRITER_GROWTH * (len(before) + held), (len(laid_out), len(before), held)
    assert hermes_api.prepared_unreadable(home, doc) == []
    hermes_api.write_config_raw(home, doc)
    assert path.read_bytes() == laid_out


def test_red_an_apply_does_not_push_a_member_config_over_the_size_bound(root):
    """#731, point 2, on real Hermes: a member profile's ``config.yaml`` a few bytes under 1 MiB passes the look as it is;
    with the plugin's entries it would not, and every later check would fail on it. The apply writes nothing there, says
    why, lets nobody in, and the profile can still be read. Red on 4.2.6: written, beyond the bound."""
    from dsp import manage
    from dsp import hermes_api
    from dsp.managed import restricted
    from dsp.managed.apply import apply

    home = root / "profiles" / "members"
    path = home / "config.yaml"
    text = path.read_text(encoding="utf-8")
    path.write_text(text + "# " + "x" * (hermes_api.SMALL_FILE_LIMIT - len(text.encode()) - 12) + "\n", encoding="utf-8")
    before = path.read_bytes()
    assert hermes_api.home_unreadable(home) == []
    assert "with the plugin's entries written into it" in manage.check_member_profile("members", root, prepared=True).problems[0]
    for dry_run in (True, False):
        report = apply(_desired(), root=root, start=_start(False), dry_run=dry_run)
        assert report.admitted == [] and any("with the plugin's entries written into it" in p for p in report.problems), \
            report.problems
    assert path.read_bytes() == before and hermes_api.home_unreadable(home) == []
