"""P-F (design 02 §7.3): the README names every access-group field and every setting of this axis.
Red on S1: the README predates both."""

from __future__ import annotations

import pytest
from fakes import access_host as ah

pytestmark = pytest.mark.access_cluster("P-F")

_PKG = ah.load_plugin("ctx_checkpoint_access_pf")
acc = ah.plugin_module(_PKG, "memory.access")
README = (ah.PLUGIN_DIR / "README.md").read_text(encoding="utf-8")


@pytest.mark.parametrize("name", sorted(acc.SCHEMA))
def test_readme_names_every_field(name):
    assert f"`{name}`" in README and "Access groups" in README


@pytest.mark.parametrize("name", sorted(acc.SETTINGS_DEFAULTS))
def test_readme_names_every_setting(name):
    assert f"`{name}`" in README and "Access groups" in README


@pytest.mark.parametrize(
    "heading", ["Access groups", "Base blocks", "Recipe for restricted profiles", "What this does not promise"]
)
def test_readme_has_the_sections(heading):
    assert heading in README
