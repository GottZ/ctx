"""A member profile's working directory: ``<profile home>/ctx_discord_policy/workspace``, empty.

A member's turn resolves ``@file:``/``@folder:``/``@diff``/``@git:`` references of the member's message, and
finds the context files of its system prompt (``AGENTS.md``, ``CLAUDE.md``, ``.hermes.md``, ``.cursorrules``),
in the terminal working directory of the routed profile (``gateway/session_context_refs.py:34-44``,
``agent/prompt_builder.py:1770-1800``). Without ``terminal.cwd`` that is the gateway process's ``$HOME``. The plugin
points it here, at an empty folder of the profile's own.

The folder holds one thing: an empty git repository (``.git`` with ``HEAD``, ``objects/``, ``refs/`` and nothing
else). Hermes looks for the git root by walking up from the working directory to the file system's root
(``agent/prompt_builder.py:113-117``): the ``AGENTS.md`` chain and ``.hermes.md`` are read from every folder between
that root and the working directory, and ``@diff``/``@git:`` run git there, which finds the nearest repository
the same way. The empty repository is that root, so a repository the Hermes home happens to live in (a compose
checkout, a versioned ``~/.hermes``) stays out of members' turns: ``@diff`` shows nothing, ``@git:`` finds no
commit, no parent folder's context file is read.

:func:`inspect` says whether the folder is exactly that; :func:`create` makes it (the folder claimed by ``mkdir``,
which never takes over one that is there, then its repository, built under a temporary name, renamed into it) and
reads it back; :func:`remove` takes away what :func:`create` made, while it is still exactly that.
"""

from __future__ import annotations

import os
import shutil
import stat
import tempfile
from pathlib import Path
from typing import Optional

from .. import hermes_api

DIRNAME = "ctx_discord_policy"
NAME = "workspace"
HEAD = "ref: refs/heads/main\n"
_GIT_ENTRIES = {"HEAD", "objects", "refs"}

OK, MISSING, BAD = "ok", "missing", "bad"


def path(home: os.PathLike | str) -> str:
    """The workspace of the profile whose home is ``home`` (absolute, not resolved: ``terminal.cwd`` holds it)."""
    return os.path.join(os.path.abspath(os.fspath(home)), DIRNAME, NAME)


def _lstat(target: Path) -> Optional[os.stat_result]:
    try:
        return target.lstat()
    except FileNotFoundError:
        return None


def _real_dir(target: Path) -> bool:
    st = _lstat(target)
    return st is not None and stat.S_ISDIR(st.st_mode)


def inspect(home: os.PathLike | str) -> tuple[str, Optional[str]]:
    """``(state, problem)``: ``ok``; ``missing`` (the plugin can create it: nothing in the way); or ``bad`` with
    what is wrong. Every part below the profile home must be a real folder (no symbolic link)."""
    home = Path(home)
    parent = home / DIRNAME
    folder = parent / NAME
    try:
        st = _lstat(parent)
        if st is None:
            return MISSING, None
        if not stat.S_ISDIR(st.st_mode):
            return BAD, f"{parent} is not a folder (a symbolic link or a file)"
        st = _lstat(folder)
        if st is None:
            return MISSING, None
        if not stat.S_ISDIR(st.st_mode):
            return BAD, f"{folder} is not a folder (a symbolic link or a file)"
        entries = _first_names(folder, 5)
        if entries != {".git"}:
            extra = sorted(entries - {".git"})
            shown = ", ".join(hermes_api.shown(name) for name in extra[:3])
            return BAD, (f"{folder} is not empty ({shown}{', ...' if len(extra) > 3 else ''}): "
                         "members' messages could reach it; empty it (or remove it, the next apply recreates it)"
                         if extra else f"{folder} lacks its empty git repository; remove the folder, the next apply "
                         "recreates it")
        git = folder / ".git"
        if not _real_dir(git) or _first_names(git, len(_GIT_ENTRIES) + 1) != _GIT_ENTRIES:
            return BAD, (f"{git} is not the plugin's empty repository; remove the folder, the next apply "
                         "recreates it")
        head = git / "HEAD"
        st = _lstat(head)
        if st is None or not stat.S_ISREG(st.st_mode) or _head_text(head) != HEAD:
            return BAD, f"{head} was changed; remove the folder, the next apply recreates it"
        for name in ("objects", "refs"):
            if not _real_dir(git / name) or _first_names(git / name, 1):
                return BAD, f"{git / name} was changed; remove the folder, the next apply recreates it"
    except (OSError, ValueError) as exc:
        return BAD, f"{folder} cannot be read ({exc})"
    return OK, None


