"""Session files under HERMES_HOME (layer L3, stdlib only; DESIGN §6.11, §10.6, INTERFACES §4.1).

Seven kinds of files belong to a session without living in its workspace; their kind strings are K0's
``policy.HERMES_FILE_KINDS`` (``SESSION_FILE_KINDS`` here, kept equal by a test), their folders
``policy.HERMES_FILE_AREAS``. Paths of Hermes' own code below are those of v1.1.0:

* ``spillover`` — large tool results, ``<home>/cache/spillover/<name>``, named in the transcript by the marker
  ``Full output saved to: <path>`` (``tools/results.py``, ``_build_persisted_message``). Hermes v1.1.0 also puts there
  what it cuts from hook output, webhook payloads and script output (``agent/hook_output_spill.py``,
  ``save_full_text``), named by the marker ``full content saved to <path>; open it with read_file``;
* ``hook_outputs`` — truncated hook output of Hermes before v1.1.0, ``<home>/hook_outputs/<session id>/<name>``, marker
  ``… full content saved to <path>]``, plus every file in the lineage's per-session directories. A session that moved
  to v1.1.0 keeps these files and their markers;
* ``pruned`` — the original of a tool result Hermes shortened in the stored conversation (v0.23.3 and later: when the
  provider's cache has expired, and in a compaction), ``<home>/cache/pruned/<name>``. The row only keeps a stub, so this
  file is the last copy of the result. Marker ``full result: <path>`` (``tools/results.py``, ``_with_pointer``) or a
  line ``- <path>`` of the list under a compaction summary (``archive_list_for_summary``), the path written with
  ``~`` when the Hermes home lies below the user's home;
* ``native_inputs`` — retained images, ``<document cache>/native-inputs/<sha256>/<name>``, marker
  ``[Image attached at: <path>]`` (``agent/image_replay.py:34``); replay only accepts a file whose sha256 equals
  its directory name (``agent/image_replay.py:75-90``);
* ``terminal_output`` — the full output of a terminal command whose result kept only a head/tail window,
  ``<home>/cache/terminal-output/<name>``, named in the tool result's JSON as ``"full_output_path": "<path>"``
  (``terminal_backends/environment_output.py``, ``tools/terminal_tool_result.py``; L3-F10);
* ``exec_output`` — the full output of an ``execute_code`` script, ``<home>/cache/exec/<name>``, in the tool result's
  JSON as ``"stdout_spill_path"`` (``tools/code_execution_tool.py``, ``tools/code_kernel.py``);
* ``subagent_output`` — the full answer of a subagent whose result was cut, ``<home>/cache/delegation/<name>``. A
  subagent that ran in the background reports in a message: marker ``Full subagent output saved to: <path>``; one the
  turn waited for in the tool result's JSON as ``"summary_full_path"`` (``agent/subagents/results.py``).

The original of a shortened result can name a file in turn (it was the preview of a larger one): ``discover`` reads the
originals it carries for the same markers.

A file one of these markers names in the Hermes home but outside the folder of its kind, or in another Hermes home by a
name that is not unique, is refused by name (``discover``, reason ``hermes``), not dropped: that is how a folder Hermes
moves shows up.

A kind K0 does not list yet is still referenced but refused by ``discover`` (reason ``hermes``) and never placed.

The source side discovers references (``references``) and files (``discover``, with the plan's policy). The
target side places a received file from its **kind and checked basename only** (``target_path``): a peer's
``rel`` or ``source_path`` never chooses a directory (SEC 2.3), and the native-input directory is the sha256 of
the bytes actually received.
"""

from __future__ import annotations

import json
import os
import re
import stat
from collections.abc import Iterable, Mapping, Sequence
from dataclasses import dataclass
from pathlib import Path, PurePosixPath, PureWindowsPath

from .errors import PolicyDenied
from .model import HermesPaths
from .paths import check_rel, rules_for
from .policy import HERMES_FILE_AREAS, HERMES_FILE_KINDS, PolicyConfig, is_hermes_protected

