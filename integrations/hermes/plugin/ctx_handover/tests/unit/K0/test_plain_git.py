"""K0: what the tests start of git themselves goes through ``tests.fakes.plain_git.run_git``."""

from __future__ import annotations

import ast

from ctx_handover.tests.conftest import PLUGIN_ROOT

HELPER = "fakes/plain_git.py"


def _starts_of_git(source: str) -> list[int]:
    """The lines that hand ``subprocess`` a command whose first word is git: a list on the spot or under a name."""
    tree = ast.parse(source)
    named = {t.id: n.value for n in ast.walk(tree) if isinstance(n, ast.Assign) for t in n.targets if hasattr(t, "id")}
    lines = []
    for call in ast.walk(tree):
        if not (isinstance(call, ast.Call) and ast.unparse(call.func).startswith("subprocess.") and call.args):
            continue
        word = call.args[0]
        for _ in range(3):  # a name, its list, the name that is the first word
            word = word.elts[0] if isinstance(word, ast.List) and word.elts else word
            word = named.get(word.id, word) if isinstance(word, ast.Name) else word
        if any(isinstance(n, ast.Constant) and n.value == "git" for n in ast.walk(word)):
            lines.append(call.lineno)
    return lines


def test_every_git_of_the_tests_goes_through_the_helper():
    """Mutant: a ``subprocess.run(["git", …])`` anywhere else in ``tests/``."""
    tests = PLUGIN_ROOT / "tests"
    found = {
        str(path.relative_to(tests)): lines
        for path in sorted(tests.rglob("*.py"))
        if (lines := _starts_of_git(path.read_text(encoding="utf-8")))
    }
    assert list(found) == [HELPER], found
