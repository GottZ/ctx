"""A finding names its cause and a remedy that works (#738, point 4)."""

from __future__ import annotations

import pytest
from unit.test_manage import world  # noqa: F401  (fixture)

from dsp import hermes_api, manage
from dsp.managed import restricted


def test_two_keys_that_read_as_one_are_named_and_nothing_is_guessed_beside_them(world):
    """Hermes reads such a file and keeps both keys; the plain copy the check compares cannot. Red on 4.2.8: "missing or
    cannot be read", and beside it that the plugin is not in ``plugins.enabled``, where it is."""
    path = world.home("members") / "config.yaml"
    path.write_text(world.text("members") + "personalities:\n  1: a\n  '1': b\n", encoding="utf-8")
    problems = restricted.check("members", world.root).problems
    assert len(problems) == 1 and "two keys of one mapping read as '1'" in problems[0], problems
    assert "is missing" not in problems[0] and "plugins.enabled" not in problems[0], problems
    prepared = manage.check_member_profile("members", world.root, prepared=True).problems
    assert len(prepared) == 1 and "two keys of one mapping read as '1'" in prepared[0], prepared


def test_a_file_that_is_missing_or_that_hermes_refuses_is_named_as_such(world):
    path = world.home("members") / "config.yaml"
    path.write_text("- a list\n", encoding="utf-8")
    assert "not a mapping" in (hermes_api.config_read_problem(world.home("members")) or "")
    problems = restricted.check("members", world.root).problems
    assert "not a mapping" in problems[0] and not any("plugins.enabled" in p for p in problems), problems
    path.unlink()
    assert hermes_api.config_read_problem(world.home("members")) == hermes_api.MISSING_CONFIG
    problems = restricted.check("members", world.root).problems
    assert problems[0].startswith("its config.yaml is missing") and any("plugins.enabled" in p for p in problems), problems
    world.write("members", {"model": {"default": "m"}})
    assert hermes_api.config_read_problem(world.home("members")) is None


@pytest.mark.parametrize("name, file", [("OP_SERVICE_ACCOUNT_TOKEN", ".op.env"), ("MY_NAME", ".env")])
def test_a_name_of_the_env_that_may_be_allowed_says_with_which_entry(world, name, file):
    """``.op.env`` with ``OP_SERVICE_ACCOUNT_TOKEN`` is Hermes' own way to 1Password. Red on 4.2.8: no entry named."""
    home = world.home("members")
    (home / file).write_text(f"{name}=x\n", encoding="utf-8")
    text, = restricted.env_check(home)
    assert text.text.startswith(f"its {file} sets {name}") and text.text.endswith(
        f"you may allow it (member_profile_keys: env:{name})"), text
    assert restricted.env_check(home, unlocked=(f"env:{name}",)) == ()