SPILLOVER = "spillover"
HOOK_OUTPUTS = "hook_outputs"
NATIVE_INPUTS = "native_inputs"
TERMINAL_OUTPUT = "terminal_output"
PRUNED = "pruned"
EXEC_OUTPUT = "exec_output"
SUBAGENT_OUTPUT = "subagent_output"
SESSION_FILE_KINDS: tuple[str, ...] = (
    SPILLOVER,
    HOOK_OUTPUTS,
    NATIVE_INPUTS,
    TERMINAL_OUTPUT,
    PRUNED,
    EXEC_OUTPUT,
    SUBAGENT_OUTPUT,
)
"""Every kind this module discovers and places (K0's ``HERMES_FILE_KINDS`` gates discovery and placement)."""

SPILL_RE: re.Pattern = re.compile(r"^Full (?:subagent )?output saved to: (.+)$", re.MULTILINE)
"""Every marker below is tied to the start or the end of its line, so one quoted in the JSON of another result (a
``session_search`` over other conversations) is not taken for this session's own."""
HOOK_RE: re.Pattern = re.compile(
    r"full content saved to (.{1,4096}?)(?:; open it with read_file[^\]\r\n]*)?\]$", re.MULTILINE
)
"""Both forms of the marker: before v1.1.0 the path ends it, since then an instruction follows the path."""
IMAGE_RE: re.Pattern = re.compile(r"^\[Image attached at: (.+)\]$", re.MULTILINE)
PRUNED_RE: re.Pattern = re.compile(
    r"(?:full result: |^- )((?:~|/|[A-Za-z]:)[^\r\n]{0,4096}?/cache/pruned/[A-Za-z0-9_.-]+)$", re.MULTILINE
)
"""The pointer in the stub of a shortened tool result, and the list a compaction appends to its summary for the
originals no remaining row names: always ``/``-separated, the name in Hermes' own alphabet."""
_JSON_KINDS = {
    "full_output_path": TERMINAL_OUTPUT,
    "stdout_spill_path": EXEC_OUTPUT,
    "summary_full_path": SUBAGENT_OUTPUT,
}
JSON_PATH_RE: re.Pattern = re.compile(
    r'"(' + "|".join(_JSON_KINDS) + r')"\s*:\s*"((?:[^"\\\x00-\x1f]|\\.)*)"',
)
"""The file handles in the JSON results of the terminal, execute_code and delegate tools (the value is a JSON string
literal, decoded before use)."""

_SHA256_RE = re.compile(r"^[0-9a-f]{64}$")
_ROOTED = re.compile(r"~?[/\\]|[A-Za-z]:[/\\]")
_UUID_NAME = re.compile(r"[0-9a-f]{32}\.txt")
_TEXT_NAME = re.compile(r"[A-Za-z0-9_.-]+\.(?:txt|json)")
"""What Hermes calls the files of ``pruned``, ``exec_output`` and ``subagent_output``. Its own folders and logs beside
them (``cache/delegation/live``) have other names."""
_TEXT_FIELDS = ("content", "api_content")
_MARKERS = (
    ((SPILLOVER, SUBAGENT_OUTPUT), SPILL_RE),
    ((HOOK_OUTPUTS, SPILLOVER), HOOK_RE),
    ((NATIVE_INPUTS,), IMAGE_RE),
    ((PRUNED,), PRUNED_RE),
)
"""Each marker with the kinds its path can belong to: the folder decides."""
_POSIX_RULES = rules_for("linux", False)


@dataclass(frozen=True)
class HermesFile:
    """One session file on the source: ``rel`` is relative to its kind's area root (DESIGN §6.2)."""

    kind: str
    source_path: str
    rel: str
    size: int
    session_id: str | None


def area_root(kind: str, hermes: HermesPaths) -> Path:
    """The directory of ``kind`` under ``hermes`` (the anchor of ``HermesFile.rel``)."""
    if kind == NATIVE_INPUTS:
        return Path(hermes.document_cache) / "native-inputs"
    area = HERMES_FILE_AREAS.get(kind)
    if area is None:
        raise PolicyDenied(f"unknown session file kind {kind!r}", reason="hermes")
    return Path(hermes.home).joinpath(*area)


