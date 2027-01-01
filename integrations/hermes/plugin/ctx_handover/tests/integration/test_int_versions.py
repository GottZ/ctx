"""★ Whole handovers between this version of the plugin and the two before it, both ways: the two machines are not
updated at the same moment, and a handover file can be older than either. The older code comes from git, and each
machine runs in a process of its own with its own version (``_one_version.py``).

An older version reads the fields it knows and works out the id of the plan from those, so a plan that sets a new field
is refused there. A new field that every plan sets makes these tests fail; one that is set in one situation only needs
that situation in ``KINDS``. Such a field needs a way for the older version first."""

from __future__ import annotations

import contextlib
import io
import json
import os
import re
import subprocess
import sys
import tarfile
from pathlib import Path

import pytest

from ctx_handover.tests.conftest import PLUGIN_ROOT
from ctx_handover.tests.fakes.plain_git import run_git
from ctx_handover.tests.integration.harness import UPSTREAM

#: The two versions before this one, each at its commit on ``root``. A new version moves them on.
OLDER = {
    "0.1.25": "2d076441b076ff1340e85e9551d3a256ab70f700",
    "0.1.24": "8a613856852858e62c30372de494d4309454743a",
}
#: Projects with and without git and a secret file. "sub": the session works in a folder of the project; ".ssh": the
#: conversation read a key, which the plan leaves out; "alone": the conversation without its project.
KINDS = ["git", "git .env", "git sub", "no git", "no git .env", "no git .ssh", "alone .env"]


@pytest.fixture(scope="session")
def parent_of(tmp_path_factory):
    """The folder with the package ``ctx_handover`` of a version. Where the history of the repository is missing the
    tests skip; ``CTXH_REQUIRE_HISTORY``, which the workflow sets, makes that an error."""
    parents = {"new": PLUGIN_ROOT.parent}
    for version, commit in OLDER.items():
        git = ["-C", str(PLUGIN_ROOT), "archive", "--prefix=ctx_handover/", commit]
        code = run_git(git, capture_output=True)
        if code.returncode:
            (pytest.fail if os.environ.get("CTXH_REQUIRE_HISTORY") else pytest.skip)(
                f"the code of {version} is not here: {code.stderr.decode()}"
            )
        parents[version] = tmp_path_factory.mktemp(version)
        with tarfile.open(fileobj=io.BytesIO(code.stdout)) as tar:
            tar.extractall(parents[version], filter="data")
    return parents.__getitem__


@contextlib.contextmanager
def machine(parent: Path, base: Path, home: str, **job):
    env = {**os.environ, "PYTHONPATH": os.pathsep.join(filter(None, (UPSTREAM, str(parent))))}
    argv = [sys.executable, "-P", str(Path(__file__).with_name("_one_version.py"))]
    with subprocess.Popen(  # noqa: S603 - fixed argv: this interpreter and a module of the test tree
        [*argv, json.dumps({"base": str(base), "home": home, **job})],
        stdin=subprocess.PIPE, stdout=subprocess.PIPE, env=env, cwd=base, text=True,
    ) as proc:  # fmt: skip
        yield json.loads(proc.stdout.readline())
        proc.stdin.close()


@pytest.mark.parametrize("way", ["file", "push", "pull"])
@pytest.mark.parametrize("older", OLDER)
@pytest.mark.parametrize("writes", ["new", "older"])
def test_int_between_versions(writes, older, way, parent_of, tmp_path):
    """Every handover goes through, and the files arrive, but for the secret one."""
    source, target = map(parent_of, ("new", older) if writes == "new" else (older, "new"))
    if way == "file":
        with machine(source, tmp_path, "source", does="export", kinds=KINDS) as wrote:
            assert wrote["failed"] == {}
        with machine(target, tmp_path, "target", does="import", sessions=wrote["sessions"]) as done:
            pass
    elif way == "push":
        with machine(target, tmp_path, "target", does="listen", kinds=[]) as there:
            peer = {k: there[k] for k in ("pair", "gate")}
            with machine(source, tmp_path, "source", does="push", kinds=KINDS, **peer) as done:
                pass
    else:
        with (
            machine(source, tmp_path, "source", does="listen", kinds=KINDS) as there,
            machine(target, tmp_path, "target", does="pull", **there) as done,
        ):
            pass
    files = [p for p in (tmp_path / "target" / "home").rglob("*") if p.is_file()]
    came = {m[1] for p in files if (m := re.fullmatch("MARK (.*)", p.read_text("utf-8", "replace")))}
    own = {"git": {"committed", "plain", "AGENTS.md", "read"}, "no": {"plain", "AGENTS.md", "read"}, "alone": {"read"}}
    assert (done["failed"], came) == ({}, {f"{k}: {name}" for k in KINDS for name in own[k.split()[0]]})
