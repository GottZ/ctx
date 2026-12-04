"""CI sets DSP_REQUIRE_DISCORD=1: then a missing discord.py is an error, never a silent skip.

The ``ui`` fixture: the /policy interface on a Hermes-shaped world (``tests/replay/uitools.py``) with one
operator in the configuration.
"""

import os

import pytest

if os.environ.get("DSP_REQUIRE_DISCORD") == "1":
    import discord  # noqa: F401


@pytest.fixture
def ui(anchor, monkeypatch, tmp_path):
    pytest.importorskip("discord")
    from dsp import config, hermes_api

    from tests.replay.uitools import OP_ID, UI, make_world

    world = make_world(tmp_path)
    world.install(monkeypatch, hermes_api)
    settings = {"operators": [str(OP_ID)]}
    config.set_reader(lambda home, key, default: settings.get(key, default))
    try:
        yield UI(world, settings)
    finally:
        config.set_reader(None)