def _texts(value: object) -> Iterable[str]:
    if isinstance(value, str):
        yield value
    elif isinstance(value, list):
        for part in value:
            if isinstance(part, Mapping):
                text = part.get("text")
                if isinstance(text, str):
                    yield text
            elif isinstance(part, str):
                yield part


def _below_home(path: str, hermes: HermesPaths) -> bool:
    try:
        rel = Path(path).relative_to(hermes.home)
    except (TypeError, ValueError):
        return False
    return bool(rel.parts) and ".." not in rel.parts and "\x00" not in path


def _rel_in_area(path: str, kind: str, hermes: HermesPaths) -> str | None:
    """``path`` relative to the kind's area when it lies there with the kind's shape, else ``None``."""
    try:
        p = Path(path)
    except (TypeError, ValueError):
        return None
    if not p.is_absolute() or "\x00" in path:
        return None
    root = area_root(kind, hermes)
    try:
        rel = p.relative_to(root)
    except ValueError:
        return None
    parts = rel.parts
    if len(parts) != (2 if kind in (HOOK_OUTPUTS, NATIVE_INPUTS) else 1):
        return None
    if kind == NATIVE_INPUTS and not _SHA256_RE.match(parts[0]):
        return None
    rel_text = "/".join(parts)
    try:
        check_rel(rel_text, _POSIX_RULES)
    except PolicyDenied:
        return None
    return rel_text


def _json_paths(text: str) -> Iterable[tuple[str, str]]:
    """``(kind, path)`` of the file handles in a tool result (JSON string literals, escapes decoded)."""
    if not any(key in text for key in _JSON_KINDS):
        return
    for match in JSON_PATH_RE.finditer(text):
        try:
            value = json.loads(f'"{match.group(2)}"')
        except ValueError:
            continue
        if isinstance(value, str):
            yield _JSON_KINDS[match.group(1)], value


def _elsewhere(path: str, kind: str) -> tuple[str, ...] | None:
    """The components of ``path`` below the folder of ``kind`` in another Hermes home, or None when it ends in no such
    folder. Hermes names one file by several paths: ``~/.hermes/…`` or, in its container image, ``~/…``
    (``display_hermes_home``), ``/root/.hermes/…`` inside a sandbox. And a session that came here from another machine
    still names that machine's."""
    if _ROOTED.match(path) is None:
        return None
    parts = tuple(p for p in re.split(r"[/\\]+", path) if p)
    area = ("native-inputs",) if kind == NATIVE_INPUTS else HERMES_FILE_AREAS[kind]
    depth = 2 if kind in (HOOK_OUTPUTS, NATIVE_INPUTS) else 1
    cut = len(parts) - depth
    return parts[cut:] if cut >= len(area) and parts[cut - len(area) : cut] == area else None


def _is_unique(kind: str, name: str) -> bool:
    """The name alone says which file is meant. Not for a long tool result: it is named after the provider's call id,
    and some providers count those from 0 in every conversation."""
    return kind != SPILLOVER or _UUID_NAME.match(name) is not None


def _without_preview(text: str) -> str:
    """The part of a stored tool result Hermes wrote itself: a result it moved to a file ends in a preview of that file,
    with the line breaks of its content, and a conversation quoted in there would pass for this one."""
    if not text.startswith("<persisted-output>"):
        return text
    return text.partition("\nPreview (first ")[0]