def _first_names(folder: Path, most: int) -> set[str]:
    """The names of the first ``most`` entries of ``folder`` (in the order the file system lists them): enough to tell
    whether it holds what the plugin left there, without listing a folder someone filled without end."""
    names: set[str] = set()
    with os.scandir(folder) as entries:
        for entry in entries:
            names.add(entry.name)
            if len(names) >= most:
                break
    return names


def _head_text(head: Path) -> Optional[str]:
    """``HEAD`` as text, line ends read as ``read_text`` reads them; None when it is longer than the plugin's, not
    UTF-8, or cannot be read (a folder the process may not search): then it is not the plugin's."""
    try:
        text = hermes_api.read_small(head, limit=4 * len(HEAD)).decode("utf-8")
    except (OSError, ValueError):
        return None
    return text.replace("\r\n", "\n").replace("\r", "\n")


def create(home: os.PathLike | str, created: Optional[list[str]] = None) -> list[str]:
    """Create the workspace (and ``ctx_discord_policy/`` when missing); returns the folders created, outermost
    first, nothing when the workspace is there already. Raises ``OSError`` when it cannot, or when what is there
    afterwards is not the workspace. ``created``: a list each folder is added to as it is made, so a caller knows
    what an attempt that fails has made. A folder someone else makes in between is never replaced or listed: it is
    taken as it is when it is the workspace, and left in place (``OSError``) when it is not."""
    home = Path(home)
    parent = home / DIRNAME
    created = [] if created is None else created
    state, problem = inspect(home)
    if state == OK:
        return created
    if state == BAD:
        raise OSError(problem)
    if _lstat(parent) is None:
        parent.mkdir(mode=0o700)
        created.append(str(parent))
    folder = parent / NAME
    if _lstat(folder) is None:
        staging = Path(tempfile.mkdtemp(prefix=".workspace-", dir=parent))
        try:
            git = staging / ".git"
            git.mkdir(mode=0o700)
            (git / "objects").mkdir(mode=0o700)
            (git / "refs").mkdir(mode=0o700)
            (git / "HEAD").write_text(HEAD, encoding="utf-8")
            # Publish without replacing: os.rename would take over an empty folder made since the check (Unix renames
            # a directory over an empty one). mkdir claims the folder or fails because something is there; the
            # repository then moves into the plugin's own folder in one rename.
            try:
                os.mkdir(folder, 0o700)
            except FileExistsError:
                pass                      # made by someone else in between: inspected below, never claimed
            else:
                created.append(str(folder))
                os.rename(git, folder / ".git")
        finally:
            if staging.exists():
                shutil.rmtree(staging, ignore_errors=True)
    state, problem = inspect(home)
    if state != OK:
        raise OSError(problem or f"{folder} could not be created")
    return created


def remove(home: os.PathLike | str, created: list[str]) -> Optional[str]:
    """Take away the folders :func:`create` made (``created``), innermost first, each only while it is what the
    plugin left there; returns why something stays, or None."""
    home = Path(home)
    folder, parent = home / DIRNAME / NAME, home / DIRNAME
    kept = None
    if str(folder) in created and _lstat(folder) is not None:
        if inspect(home)[0] == OK:
            shutil.rmtree(folder)
        else:
            kept = f"{folder} was changed since the plugin created it and stays"
    if str(parent) in created and _real_dir(parent):
        try:
            parent.rmdir()
        except OSError:
            kept = kept or f"{parent} is not empty and stays"
    return kept
