"""Where Hermes would wait on a file of a profile's home while the plugin has it read or write the profile's configuration,
the plugin refuses first (#738, point 1), against Hermes' own code. The unit suite has the plugin's side of every case and
of the state only Hermes reads (``tests/unit/test_waiting_reads.py``).
"""

from __future__ import annotations

import os
import threading
import time

import pytest

from contract.test_member_profile import _edit_member_config, _test_home
from contract.test_without_plugin import GUILD, MEMBER_ROLE, OP, _forget_plugin_modules, build_world


def _held(fn, fifo, seconds):
    """``(whether fn had not ended after ``seconds``, what it returned or raised)``. A reader that waits on ``fifo`` is
    let go afterwards (the FIFO is opened for writing and closed), so no thread and no lock of it outlives the test."""
    box: dict = {}

    def run():
        try:
            box["value"] = fn()
        except Exception as exc:  # noqa: BLE001 -- handed to the test
            box["value"] = exc
    thread = threading.Thread(target=run, daemon=True)
    thread.start()
    thread.join(seconds)
    held = thread.is_alive()
    deadline = time.monotonic() + 60
    while thread.is_alive() and time.monotonic() < deadline:
        try:
            os.close(os.open(fifo, os.O_WRONLY | os.O_NONBLOCK))
        except OSError:
            pass
        thread.join(0.05)
    assert not thread.is_alive(), "the reader could not be let go"
    return held, box["value"]


def _in(home, fn):
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    token = set_hermes_home_override(str(home))
    try:
        return fn()
    finally:
        reset_hermes_home_override(token)


@pytest.mark.parametrize("profile", ["members", "owner"])
@pytest.mark.parametrize("name", ["config.yaml", ".managed"])
def test_red_no_entry_of_the_plugin_waits_on_a_profiles_configuration(hermes, tmp_path, monkeypatch, profile, name):
    """A FIFO in the place of the file, or of the package manager's marker Hermes reads beside it, in a member profile and
    in an operators' profile: Hermes' own reader or writer waits on it (the gap); the plugin's dry run, apply and release,
    which hold the configuration lock, end at once and name the file. Red on 4.2.8: the apply waited for the marker in
    both profiles and for the operators' file, the release for each."""
    from hermes_cli.config import atomic_config_replace, read_user_config_raw, require_readable_config_before_write
    from hermes_cli.profiles import create_profile

    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    create_profile("owner", no_alias=True, no_skills=True, seed_model=False)
    from dsp.capabilities import Capabilities
    from dsp.managed.apply import apply, release_profiles
    from dsp.managed.desired import Desired, Server
    from dsp.managed.liveness import GatewayStart

    server = Server(GUILD, "active", "members", owner_profile="owner", member_roles=(MEMBER_ROLE,), conversation_channels=())
    wanted = Desired(operators=(OP,), general_profile="members", caps=Capabilities(), servers=(server,))
    nothing = Desired(operators=(OP,), general_profile=None, caps=Capabilities())
    pids = iter(range(3, 100))

    def start():
        pid = next(pids)
        return GatewayStart(pid, time.time() + 3600 * pid, ("default", "members", "owner"))       # after each write
    try:
        apply(wanted, root=w.root, start=start())
        home = w.root / "profiles" / profile
        path = home / name
        document = _in(home, lambda: read_user_config_raw(home / "config.yaml"))
        # something to write into either profile
        _edit_member_config(w, lambda doc: doc.setdefault("memory", {}).update(memory_enabled=True))
        owner = w.root / "profiles" / "owner"
        _in(owner, lambda: atomic_config_replace(owner / "config.yaml", {"model": {"default": "m"}}))
        saved = path.read_bytes() if path.exists() else None
        path.unlink(missing_ok=True)
        os.mkfifo(path)
        gap, _ = _held(lambda: _in(home, lambda: (require_readable_config_before_write(home / "config.yaml"),
                                                  atomic_config_replace(home / "config.yaml", document))), path, 5)
        path.unlink(missing_ok=True)                   # let go, Hermes' writer replaced it
        os.mkfifo(path)
        hermes.write_report(f"waiting-{profile}-{name.strip('.')}", {"hermes_waits": gap})
        assert gap, "Hermes did not wait on the FIFO: this case shows nothing"
        for dry_run in (True, False):
            held, report = _held(lambda dry_run=dry_run: apply(wanted, root=w.root, dry_run=dry_run, start=start()), path, 60)
            assert not held, "the apply waited"
            if profile == "members" or name == "config.yaml" or not dry_run:
                text = "; ".join(getattr(report, "problems", None) or [str(report)])
                assert f"{path} is a FIFO" in text, text
        path.unlink()
        if saved is not None:
            path.write_bytes(saved)
        apply(nothing, root=w.root, start=start())
        saved = path.read_bytes() if path.exists() else None
        path.unlink(missing_ok=True)
        os.mkfifo(path)
        held, report = _held(lambda: release_profiles(root=w.root, start=start()), path, 60)
        assert not held, "the release waited"
        assert any(f"{path} is a FIFO" in p for p in report.problems), report.problems
        assert profile not in report.written and report.written, report.written        # the other one is given back
    finally:
        _forget_plugin_modules()


def test_red_the_marker_of_the_bots_home_is_looked_at_before_hermes_reads_it(hermes, tmp_path, monkeypatch):
    """Whether a package manager owns this Hermes the plugin asks Hermes before it writes anything, and Hermes reads the
    ``.managed`` of the home the process runs in for it: a FIFO there held an apply before it had said anything, and a
    write with the configuration lock (the review of this version). Hermes itself waits (the gap)."""
    from hermes_constants import get_managed_system

    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    from dsp import hermes_api

    marker = w.root / ".managed"
    try:
        assert hermes_api.managed_system() is None
        os.mkfifo(marker)
        gap, _ = _held(get_managed_system, marker, 3)
        assert gap, "Hermes did not wait on the FIFO: this case shows nothing"
        for ask in (hermes_api.managed_system, lambda: hermes_api.write_config_raw(w.root, {"model": {"default": "m"}})):
            held, answer = _held(ask, marker, 30)
            assert not held, "the plugin waited"
            assert isinstance(answer, hermes_api.ConfigNotWritable) and f"{marker} is a FIFO" in str(answer), answer
        marker.unlink()
        marker.write_text("nixos", encoding="utf-8")
        assert hermes_api.managed_system() == "nixos"
    finally:
        _forget_plugin_modules()