def references(
    rows: Iterable[Mapping],
    lineage_ids: Sequence[str],
    hermes: HermesPaths,
    *,
    unplaced: dict[str, None] | None = None,
) -> list[dict]:
    """Session-file references of a transcript plus the lineage's hook-output directories (no policy, no reads).

    Returns ``{"kind", "source_path", "rel", "session_id"}`` dicts (the capsule's ``hermes_file_refs``),
    unique by ``source_path``, in discovery order. A path inside the kind's own area counts as it stands; a path that
    ends in the kind's folder of another home counts as the file of that name here, where the name is unique.
    ``unplaced`` (optional) collects what a marker names in a Hermes home and neither rule places.
    """
    out: dict[str, dict] = {}
    elsewhere: dict[str, str] = {}

    def put(kind: str, path: str) -> bool:
        rel = _rel_in_area(path, kind, hermes)
        if rel is None:
            return False
        session_id = rel.split("/", 1)[0] if kind == HOOK_OUTPUTS else None
        out.setdefault(path, {"kind": kind, "source_path": path, "rel": rel, "session_id": session_id})
        return True

    def add(kinds: Sequence[str], path: str) -> None:
        path = path.strip()
        if path in out or any(put(kind, path) for kind in kinds):
            return
        if not _below_home(path, hermes):
            for kind in kinds:
                below = _elsewhere(path, kind)
                if below is None:
                    continue
                if kind == HOOK_OUTPUTS:  # a folder per session, named after another id here: looked up below
                    elsewhere[path] = below[-1]
                    return
                if _is_unique(kind, below[-1]) and put(kind, str(area_root(kind, hermes).joinpath(*below))):
                    return
                break
            else:
                return  # not a file of a Hermes home
        if unplaced is not None:
            unplaced[path] = None

    for row in rows:
        for field in _TEXT_FIELDS:
            for text in _texts(row.get(field)):
                own = _without_preview(text)
                for kinds, pattern in _MARKERS:
                    if pattern is IMAGE_RE and "Image attached at" not in text:
                        continue
                    for match in pattern.finditer(own):
                        add(kinds, match.group(1))
                for kind, path in _json_paths(text):
                    add((kind,), path)
    hook_root = area_root(HOOK_OUTPUTS, hermes)
    for sid in lineage_ids:
        directory = hook_root / str(sid)
        try:
            entries = sorted(os.scandir(directory), key=lambda e: e.name)
        except OSError:
            continue
        for entry in entries:
            try:
                if entry.is_file(follow_symlinks=False):
                    add((HOOK_OUTPUTS,), os.path.join(directory, entry.name))
            except OSError:
                continue
    if unplaced is not None and elsewhere:
        here = {ref["rel"].rpartition("/")[2] for ref in out.values() if ref["kind"] == HOOK_OUTPUTS}
        unplaced.update((path, None) for path, name in elsewhere.items() if name not in here)
    return list(out.values())


def discover(
    rows: Iterable[Mapping],
    lineage_ids: Sequence[str],
    hermes: HermesPaths,
    cfg: PolicyConfig,
    *,
    rejected: list[tuple[str, str]] | None = None,
) -> list[HermesFile]:
    """Session files the plan may carry: references that exist as regular files (no symlinks) within
    ``cfg.max_hermes_file_bytes`` and outside every Hermes credential store. ``rejected`` (optional) collects
    ``(source_path, reason)`` for the rest (``missing`` | ``symlink`` | ``special`` | ``size`` | ``hermes``), also for a
    file a marker names in a Hermes home that ``references`` cannot place (``hermes``)."""
    found: list[HermesFile] = []
    unplaced: dict[str, None] = {}
    queue = references(rows, lineage_ids, hermes, unplaced=unplaced)
    seen = {ref["source_path"] for ref in queue}
    for ref in queue:  # grows: the original of a shortened result can itself name a file
        path = ref["source_path"]
        reason = None
        try:
            st = os.lstat(path)
        except FileNotFoundError:
            reason = "missing"
        except OSError:
            reason = "unreadable"
        else:
            if stat.S_ISLNK(st.st_mode):
                reason = "symlink"
            elif not stat.S_ISREG(st.st_mode):
                reason = "special"
            elif st.st_size > cfg.max_hermes_file_bytes:
                reason = "size"
            elif (
                ref["kind"] not in HERMES_FILE_KINDS  # K0 does not list the kind (yet): never carried
                or _resolves_outside_area(path, ref["kind"], hermes)
                or is_hermes_protected(Path(path), cfg, session_file_kind=ref["kind"])
            ):
                reason = "hermes"
        if reason is not None:
            if rejected is not None:
                rejected.append((path, reason))
            continue
        found.append(HermesFile(ref["kind"], path, ref["rel"], int(st.st_size), ref["session_id"]))
        if ref["kind"] == PRUNED:
            for inner in references(({"content": _read_text(path)},), lineage_ids, hermes, unplaced=unplaced):
                if inner["source_path"] not in seen:
                    seen.add(inner["source_path"])
                    queue.append(inner)
    if rejected is not None:
        rejected.extend((path, "hermes") for path in unplaced)
    return found


def _read_text(path: str) -> str:
    """The text of a session file that is about to be carried ("" when it cannot be read: the pack step says so)."""
    try:
        with open(os.open(path, os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0)), encoding="utf-8", errors="replace") as fh:
            return fh.read()
    except OSError:
        return ""


def _resolves_outside_area(path: str, kind: str, hermes: HermesPaths) -> bool:
    root = os.path.realpath(area_root(kind, hermes))
    real = os.path.realpath(path)
    return os.path.commonpath([root, real]) != root or real == root


def checked_basename(name: str) -> str:
    """The last component of a peer-supplied name, validated as one safe path component (``PolicyDenied``).

    Both separators count, so ``../../.bashrc`` and ``..\\x`` reduce to their final component; the result must
    pass ``paths.check_rel`` for POSIX and Windows targets and contain no separator.
    """
    if not isinstance(name, str) or not name:
        raise PolicyDenied("empty session file name", reason="empty")
    base = PureWindowsPath(PurePosixPath(name).name).name
    if not base or base in {".", ".."} or "/" in base or "\\" in base:
        raise PolicyDenied(f"unsafe session file name {name[:80]!r}", reason="dot_or_empty_component")
    check_rel(base, _POSIX_RULES)
    check_rel(base, rules_for("windows", True))
    return base


def _session_segment(session_id: str) -> str:
    """The per-session directory name, sanitised like ``agent/hook_output_spill.py:_configured_spill_dir``."""
    segment = (session_id or "no-session").replace("/", "_").replace("\\", "_").replace("..", "_")
    check_rel(segment, _POSIX_RULES)
    return segment


def hook_outputs_dir(target: HermesPaths, new_session_id: str) -> Path:
    """The folder received hook outputs of a session go to on this host: ``<home>/hook_outputs/<new session id>``
    (``target_path``). The conversation names them under the previous machine's segment folders; the note says where
    they are here (M10, note part ``hook_outputs_dir``)."""
    return area_root(HOOK_OUTPUTS, target) / _session_segment(new_session_id)


def target_path(kind: str, basename: str, content_sha256: str, target: HermesPaths, new_session_id: str) -> Path:
    """Where a received session file goes on this host — from ``kind`` and the checked ``basename`` only.

    ``hook_outputs`` → ``<home>/hook_outputs/<new session id>/<name>``; ``native_inputs`` → ``<document
    cache>/native-inputs/<sha256 of the received bytes>/<name>``; every other kind → its folder in
    ``policy.HERMES_FILE_AREAS``, e.g. ``<home>/cache/spillover/<name>``.
    """
    if kind not in HERMES_FILE_KINDS:
        raise PolicyDenied(f"unknown session file kind {kind!r}", reason="hermes")
    name = checked_basename(basename)
    root = area_root(kind, target)
    if kind == HOOK_OUTPUTS:
        return hook_outputs_dir(target, new_session_id) / name
    if kind in (PRUNED, EXEC_OUTPUT, SUBAGENT_OUTPUT) and not _TEXT_NAME.fullmatch(name):
        raise PolicyDenied(f"not a name Hermes gives such a file: {name[:80]!r}", reason="hermes")
    if kind != NATIVE_INPUTS:
        return root / name
    if not isinstance(content_sha256, str) or not _SHA256_RE.match(content_sha256):
        raise PolicyDenied("native input needs the sha256 of the received bytes", reason="hermes")
    return root / content_sha256 / name


def placement(ref: Mapping, content_sha256: str, target: HermesPaths, new_session_id: str) -> Path:
    """``target_path`` for a peer-supplied reference: only ``kind`` and the basename of ``rel`` are used."""
    return target_path(str(ref.get("kind")), str(ref.get("rel") or ""), content_sha256, target, new_session_id)
