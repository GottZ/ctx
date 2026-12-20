"""The plugin's only door into Hermes: public plugin surfaces and the published plugin API.

Every Hermes import of the runtime lives here, inside a function, so (a) unit tests run without Hermes, (b)
a missing or renamed name fails one call (``HermesUnavailable``) instead of the import of the plugin, and
(c) the list of what the plugin touches is one file long. Imported names are on Hermes' published plugin
API (``hermes_cli/data/plugin_api.json``): ``hermes_constants``, ``hermes_cli.config``, ``hermes_yaml``,
``gateway.config``, ``gateway.status``, ``gateway.session_context:get_session_env``, ``agent.secret_scope``,
``hermes_cli.plugin_events`` (the settings page's change event), ``tools.skills_tool:find_all_skills``,
``tools.skills_tool:skill_search_dirs`` and ``tools.skill_usage:read_skill_name`` (the skills of a member
profile), ``agent.context_references`` (the ``@`` references Hermes would expand in a
message), ``gateway.platforms.helpers:tag_safe_display_name`` (a display name as Hermes labels a message with it),
``hermes_yaml:safe_load`` (skill bundles); ``psutil`` is a library Hermes depends on,
not Hermes. Some names are not on that API, each imported read-only where it is used and explained there:
``hermes_cli.config_effective.load_user_config_effective`` and ``hermes_cli.tools_config._get_platform_tools``
(:func:`effective_discord_toolsets`: what a member profile's turn really gets), ``toolsets.TOOLSETS`` and
``hermes_cli.tools_config._get_plugin_toolset_keys`` (:func:`toolset_names`: the toolsets Hermes knows),
``hermes_cli.config_effective._effective`` (:func:`effective_config`: the configuration as Hermes loads it),
``hermes_cli.managed_scope.load_managed_env`` (:func:`managed_env_values`: the administrator's managed .env),
``hermes_cli.env_loader._parse_dotenv_file`` (:func:`dotenv_loaded_values`: a profile's .env as the loader of a
process's environment reads it), ``hermes_cli.dotenv_parser.decode_dotenv_bytes`` and
``hermes_cli.dotenv_parser.parse_dotenv_text`` (:func:`_dotenv_readings`: a profile's .env decoded and parsed as Hermes
does before it fills in its references, uninterpolated; 1.0.4 and newer),
``gateway.profile_routing`` (:func:`route_capabilities`: which route fields Hermes knows), and
``speech.transcription.settings.BUILTIN_STT_PROVIDERS``, ``speech.command_provider.BUILTIN_TTS_PROVIDERS``,
``tools.transcription_common.BUILTIN_STT_PROVIDERS`` and ``tools.tts_tool.BUILTIN_TTS_PROVIDERS``
(:func:`builtin_speech_providers`: Hermes' own speech providers), and ``hermes_cli.left_core_migration.LEFT_CORE``,
``hermes_cli.left_core_migration.feature_in_use`` and ``hermes_cli.left_core_migration.retired_platform_keys``
(:func:`left_core_installs`, :func:`platform_names`, :func:`platform_env_names`: the features that left Hermes' core,
which Hermes installs into a home that uses one, and the platforms among them), and
``hermes_cli.left_core_migration.migrate`` (on 0.23.2 the module above: its ``_read_config``, ``_marked``,
``_predates_split``, ``_INSTALLED_KEY``, ``_DEFAULT_INSTALLED_KEY`` and the names ``_pending``'s code refers to;
:func:`_left_core_ruled_out`: the records Hermes' installer reads before it installs). One writes:
``hermes_cli.config_backups.backup_config`` with ``hermes_cli.config_backups.list_config_backups``
(:func:`keep_good_copy`: the good copy of a member profile's file the plugin wrote, which Hermes writes itself of a
file it parses as the active home and falls back to when the file breaks; nothing else of Hermes' backups is
touched).

Nothing here assigns to a Hermes object or wraps a Hermes function. Private names of Hermes are read only where
listed above (of ``_pending`` only the names its code refers to, :func:`_left_core_ruled_out`; it is never called).
"""

from __future__ import annotations

import contextlib
import copy
import errno
import os
import re
import stat
import string
import sys
import threading
import time
from pathlib import Path
from typing import Any, Iterable, Iterator, Optional

PLUGIN = "ctx_discord_policy"
# Hermes' profile id rule (``hermes_constants`` / ``hermes_cli.profiles``), mirrored so the plugin can
# compute a profile's home without the private profiles module. ``default`` is the root home.
PROFILE_ID = re.compile(r"[a-z0-9][a-z0-9_-]{0,63}")


class HermesUnavailable(RuntimeError):
    """A Hermes name the plugin needs is missing (another Hermes version) or failed."""


class ConfigNotWritable(RuntimeError):
    """The Hermes configuration may not or could not be written; nothing was changed."""


# ── homes and profiles ───────────────────────────────────────────────────────────────────────────────

def default_root() -> Path:
    """The default profile's home (where the bot, the routes and the plugin's data live)."""
    try:
        from hermes_constants import get_default_hermes_root
    except ImportError as exc:
        raise HermesUnavailable(f"hermes_constants.get_default_hermes_root: {exc}") from exc
    return Path(get_default_hermes_root())


def current_home() -> Path:
    try:
        from hermes_constants import get_hermes_home
    except ImportError as exc:
        raise HermesUnavailable(f"hermes_constants.get_hermes_home: {exc}") from exc
    return Path(get_hermes_home())


def valid_profile_name(name: Any) -> bool:
    return isinstance(name, str) and bool(PROFILE_ID.fullmatch(name))


def profile_home(name: str, root: Optional[Path] = None) -> Path:
    """Home of profile ``name`` (``default`` is the root itself)."""
    if not valid_profile_name(name):
        raise ValueError(f"not a Hermes profile name: {name!r}")
    base = Path(root) if root is not None else default_root()
    return base if name == "default" else base / "profiles" / name


def profile_exists(name: str, root: Optional[Path] = None) -> bool:
    """True when ``name`` is ``default`` or a live named profile (identity present, not deleted)."""
    if name == "default":
        return True
    home = profile_home(name, root)
    if not home.is_dir():
        return False
    try:
        from hermes_constants import named_profile_is_live
    except ImportError:
        return (home / "config.yaml").is_file() or (home / "profile.yaml").is_file()
    try:
        return bool(named_profile_is_live(home))
    except Exception:
        return False


def list_profiles(root: Optional[Path] = None) -> list[str]:
    base = Path(root) if root is not None else default_root()
    names = ["default"]
    folder = base / "profiles"
    if folder.is_dir():
        for child in sorted(folder.iterdir()):
            if child.is_dir() and valid_profile_name(child.name) and child.name != "default" \
                    and profile_exists(child.name, base):
                names.append(child.name)
    return names


def profile_name_for_home(home: Path) -> Optional[str]:
    try:
        from hermes_constants import profile_name_for_home as _name
    except ImportError:
        return None
    try:
        return _name(home)
    except Exception:
        return None


@contextlib.contextmanager
def home_override(home: os.PathLike | str) -> Iterator[None]:
    """Run Hermes' config readers and writers for ``home`` (Hermes' own task-local override)."""
    try:
        from hermes_constants import reset_hermes_home_override, set_hermes_home_override
    except ImportError as exc:
        raise HermesUnavailable(f"hermes_constants home override: {exc}") from exc
    token = set_hermes_home_override(str(home))
    try:
        yield
    finally:
        reset_hermes_home_override(token)


def plugin_data_dir(home: Optional[Path] = None) -> Path:
    """``<home>/plugin-data/ctx_discord_policy`` (default home unless given), created with 0700."""
    base = Path(home) if home is not None else default_root()
    path = base / "plugin-data" / PLUGIN
    path.mkdir(parents=True, exist_ok=True)
    with contextlib.suppress(OSError):
        path.chmod(0o700)
    return path


# ── configuration ────────────────────────────────────────────────────────────────────────────────────

def config_path(home: os.PathLike | str) -> Path:
    return Path(home) / "config.yaml"


def managed_system() -> Optional[str]:
    """Name of the package manager that owns this Hermes, or None (configuration writable)."""
    try:
        from hermes_cli import config as hc
    except ImportError as exc:
        raise HermesUnavailable(f"hermes_cli.config: {exc}") from exc
    if not hc.is_managed():
        return None
    with contextlib.suppress(Exception):
        from hermes_constants import get_managed_system
        return str(get_managed_system() or "a package manager")
    return "a package manager"


def read_config_raw(home: os.PathLike | str) -> dict[str, Any]:
    """``config.yaml`` of ``home`` exactly as written (comment-preserving document, no defaults); ``{}`` when
    the file does not exist. Raises ``ConfigNotWritable`` when it exists but cannot be read or parsed."""
    try:
        from hermes_cli.config import require_readable_config_before_write
    except ImportError as exc:
        raise HermesUnavailable(f"hermes_cli.config.require_readable_config_before_write: {exc}") from exc
    path = config_path(home)
    try:
        with home_override(home):
            data = require_readable_config_before_write(path)
    except HermesUnavailable:
        raise
    except Exception as exc:
        raise ConfigNotWritable(f"{path}: {exc}") from exc
    return data if isinstance(data, dict) else {}


def write_config_raw(home: os.PathLike | str, document: dict[str, Any]) -> None:
    """Replace ``config.yaml`` of ``home`` with ``document`` atomically, comments preserved (Hermes'
    ``atomic_config_replace``: temp file + rename, refuses an unreadable target). ``document`` must be
    the complete file as read by :func:`read_config_raw` with the plugin's changes applied."""
    system = managed_system()
    if system:
        raise ConfigNotWritable(f"this Hermes is managed by {system}; its configuration is not written by "
                                "plugins. Apply the change through the package manager's configuration.")
    try:
        from hermes_cli.config import atomic_config_replace
    except ImportError as exc:
        raise HermesUnavailable(f"hermes_cli.config.atomic_config_replace: {exc}") from exc
    path = config_path(home)
    try:
        with home_override(home):
            atomic_config_replace(path, document)
    except Exception as exc:
        raise ConfigNotWritable(f"{path}: {exc}") from exc
    with contextlib.suppress(OSError):
        path.chmod(0o600)


def keep_good_copy(home: os.PathLike | str) -> Optional[str]:
    """Make ``config.yaml`` of ``home`` Hermes' newest good copy of the file (``hermes_cli.config_backups.backup_config
    (path, "good")``, Hermes' own writer: it skips a copy identical to the newest, moves older backup files of the home
    into ``backups/config/`` and keeps the newest copies, as for its own). A process that finds the file broken serves
    the last parse it made, else the newest good copy (``hermes_cli/config_effective.py:_recover_user_raw``); a newest
    copy that does not parse leaves it nothing (``config_backups.load_newest_good_backup``: older copies are not tried).
    Hermes writes that copy when it parses the file as the active home; since Hermes 1.0.1 (``6dde8a83c84``: the skill
    readers fill the shared parse cache) a load that the shared cache answers writes none, and in the process that
    applied, every later load is answered from it, so the newest good copy on disk stayed the file from before the
    plugin prepared it.

    The file is read once, and those bytes must parse as a mapping (else nothing is copied: a broken file must never
    become the copy Hermes falls back to). Hermes' writer copies the file as it is on disk, so the copy is compared with
    those bytes afterwards: equal, the copy is what was parsed. The file can change in between (an editor saving it; the
    same window as Hermes' own parse and copy, ``config_effective._record_parsed_user_raw``): then the copy is a version
    the plugin did not parse. One that parses is the file as it is now, and the text says so; one that does not parse is
    replaced, through Hermes' writer in the next second, by the file as it is then if that parses, and otherwise named:
    the plugin deletes nothing in Hermes' folder. Hermes names a copy after the second it is made and writes none under
    a name that exists: when the newest copy was made in the last two seconds and holds an older version, the plugin
    tries once more in the next second. None when the newest good copy holds exactly the bytes the plugin parsed, and
    without Hermes (the plugin's unit tests; every Hermes the plugin supports has the writer); else why not."""
    try:
        from hermes_cli.config_backups import backup_config, list_config_backups
    except ImportError:
        return None
    path = config_path(home)
    try:
        data = read_small(path)
        if _yaml_mapping(data) is None:
            return f"{path} does not parse; Hermes' good copy of it was left as it is"
        checked = True                     # ``data`` is what this run parsed (False: a version saved meanwhile)
        with home_override(home):
            for attempt in range(3):
                if attempt:
                    time.sleep(1.05 - time.time() % 1)
                backup_config(path, "good")
                newest = list_config_backups(path, "good")[:1]
                if not newest:
                    return f"Hermes keeps no good copy of {path}"
                copied = newest[0].read_bytes()
                saved_meanwhile = (f"Hermes' newest good copy of {path} is a version of the file saved while the "
                                   "plugin applied, not the one this run checked; the next check reads it")
                if copied == data:
                    return None if checked else saved_meanwhile
                now = read_small(path)
                if _yaml_mapping(copied) is None:
                    # A version saved between the read and Hermes' copy, which does not parse, is the newest copy now:
                    # copy the file as it is now if that parses, else say so.
                    if _yaml_mapping(now) is None:
                        return (f"Hermes' newest good copy of {path} ({newest[0].name}) is a version of the file saved "
                                "while the plugin applied that does not parse, like the file now: a process that finds "
                                "config.yaml broken would start without its configuration; fix config.yaml, then apply "
                                "again")
                    data, checked = now, now == data and checked
                    continue
                if copied == now:
                    return saved_meanwhile      # a version saved meanwhile that parses: Hermes copied it
                if not _made_just_now(newest[0].name):
                    break
    except Exception as exc:
        return f"Hermes' good copy of {path} could not be written ({exc.__class__.__name__})"
    return f"Hermes' newest good copy of {path} is not the file the plugin wrote"


def _yaml_mapping(data: bytes) -> Optional[dict[str, Any]]:
    """:func:`yaml_mapping`, as :func:`keep_good_copy` parses a file."""
    return yaml_mapping(data)


def yaml_mapping(data: bytes, *, nested: bool = True) -> Optional[dict[str, Any]]:
    """``data`` as the text Hermes' readers parse (:func:`_hermes_text`: UTF-8, a byte order mark dropped, universal
    newlines) parsed by Hermes' safe loader (``hermes_yaml.safe_load``, published plugin API; PyYAML's where Hermes is
    not importable, the plugin's unit tests) when it is a mapping, else None (also when it does not parse, is no UTF-8,
    Hermes' readers read it two ways, or, with ``nested``, it is nested deeper
    than Hermes' loader, written in C, takes without ending the process on Python 3.11 to 3.13, or holds a scalar whose
    cost grows faster than its size: :func:`_yaml_shape`;
    Hermes' own catalog is read without that look, as Hermes reads it)."""
    try:
        try:
            from hermes_yaml import safe_load
        except ImportError:
            import yaml  # type: ignore

            safe_load = yaml.safe_load
        text = _hermes_text(data)
        if text is None or (nested and _yaml_shape(text) in _NOT_LOADED):
            return None
        loaded = safe_load(text)
    except Exception:
        return None
    return loaded if isinstance(loaded, dict) else None


def _hermes_text(data: bytes, errors: str = "strict") -> Optional[str]:
    """The text Hermes' readers of a YAML file parse (``open(path, encoding="utf-8-sig")``: UTF-8, a byte order mark
    dropped, universal newlines; ``config_backend.read_path``, ``plugins_manifest.parse_manifest_file``), or None for a
    file they read two ways (:data:`_TWO_MARKS`). With ``errors="strict"`` raises ``UnicodeDecodeError`` for bytes that
    are no UTF-8, where those readers fail too."""
    if data.startswith(_TWO_MARKS):
        return None
    return data.decode("utf-8-sig", errors=errors).replace("\r\n", "\n").replace("\r", "\n")


def _made_just_now(name: str) -> bool:
    """Whether a backup named ``<file>.<reason>.<%Y%m%d-%H%M%S>`` (Hermes' local time) was made in the last two
    seconds: a copy in the same second would have got the same name."""
    try:
        made = time.mktime(time.strptime(name.rsplit(".", 1)[-1], "%Y%m%d-%H%M%S"))
    except (ValueError, OverflowError):
        return False
    return 0 <= time.time() - made < 2


def read_config_plain(home: os.PathLike | str, *, distinct: bool = True) -> Optional[dict[str, Any]]:
    """``config.yaml`` of ``home`` as plain data, or None when it is missing, unreadable or no mapping, or holds more
    values than :func:`to_plain` copies, or (with ``distinct``, the member-profile check's reading) two keys of one
    mapping that read as one (used by checks that must treat every such case as 'not configured'). A reader of the
    default profile's own file passes ``distinct=False``: it takes such a file as before; so do the runtime hooks'
    readers of a profile's own Discord row (``tools._named_for_discord``, ``hooks.holds_stream``), whose answer for a
    member profile with such a file does not matter, since its check fails and its turns are refused."""
    return _config_plain(home, distinct)[0]


def config_read_problem(home: os.PathLike | str, *, distinct: bool = True) -> Optional[tuple[str, str]]:
    """Why :func:`read_config_plain` gives None for ``config.yaml`` of ``home``: ``(how, text)`` with ``how`` one of
    ``"missing"``, ``"hermes"`` (Hermes' reader refuses it, or it cannot be looked at) and ``"copy"`` (Hermes reads it,
    the plain copy the check compares cannot hold it: two keys that read as one, too many values, a document that holds
    itself); None where it reads."""
    return _config_plain(home, distinct)[1]


def _config_plain(home: os.PathLike | str, distinct: bool) -> tuple[Optional[dict[str, Any]], Optional[tuple[str, str]]]:
    path = config_path(home)
    try:
        if not path.is_file():
            return None, ("missing", "it is missing")
    except OSError as exc:                # it cannot be looked at: unreadable
        return None, ("hermes", f"it cannot be looked at: {shown(exc)}")
    try:
        data = read_config_raw(home)
    except (ConfigNotWritable, HermesUnavailable, ValueError) as exc:
        return None, ("hermes", shown(exc))
    if not isinstance(data, dict):
        return None, ("hermes", "it holds no mapping")
    try:
        return to_plain(data, distinct=distinct), None
    except ValueError as exc:
        return None, ("copy", shown(exc))


# The most values :func:`to_plain` copies. A YAML alias repeats a part of the document wherever it stands, and Hermes'
# parser keeps one copy of it (393 bytes of aliases made 10 million values, which took the copy 2.6 s and Hermes' own
# load of the file 8.4 s, executed on Hermes main). No real file of the plugin's comes near: 1 million values is about
# 30 000 Discord servers' routes in the default profile's file.
PLAIN_VALUES = 1_000_000


def to_plain(value: Any, limit: int = PLAIN_VALUES, *, distinct: bool = True) -> Any:
    """Plain dict/list/scalar copy of a (ruamel) document. Raises ``ValueError`` where the copy would hold more than
    ``limit`` values (each mapping, list and item counts; a part an alias repeats counts each time) or where the
    document holds itself (a YAML alias inside its own anchor): no file the plugin reads is that, and the copy would
    not end; and, with ``distinct``, where two keys of one mapping have the same text (``1`` and ``"1"``: the copy's
    keys are text, and the check would see one value where Hermes keeps two; a comparison of what the plugin wrote with
    what reads back passes ``distinct=False``). Without recursion, so a deep document cannot end it either."""
    if not isinstance(value, (dict, list, tuple)):
        return value
    out: Any = {} if isinstance(value, dict) else []
    count = 1
    active = {id(value)}                 # the containers above the one being copied
    stack: list[tuple[Any, Any, Iterator[Any]]] = [(value, out, _items(value))]
    while stack:
        source, target, items = stack[-1]
        item = next(items, _END)
        if item is _END:
            active.discard(id(source))
            stack.pop()
            continue
        key, child = item if isinstance(source, dict) else (None, item)
        count += 1
        if count > limit:
            raise ValueError(f"the document holds more than {limit} values (YAML aliases expanded)")
        if isinstance(child, (dict, list, tuple)):
            if id(child) in active:
                raise ValueError("the document holds itself (a YAML alias inside its own anchor)")
            copied: Any = {} if isinstance(child, dict) else []
            active.add(id(child))
            stack.append((child, copied, _items(child)))
        else:
            copied = child
        if key is None and not isinstance(source, dict):
            target.append(copied)
        elif distinct and str(key) in target:
            # Two keys Hermes keeps apart (``1`` and ``"1"``, ``true`` and ``"True"``) are one key of the copy: the
            # check would see one of the two values, Hermes both
            raise ValueError(f"two keys of one mapping read as {shown(key)!r} in the plain copy")
        else:
            target[str(key)] = copied
    return out


_END = object()


def _items(value: Any) -> Iterator[Any]:
    return iter(value.items()) if isinstance(value, dict) else iter(value)


_YAML_CACHE: dict[str, tuple[Any, Any]] = {}


def read_yaml_cached(path: os.PathLike | str, limit: Optional[int] = None, *,
                     distinct: bool = True) -> Optional[dict[str, Any]]:
    """A YAML mapping parsed by Hermes' safe loader (``hermes_yaml.safe_load``) from the text Hermes' readers parse
    (:func:`_hermes_text`), cached by the file's signature (mtime, ctime, size, inode); None when missing, unreadable,
    no regular file, larger than ``limit`` bytes (when given), read two ways by Hermes' readers, no mapping, or more
    values than :func:`to_plain` copies (or, with ``distinct``, two of its keys read as one: a member profile's file;
    the default profile's own readers pass ``distinct=False``). Read without blocking (:func:`read_small`), so a FIFO put
    in its place after the signature was taken cannot stall the caller. For hot paths (hooks)."""
    path = Path(path)
    try:
        st = path.stat()
    except OSError:
        return None
    if limit is not None and st.st_size > limit:
        return None
    signature = (st.st_mtime_ns, st.st_ctime_ns, st.st_size, st.st_ino)
    cached = _YAML_CACHE.get(f"{path}\0{distinct}")
    if cached is not None and cached[0] == signature:
        return cached[1]
    try:
        from hermes_yaml import safe_load
    except ImportError:
        import yaml  # type: ignore

        safe_load = yaml.safe_load
    try:
        # the text Hermes' readers parse (a byte order mark dropped; a file they read two ways is none)
        text = _hermes_text(read_small(path, limit=_WHOLE_FILE if limit is None else limit))
        # Hermes' loader is written in C and ends the process on a document nested too deep (Python 3.11 to 3.13)
        data = None if text is None or _yaml_shape(text) in _NOT_LOADED else safe_load(text)
        value = to_plain(data, distinct=distinct) if isinstance(data, dict) else None
    except Exception:
        value = None
    _YAML_CACHE[f"{path}\0{distinct}"] = (signature, value)
    return value


def plugin_settings(home: os.PathLike | str) -> Optional[dict[str, Any]]:
    """``plugins.entries.ctx_discord_policy.settings`` of ``home``'s config.yaml (``{}`` when unset, None when the
    file cannot be read)."""
    path = config_path(home)
    if not path.is_file():
        return {}
    config = read_yaml_cached(path, distinct=False)
    if config is None:
        return None
    plugins = config.get("plugins") if isinstance(config.get("plugins"), dict) else {}
    entries = plugins.get("entries") if isinstance(plugins.get("entries"), dict) else {}
    entry = entries.get(PLUGIN) if isinstance(entries.get(PLUGIN), dict) else {}
    settings = entry.get("settings") if isinstance(entry.get("settings"), dict) else {}
    return settings


def env_value(home: os.PathLike | str, key: str) -> Optional[str]:
    """``key`` as Hermes sees it for ``home`` (scoped environment, then that home's ``.env``)."""
    try:
        from hermes_cli.config import get_env_value
    except ImportError as exc:
        raise HermesUnavailable(f"hermes_cli.config.get_env_value: {exc}") from exc
    with home_override(home):
        value = get_env_value(key)
    return None if value is None else str(value)


def default_discord_keys() -> frozenset[str]:
    """Keys Hermes documents for the ``discord:`` section (``DEFAULT_CONFIG``): a public capability probe."""
    try:
        from hermes_cli.config import DEFAULT_CONFIG
    except ImportError:
        return frozenset()
    section = DEFAULT_CONFIG.get("discord") if isinstance(DEFAULT_CONFIG, dict) else None
    return frozenset(section) if isinstance(section, dict) else frozenset()


def default_config_paths() -> Optional[list[str]]:
    """The keys of Hermes' ``DEFAULT_CONFIG`` (``hermes_cli.config``, on the published plugin API) as dotted paths:
    every top-level key and, below a mapping, its keys; None when Hermes cannot be asked. Suggestions of the
    settings page for ``member_profile_keys``."""
    try:
        from hermes_cli.config import DEFAULT_CONFIG
    except ImportError:
        return None
    if not isinstance(DEFAULT_CONFIG, dict):
        return None
    out: list[str] = []
    for key, value in DEFAULT_CONFIG.items():
        out.append(str(key))
        if isinstance(value, dict):
            out += [f"{key}.{sub}" for sub in value]
    return out


def hermes_available() -> bool:
    """Whether this process runs with Hermes importable (the gateway, the CLI, the contract suite), as opposed to
    the plugin's own unit tests. A check that cannot ask Hermes fails closed only where Hermes is there to ask."""
    try:
        import hermes_constants  # noqa: F401
    except ImportError:
        return False
    return True


def platform_names() -> frozenset[str]:
    """Every name the running Hermes takes as a platform (as ``Platform(key)`` compares keys: stripped, lower case),
    read anew on each call: ``gateway.config.Platform``'s members, the bundled platform plugins its ``_missing_``
    accepts by directory and by manifest name (:func:`bundled_platforms`), the platforms that left core and the keys
    they were configured under (``hermes_cli.left_core_migration``: ``LEFT_CORE``, ``retired_platform_keys``) and the
    names Hermes' platform registry knows in this process's scope (``registered_names``). Each source is read alone,
    and one that cannot be read adds nothing (the allowlist keeps its own reviewed list and locks ``enabled``,
    ``token``, ``api_key`` and a ``gateway.<name>`` block of a name it does not know). Empty without Hermes."""
    try:
        from gateway.config import Platform
    except ImportError:
        return frozenset()
    names: set[str] = set()
    try:
        names |= {str(m.value) for m in Platform.__members__.values()}
    except Exception:
        pass
    dirs, aliases = bundled_platforms()
    names |= set(dirs) | set(aliases)
    names |= _left_core_platform_names()
    try:
        from gateway.platform_registry import platform_registry
        names |= {str(n) for n in platform_registry.registered_names()}
    except Exception:
        pass
    return frozenset(n.strip().lower() for n in names if isinstance(n, str) and n.strip())


def bundled_plugins_dir() -> Optional[Path]:
    """Hermes' bundled ``plugins/`` folder as Hermes finds it (``hermes_cli/plugin_identity.py:bundled_plugins_dir``,
    ``hermes_cli/plugins.py:get_bundled_plugins_dir`` on 0.23.2): ``HERMES_BUNDLED_PLUGINS`` (Nix wrapper, packaged
    installs), else ``plugins`` beside its code. None without Hermes."""
    override = os.environ.get("HERMES_BUNDLED_PLUGINS", "")
    if override:
        return Path(override)
    root = project_root()
    return root / "plugins" if root is not None else None


MANIFESTS = ("plugin.yaml", "plugin.yml")      # a plugin's manifest, in the order Hermes looks for it


def plugin_manifest(folder: os.PathLike | str, *, regular: bool = False) -> Optional[Path]:
    """The manifest Hermes reads for the plugin in ``folder``: ``plugin.yaml``, else ``plugin.yml``. Without
    ``regular`` the first that exists, as Hermes finds a plugin and its platform name
    (``hermes_cli/plugins_discovery.py``, ``gateway/config.py:Platform._scan_bundled_plugin_platforms`` and
    ``_bundled_platform_manifest_name``); with ``regular`` the first that is a regular file, as Hermes reads the
    ``.env`` names a platform plugin declares (``hermes_cli/config.py:_platform_manifest_paths``). The same on 0.23.2,
    1.0.4 to 1.0.6 and main. None without one. The one selection for every reader of a manifest here."""
    for name in MANIFESTS:
        path = Path(folder) / name
        try:
            if path.is_file() if regular else path.exists():
                return path
        except OSError:
            continue
    return None


def bundled_platforms() -> tuple[frozenset[str], dict[str, str]]:
    """``(directories, manifest name -> directory)`` of the platform plugins Hermes ships, as
    ``gateway.config.Platform._missing_`` takes them (``_scan_bundled_plugin_platforms``): each folder of the bundled
    ``plugins/platforms`` (:func:`bundled_plugins_dir`) with an ``__init__.py`` and a manifest (:func:`plugin_manifest`),
    by its name, and by the ``name:`` of its manifest where that differs (``irc-platform`` names ``irc``); lower case.
    Empty without Hermes."""
    plugins = bundled_plugins_dir()
    dirs: set[str] = set()
    aliases: dict[str, str] = {}
    if plugins is None:
        return frozenset(), {}
    try:
        folders = sorted(p for p in (plugins / "platforms").iterdir()
                         if p.is_dir() and (p / "__init__.py").exists() and plugin_manifest(p) is not None)
    except OSError:
        return frozenset(), {}
    dirs = {p.name.lower() for p in folders}
    for folder in folders:
        manifest = plugin_manifest(folder)
        data = (read_yaml_cached(manifest, limit=SMALL_FILE_LIMIT) if manifest is not None else None) or {}
        name = str(data.get("name") or "").strip().lower()
        if name and name not in dirs:
            aliases.setdefault(name, folder.name.lower())
    return frozenset(dirs), aliases


def _left_core_platform_names() -> set[str]:
    """The platforms of Hermes' left-core rows and the keys they were configured under while bundled."""
    names: set[str] = set()
    try:
        from hermes_cli.left_core_migration import LEFT_CORE
        names |= {str(f.platform) for f in LEFT_CORE if getattr(f, "platform", "")}
    except Exception:
        pass
    try:
        from hermes_cli.left_core_migration import retired_platform_keys
        for key, value in retired_platform_keys().items():
            names |= {str(key), str(value)}
    except Exception:
        pass
    return names


def platform_env_names() -> frozenset[str]:
    """The ``.env`` names Hermes takes as a platform adapter's setting or credential, whatever category its own list
    files them under (``hermes_cli.config.OPTIONAL_ENV_VARS`` files ``RAFT_PROFILE`` under ``setting``, and the names of
    platforms that left core under none): what each bundled platform plugin's manifest declares (``requires_env``,
    ``optional_env``), the platform registry's ``required_env_names`` (this process's scope), the env of Hermes'
    left-core rows that ship a platform (``enable_env``, ``secret_env``, ``private_env``) and what a default catalog
    platform plugin requires (the gateway installs one whose names are all set: ``hermes_cli/catalog_platforms.py``).
    Read anew on each call; empty without Hermes."""
    root, plugins = project_root(), bundled_plugins_dir()
    if root is None or plugins is None:
        return frozenset()
    names: set[str] = set()
    try:
        folders = sorted(p for p in (plugins / "platforms").iterdir()
                         if p.is_dir() and not (p.name.startswith("__") and p.name.endswith("__")))
    except OSError:
        folders = []
    for folder in folders:
        manifest = plugin_manifest(folder, regular=True)
        data = (read_yaml_cached(manifest, limit=SMALL_FILE_LIMIT) if manifest is not None else None) or {}
        for key in ("requires_env", "optional_env"):
            for item in data.get(key) if isinstance(data.get(key), list) else ():
                value = item.get("name") if isinstance(item, dict) else item
                if isinstance(value, str) and value.strip():
                    names.add(value.strip())
    try:
        from gateway.platform_registry import platform_registry
        names |= {str(n) for n in platform_registry.required_env_names() if isinstance(n, str)}
    except Exception:
        pass
    try:
        from hermes_cli.left_core_migration import LEFT_CORE
        for row in LEFT_CORE:
            if getattr(row, "platform", ""):
                for key in ("enable_env", "secret_env", "private_env"):
                    names |= {str(n) for n in (getattr(row, key, None) or ()) if isinstance(n, str)}
    except Exception:
        pass
    return frozenset(names | _catalog_platform_default_env(root / "plugin-catalog"))


# entry file -> (its signature, (its ``default:`` and tier as written, the .env names it contributes, or None for an
# entry that is no platform)); one per file of Hermes' shipped catalog
_CATALOG_ENV: dict[str, tuple[tuple[int, int, int, int], Optional[tuple[Any, Any, frozenset[str]]]]] = {}
# A catalog file whose parsed category can be ``platform``: it holds those eight characters followed by anything but
# ``s``, or a backslash. A YAML scalar is ``platform`` only where its characters are written as they are (a plain or
# quoted scalar, a block scalar, an anchor an alias repeats), which puts them in the file followed by a character that
# is not part of the scalar (a following ``s`` would be: ``platforms`` is another value), or where an escape of a
# double-quoted scalar writes one of them (``\x66``, ``\u0070``, a line break escaped away), which takes a backslash.
# Line folding without an escape puts a space or a line break between two parts. Hermes reads the file as UTF-8, so the
# characters are those bytes. This is no reading of the entry: it only spares parsing the files that cannot be one
# (about 500 of the 3171 files of Hermes 1.0.5 and main pass it).
_PLATFORM_CANDIDATE = re.compile(rb"platform(?!s)")
# Hermes reads a catalog file whole, whatever its size (``plugin_catalog._read_yaml``); so does the plugin.
_WHOLE_FILE = sys.maxsize


def _catalog_platform_default_env(folder: Path) -> frozenset[str]:
    """``capabilities.requires_env`` of every entry of Hermes' shipped plugin catalog that is a platform default
    (category ``platform``, :func:`catalog_default_here`), read from the entry as Hermes parses it
    (:func:`_catalog_entry_env`). The catalog holds thousands of files: each is read again only when its signature
    changes (modification and change time, size, inode, as :func:`read_yaml_cached` keys it). A file rewritten in place
    changes its change time (an operator's write, not only a replacement by rename, which changes the inode and the
    folder), so the next call sees it, as Hermes' own reader of its catalog does (``hermes_cli/plugin_catalog.py:
    _read_yaml``, keyed by each file's signature); the cost is one ``stat`` per file and call (about 9 ms for 3171 files
    on Hermes 1.0.5). The files are the ones Hermes reads (``*.yaml`` of the folder, ``load_catalog``)."""
    try:
        with os.scandir(folder) as found:
            entries = sorted(entry.path for entry in found if entry.name.endswith(".yaml"))
    except OSError:
        return frozenset()
    names: set[str] = set()
    for path in entries:
        try:
            st = os.stat(path)
        except OSError:
            _CATALOG_ENV.pop(path, None)
            continue
        signature = (st.st_mtime_ns, st.st_ctime_ns, st.st_size, st.st_ino)
        cached = _CATALOG_ENV.get(path)
        if cached is None or cached[0] != signature:
            cached = (signature, _catalog_entry_env(Path(path)))
            _CATALOG_ENV[path] = cached
        if cached[1] is None:
            continue
        default, tier, found = cached[1]
        if catalog_default_here(default, tier):
            names |= found
    return frozenset(names)


def _catalog_entry_env(entry: Path) -> Optional[tuple[Any, Any, frozenset[str]]]:
    """``(default, tier, .env names)`` of one catalog entry for :func:`_catalog_platform_default_env`, None for one that
    is no platform. Read as Hermes reads the entry: the whole file as UTF-8 (a byte order mark dropped) parsed by
    Hermes' YAML loader (``plugin_catalog._read_yaml``; :func:`yaml_mapping`), whatever spelling the YAML uses (a quoted
    key, a flow mapping, an anchor, an escape), and its fields taken from the parsed mapping as ``entry_from_mapping``
    takes them: the category ``str(category or "desktop")``, compared exactly, ``default`` and ``tier`` as written
    (:func:`catalog_default_here` judges them), ``capabilities.requires_env`` as ``_str_list`` reads it (every text or
    number, as text; each also stripped, which can only add a name). Only a file that cannot hold the category
    ``platform`` is left unparsed (:data:`_PLATFORM_CANDIDATE`). Opened without blocking, so a FIFO in the folder cannot
    stall the caller (it contributes nothing)."""
    try:
        raw = read_small(entry, limit=_WHOLE_FILE)
    except (OSError, ValueError):
        return None
    if not _PLATFORM_CANDIDATE.search(raw) and b"\\" not in raw:
        return None
    data = yaml_mapping(raw, nested=False)
    if data is None or str(data.get("category") or "desktop") != "platform":
        return None
    capabilities = data.get("capabilities") if isinstance(data.get("capabilities"), dict) else {}
    required = capabilities.get("requires_env")
    names = [str(n) for n in required if isinstance(n, (str, int, float))] if isinstance(required, list) else []
    return data.get("default"), data.get("tier"), frozenset(n for name in names for n in (name, name.strip()) if n)


# The tiers whose entries Hermes installs as defaults, and its catalog categories (``hermes_cli/plugin_catalog.py:
# DEFAULT_TIERS``, ``CATALOG_CATEGORIES``, 0.23.2 to main).
CATALOG_DEFAULT_TIERS = frozenset({"official", "verified"})
CATALOG_CATEGORIES = frozenset({"desktop", "memory", "platform", "web", "tools", "voice", "automation", "models",
                                "general"})
# One clause of a ``default:`` version spec, as Hermes writes it (``plugin_catalog._DEFAULT_SPEC_CLAUSE_RE``, 1.0.4 to
# main).
_DEFAULT_SPEC_CLAUSE = re.compile(r"^\s*(>=|<=|==|!=|>|<)\s*\d+(\.\d+)*\s*$")


def catalog_default_here(default: Any, tier: Any) -> bool:
    """Whether the check counts a catalog entry with ``default`` and ``tier`` (as the parsed file holds them) as a
    default of the running Hermes: ``default`` is one Hermes reads as a default on some release
    (:func:`catalog_default_written`: the boolean ``true``, or a version spec) and the tier one Hermes installs defaults
    of. ``1``, ``"true"`` or ``"yes please"`` Hermes never reads as a default (``plugin_catalog._default_here``, 1.0.4
    to main; 0.23.2 takes only ``true``), and an entry of another tier it never installs. A version spec counts
    whatever the running version is: Hermes judges the spec of the catalog it reads, which is its live catalog or the
    cached copy of it where it has one (``plugin_catalog.load_catalog_live``, ``catalog_platforms._catalog_entries``),
    not this file, and a later spec there can make the entry a default of this release. Closed, not judged. Mirrored
    from Hermes' code: ``_default_here`` is a private name the plugin does not read."""
    return str(tier or "community") in CATALOG_DEFAULT_TIERS and catalog_default_written(default)


def catalog_default_written(default: Any) -> bool:
    """Whether a catalog entry's ``default`` (as the parsed file holds it) is one Hermes reads as a default on some
    release: the boolean ``true``, or a version spec in ``_default_here``'s form (every comma-separated clause
    ``<operator><version>``). ``1``, ``"true"``, ``"yes"`` or ``">= one"`` are none on any release."""
    return default is True or (isinstance(default, str) and bool(default.strip())
                               and all(_DEFAULT_SPEC_CLAUSE.match(clause) for clause in default.split(",")))


class LeftCoreUnknown(RuntimeError):
    """Hermes has a left-core migration and :func:`left_core_installs` cannot say what it would install into a home:
    ``api`` where this plugin version does not fit that Hermes (a name it imports is missing, the predicate's
    signature differs, a row lacks its fields, or the module does not import), else Hermes' own predicate failed
    reading the home. ``cause`` is the exception (for the log; the finding names its type only)."""

    def __init__(self, api: bool, cause: BaseException) -> None:
        super().__init__(f"{type(cause).__name__}: {cause}")
        self.api = api
        self.cause = cause


# The files of a home Hermes' left-core reading opens (``feature_in_use`` of every row, the installer's
# ``_read_config`` and ``_predates_split``; 0.23.2, 1.0.4 to main): config.yaml (``config_backend.read_config_doc``,
# ``gateway.config_loader.read_yaml_layers``), gateway.json (``config_loader.load_legacy_gateway_json``), .env
# (``env_loader.resolve_home_dotenv``, ``agent.secret_scope.load_env_file``), auth.json (``utils.read_json_or_empty``),
# cron/jobs.json (the model routes of cron jobs), and in :data:`LEFT_CORE_FOLDERS` the saved Weixin logins
# (``weixin/accounts/<account>.json``). A contract test records every file the reading opens and fails on one not
# named here.
LEFT_CORE_FILES = ("config.yaml", "gateway.json", ".env", "auth.json", "cron/jobs.json")
LEFT_CORE_FOLDERS = ("weixin/accounts",)

# How far the check looks into a member profile's home before it asks Hermes anything (:func:`home_unreadable`).
# Hermes walks, opens and parses what is there without a bound of its own (its skill finder walks ``skills/`` with links
# followed: on 0.23.2 without a guard against a loop of links, from 1.0.4 on without one against links that fan out; it
# reads each file whole; it expands YAML aliases when it loads ``config.yaml`` and when it reads a skill's frontmatter;
# its YAML loader is written in C and, on Python 3.11 to 3.13, ends the whole process on a document nested about 50 000
# deep), and the check waits for it, and with it an apply, which holds the configuration lock, and every member's
# message to that profile. Each bound is far above a real profile: the profiles of a gateway in use held 399 to 909
# entries under ``skills/``, at most 8 folders deep, ``SKILL.md`` and ``DESCRIPTION.md`` files of up to 1.3 MB together
# and up to 104 KB each with frontmatter of up to 861 bytes, ``config.yaml`` files of up to 579 values and an
# ``auth.json`` of 18 KB; Hermes' own bundled and optional skills are about 1 600 entries, 7 deep (measured 2026-12-18).
HOME_ENTRIES = 10_000      # entries of skills/ (walked, links followed), plugins/, weixin/accounts/, the top of the
                           # home, its YAML folders, backups/config/, cache/ and bot-desktop/ together
HOME_DEPTH = 32            # folders below skills/
HOME_READ_BYTES = 32 << 20     # bytes of the files Hermes reads whole, together
HOME_YAML_BYTES = 512 << 10    # YAML the look parses, together: config.yaml and its good copies, the manifests under
                               # plugins/, frontmatter, the YAML Hermes reads in a turn. 4 MiB until 4.2.5; the look
                               # parses it with both parsers before every member's message (cached 10 s), about 4 s a
                               # MiB of comments on a loaded host (the independent review of 4.2.6), and the homes of
                               # a gateway in use held 43 to 139 KB (2026-12-19)
HOME_LOOK_VALUES = 25_000      # values of all YAML the look parses, together, every document counted (the review of
                               # 4.2.6: good copies of many documents each took the check 106 s); those homes held
                               # 2 700 to 7 900
HOME_CONFIG_VALUES = 1_000     # values of a member profile's config.yaml: Hermes loads it several times in a routed
                               # turn and deep-copies it at every load_config() (the independent review of 4.2.6, and
                               # measured on main: 2 000 values more in model.extra_body took a turn 8 s more, 5 000
                               # 13 s, and the check 2.6 and 4.5 s); the member profiles of a gateway in use held 163 to
                               # 457 (2026-12-19)
HOME_TURN_BYTES = 128 << 10    # YAML Hermes loads in every routed turn, together (config.yaml and the YAML at the top
                               # of the home and in its YAML folders): Hermes' loader reads a file that fails twice (C,
                               # then pure; the review of 4.2.6: 4 MiB of comments cost a turn's reader 3 to 4.5 s);
                               # those homes held at most 12 KB
HOME_YAML_DEPTH = 100          # nesting of the collections of one YAML document
HOME_VALUES = 100_000      # values of one YAML document with its aliases expanded (:func:`to_plain` counts the same way)
# Values of the YAML Hermes loads in every routed turn of a member, together (``config.yaml`` and the files of
# :func:`_home_yaml` but the copies of config.yaml): Hermes' loader takes about 16 us a value with its C parser and 44 us
# with its pure one, at any size (#738 point 2, measured on main: 87 000 values of a flow list in 256 KiB took 1.4 s
# and 3.8 s), and one document within HOME_VALUES cost a turn 1.6 to 4.4 s, several in ``status_phrases/`` many times
# that. The homes of a gateway in use held at most 613 such values (579 in one config.yaml, 34 in status phrases and
# skins; 2026-12-19); 20 000 cost Hermes' loader at most 0.3 s (C) and 0.9 s (pure) a turn.
HOME_TURN_VALUES = 20_000
# The files Hermes reads under skills/ while the check runs (its skill finder; DESCRIPTION.md when it builds a prompt):
# the others there (references, scripts, assets) it does not open, so their size is no bound.
SKILL_INDEX_FILES = ("SKILL.md", "DESCRIPTION.md")

# What :func:`home_unreadable` says beside the kind of a file that is no regular file.
UNLISTED = "a folder the check cannot list"     # a folder of LEFT_CORE_FOLDERS
TOO_MANY = "too many entries"                   # more than HOME_ENTRIES
SWEPT_MANY = "too many entries to sweep"        # the folders swept only by kind, more than SWEPT_ENTRIES together
TOO_DEEP = "too deep"                           # a folder more than HOME_DEPTH below skills/
LOOP = "a loop of links"                        # a link under skills/ to a folder it is in
TOO_LARGE = "too large"                         # a file Hermes reads whole, larger than SMALL_FILE_LIMIT
TOO_MUCH = "too much to read"                   # beyond HOME_READ_BYTES, HOME_YAML_BYTES or HOME_TURN_BYTES, together
LOOK_VALUES = "too many values to look at"     # the YAML the look parses holds more than HOME_LOOK_VALUES together
TOO_NESTED = "nested too deep"                  # a YAML document nested deeper than HOME_YAML_DEPTH
TOO_MANY_VALUES = "too many values"             # a YAML document, more than HOME_VALUES values with its aliases expanded
VIRTUAL = "a link into /proc, /sys or /dev"     # a file Hermes reads whole that a link takes there
TWO_WAYS = "read two ways"                      # a YAML file that starts with more than one byte order mark
TOO_COSTLY = "a number that costs more than its size"   # a YAML scalar beyond HOME_YAML_PARTS (:func:`_costly`)
COLLIDES = "keys of one hash"                   # more than HOME_KEY_COLLISIONS keys of one hash in a YAML document
EXPANDS = "text that grows too long"            # beyond HOME_TEXT with its aliases written out, or HOME_KEY_PATH
GROWS = "values that grow with their ${...} references"   # a .env beyond HOME_ENV_TEXT filled in, a config.yaml
                                                # with more references than HOME_CONFIG_REFS
TURN_VALUES = "too many values for one turn"    # the YAML Hermes loads in every routed turn, beyond HOME_TURN_VALUES
ENV_NAMES = "too many names"                    # .env and .op.env together, more than HOME_ENV_NAMES lines with a value
WIDE = "a format text that grows too far"       # a locale text beyond HOME_FORMAT_WIDTH, _FIELDS or _TEXT
CONFIG_VALUES = "too many values for config.yaml"   # a member profile's config.yaml, beyond HOME_CONFIG_VALUES


class HomeTooLarge(RuntimeError):
    """The look at a member profile's home (:func:`home_paths`) went beyond :data:`HOME_ENTRIES` or
    :data:`HOME_DEPTH`, or found a loop of links: ``path`` and ``what`` (:data:`TOO_MANY`, :data:`TOO_DEEP`,
    :data:`LOOP`)."""

    def __init__(self, path: Path, what: str) -> None:
        super().__init__(f"{shown(path)}: {what}")
        self.path = path
        self.what = what


class _Budget:
    """The entries a look at one home may still list (:data:`HOME_ENTRIES`, or ``left``), and the finding past them."""

    def __init__(self, left: Optional[int] = None, what: str = TOO_MANY) -> None:
        self.left = HOME_ENTRIES if left is None else left
        self.what = what

    def take(self, top: Path) -> None:
        self.left -= 1
        if self.left < 0:
            raise HomeTooLarge(top, self.what)


class _Sweep:
    """What a look's listings leave for the sweep by kind (:func:`_swept`): each entry that is neither a folder nor a
    regular file by what the listing tells (a link, a FIFO, a device, a socket, or a kind the file system does not
    tell), and each folder that holds regular files (whose own path the sweep resolves once). A regular file or a
    folder costs the sweep nothing more than its listing (the second review of 4.2.6: a stat and a resolved path of
    each came to 42 us an entry, 4.2 s a check with 99 900 request dumps)."""

    def __init__(self) -> None:
        self.odd: list[Path] = []
        self.folders: set[Path] = set()


def _listing(folder: Path, budget: _Budget, top: Path, sweep: Optional[_Sweep] = None) -> list[tuple[str, bool]]:
    """``(name, whether it is a folder, links followed)`` of each entry of ``folder``, each one taken from ``budget``
    (``top``: the folder the finding names); what was listed until a listing fails, [] where it cannot be listed (not
    there, no folder, not allowed), as Hermes' own walk passes such a folder over. An entry that cannot be looked at
    counts as no folder (a file whose look fails later). ``sweep``: where the entries are left for the sweep."""
    found: list[tuple[str, bool]] = []
    try:
        with os.scandir(folder) as entries:
            for entry in entries:
                budget.take(top)
                try:
                    own_dir = entry.is_dir(follow_symlinks=False)
                    own_file = not own_dir and entry.is_file(follow_symlinks=False)
                    is_dir = own_dir or (not own_file and entry.is_dir())
                except OSError:
                    own_dir = own_file = is_dir = False
                if sweep is not None and not own_dir:
                    if own_file:
                        sweep.folders.add(folder)
                    else:
                        sweep.odd.append(folder / entry.name)
                found.append((entry.name, is_dir))
    except OSError:
        pass
    return found


def left_core_paths(home: Path, budget: Optional[_Budget] = None) -> list[Path]:
    """The files of ``home`` Hermes' left-core reading may open (:data:`LEFT_CORE_FILES`, and each ``*.json`` of
    :data:`LEFT_CORE_FOLDERS` whose name Hermes takes as an account: not starting with a dot), whether they exist or
    not. A folder of :data:`LEFT_CORE_FOLDERS` that is there and cannot be listed is given itself
    (:func:`left_core_unreadable` names it): Hermes opens an account's file in it by its name, which a process that may
    search the folder but not list it can do, so what is there cannot be looked at. Each entry listed is taken from
    ``budget`` (a new one of :data:`HOME_ENTRIES` without): raises :class:`HomeTooLarge` beyond it."""
    home = Path(home)
    budget = budget if budget is not None else _Budget()
    paths = [home / name for name in LEFT_CORE_FILES]
    paths += [home / name for name in LEFT_CORE_FOLDERS if _unlisted(home / name)]
    for name in LEFT_CORE_FOLDERS:
        folder = home / name
        paths += sorted(folder / entry for entry, _is_dir in _listing(folder, budget, folder)
                        if entry.endswith(".json") and not entry.startswith("."))
    return paths


def _unlisted(folder: Path) -> bool:
    """Whether ``folder`` is there, a folder, and cannot be listed by this process."""
    try:
        if not stat.S_ISDIR(os.stat(folder).st_mode):
            return False
        with os.scandir(folder):
            return False
    except OSError:
        return os.path.isdir(folder)


# Files of a member profile's home the rest of the member-profile check has Hermes open, beside those of
# :data:`LEFT_CORE_FILES` (``.env`` and ``auth.json`` again: Hermes' toolset resolver looks for xAI credentials there,
# ``_composite_toolsets``): ``auth.lock`` (a lock Hermes opens beside ``auth.json``, never reads); and in
# :func:`home_paths` the manifests under ``plugins/`` and every file under ``skills/`` (Hermes' skill finder walks that
# tree, links followed, and reads each ``SKILL.md``). A contract test records every file the whole check opens with a
# blocking open and fails on one not named here.
HOME_FILES = ("auth.lock",)
# Files of a member profile's home Hermes reads whole outside the check's own questions, before or in a member's turn:
# ``SOUL.md`` (``hermes_cli/config.py:_ensure_default_soul_md`` on the first load of the home's configuration in a
# process, the member-profile check's own included, without a time limit; ``agent/prompt_builder.py:load_soul_md`` in
# every routed Discord turn, which scans the whole text before it cuts it). The fremd review's third round of 4.2.5
# (executed on main, 1.0.6 and 0.23.2): 64 MiB there took a turn's prompt 52 to 84 s, a link to ``/dev/zero`` ended
# the process out of memory, a FIFO held the check; the look did not list the file. ``.op.env``: a second dotenv layer
# Hermes reads beside ``.env`` (``hermes_cli/env_loader.py``: it fills what ``.env`` leaves unset, in a process that
# runs in the profile and in the profile's secret-source hydration), found by the contract test that records what
# Hermes reads to prepare a member's turn; its names are checked like those of ``.env``.
HOME_READ_FILES = ("SOUL.md", ".op.env")
# The skill files Hermes' skill finder opens by name at the root of ``skills/`` (it asks whether the root is a skill
# itself), also where ``skills/`` cannot be listed and the walk of :func:`home_paths` finds nothing there (the contract
# test of the dispatch, executed on main).
SKILL_ROOT_FILES = tuple(f"skills/{name}" for name in ("SKILL.md", "DESCRIPTION.md"))

# Hermes' own state in a profile's home that it reads whole while it prepares or runs a member's routed turn (#738,
# point 1): ``.managed`` (``hermes_constants.get_managed_system``: read whole once it exists), the models.dev registry
# and its ETag (``agent/models_dev.py:_load_disk_cache``: ``exists()``, then ``json.load``; kept process-wide once
# loaded), the plugins' install record, and the desktop launcher's state under ``bot-desktop/``. Hermes opens each
# without looking at what it is: a FIFO at ``models_dev_cache.json``, ``cache/prompt_cache_routes.json``,
# ``cache/local_endpoint_probes.json``, ``cache/image_token_costs.json`` or ``bot-desktop/lease.json`` held the turn
# while the check passed (the review of 4.2.5, executed on main, 1.0.6 and 0.23.2). The contract test
# ``tests/contract/test_turn_reads.py`` records every file of a member home Hermes opens for reading while it prepares
# and runs such a turn, with a candidate at every place Hermes asks about first (so a read behind ``exists()`` shows
# without the file), and fails on one the look does not bound. Each is bounded as ``SOUL.md`` is (kind, size, a link
# into /proc, /sys or /dev; never parsed), to :data:`SMALL_FILE_LIMIT` unless :data:`STATE_LIMITS` names it.
#
# The gateway reads more of the home while it dispatches a member's message, before and around the turn, several of
# them on its event loop, which every server and profile of a multiplexing gateway shares (the class review of 4.2.6,
# executed on main, 1.0.6 and 0.23.2: a FIFO at either of the first two below passed the check and stopped the event
# loop): the registry of active sessions at every message that starts a turn (``hermes_cli/active_sessions.py``:
# ``runtime/active_sessions.json`` under ``runtime/active_sessions.lock``, see :data:`LOCKED_FILES`), the index of the
# bot's sent messages at a member's reply to one of them (``gateway/rich_sent_store.py``:
# ``state/rich_sent_index.json``), the salt of the hashed ids in the gateway's log (``gateway/platforms/helpers.py``:
# ``log_hash_salt``, read whole once a process), the pause sentinel and its reason (``agent/estop.py``: ``ESTOP``,
# read whole once it exists), the session database's column cache (``cache/schema_columns.json``, under the rule for
# ``cache/`` below), the notices of plugins that left Hermes' core (``hermes_cli/left_core_migration/notices.py``:
# ``cache/left-core-notices.jsonl``, read whole before an append and when a turn claims them), the legacy session
# index (``sessions/sessions.json``), and, where the model is Nous' (``agent/nous_rate_guard.py``), its rate-limit
# state. The contract test ``tests/contract/test_dispatch_reads.py`` records every file the gateway opens, writes by
# its name or locks in such a dispatch, on Hermes' own dispatch path, and fails on one the look does not bound.
DISPATCH_FILES = ("runtime/active_sessions.json", "state/rich_sent_index.json", "log_hash_salt", "ESTOP",
                  "cache/left-core-notices.jsonl", "rate_limits/nous.json", "rate_limits/nous-anonymous.json",
                  "sessions/sessions.json")
# What the commands an operator may let members run (``discord.group_user_allowed_commands``,
# ``discord.user_allowed_commands``; Hermes lets them run ``/help`` and ``/whoami`` alone) read whole of the member
# profile's home, besides what a message reads (the second review of 4.2.6, NB3: each command dispatched on main, 1.0.6
# and 0.23.2): on the gateway's event loop, ``/suggestions`` its suggestions (``cron/suggestions.py``), ``/memory`` the
# memory files (``tools/memory_tool_store.py``), and on 0.23.2 ``/egress`` the egress proxy's pid and mappings
# (``agent/proxy_sources/iron_proxy.py``); in a thread, ``/status`` that pid and ``/debug`` its record of pastes
# (``hermes_cli/debug.py``). A FIFO at the first two passed the check and stopped the event loop. ``/memory`` and
# ``/skills`` read every record of ``pending/memory/`` and ``pending/skills/`` whole too (STATE_WHOLE_FOLDERS).
# ``tests/contract/test_command_reads.py`` dispatches every command the operator can allow and fails on a file the look
# does not bound.
COMMAND_FILES = ("cron/suggestions.json", "memories/MEMORY.md", "memories/USER.md", "proxy/iron-proxy.pid",
                 "proxy/mappings.json", "pastes/pending.json")
STATE_FILES = (".managed", "models_dev_cache.json", "models_dev_cache.etag", "plugins/.install-metadata.json",
               "bot-desktop/launcher.pid", "bot-desktop/lease.json", "bot-desktop/sandbox.json",
               "cache/prompt_cache_routes.json", "cache/local_endpoint_probes.json", "cache/image_token_costs.json",
               "cache/tool_discovery_cache.json") + DISPATCH_FILES + COMMAND_FILES
# State Hermes keeps larger than SMALL_FILE_LIMIT, with its bound (bytes). The models.dev registry: 3.2 to 7.1 MB in the
# homes of a gateway in use on 2026-12-19 (4.3 MB in August, growing): 16 MiB. The live plugin catalog
# (``hermes_cli/plugin_catalog.py``: ``_stale_live_cache`` reads it whole): 6.5 MB there; Hermes refuses a download of
# it larger than 16 MiB (``_MAX_LIVE_BYTES``, 0.23.2 to main), so a larger file is none Hermes wrote.
STATE_LIMITS = {"models_dev_cache.json": 16 << 20, "cache/plugin-catalog.json": 16 << 20}
# State Hermes keeps under names that change with the release and the provider (``utils/files.py:read_json_or_empty``:
# prompt-cache routes, endpoint probes, image token costs; on 0.23.2 the tool discovery cache and a failed left-core
# install's marker ``cache/left-core-<plugin>.failed``; with other providers their model metadata, reasoning caps):
# every ``*.json`` at the top of the home (where Hermes also keeps its databases and logs, which it does not read whole)
# and every regular file directly in ``cache/`` is bounded as the named files are. The largest such file in the homes
# of a gateway in use was 359 KB (2026-12-19), those of STATE_LIMITS aside; the other files of their ``cache/`` held 4 KB
# at most.
STATE_JSON_FOLDERS = ("",)
# (and every file of ``pending_messages/``, the messages Hermes keeps when its session database fails and reads back
# whole when it drains them, ``gateway/shutdown_flush.py``: the class review of 4.2.6, read; a writer of the home can
# bring that failure about)
STATE_WHOLE_FOLDERS = ("cache", "pending_messages", "pending/memory", "pending/skills")
# Logs Hermes appends to there and does not read whole in a turn (``cache/left-core-notices.jsonl``): their kind is
# bounded, not their size; the contract test fails where a later Hermes reads one whole.
APPENDED = (".jsonl", ".log")
# Files Hermes opens in a member's turn and reads in pages (SQLite), not whole: their kind is bounded, not their size
# (the session database of the profile, ``state.db``, whose header and whose WAL's header the gateway also reads before
# it opens it, ``persistence/sqlite/_holder.py``).
STATE_PAGED = ("telemetry/shared_metrics/metrics.sqlite3", "state.db", "state.db-wal", "state.db-shm")
# Folders where Hermes keeps its own state and opens files by names no list here can hold for every release (for
# reading, and for writing, which a FIFO holds as well: the logs of a member's turn, ``logs/agent.log`` and
# ``logs/errors.log``, and ``cache/scratch/.last_prune``, recorded on main by the contract test; the shared metrics
# database's journal and WAL beside it, which SQLite opens by itself): every entry of one of them, and of the top of the
# home, that is a FIFO or a device, or a link into /proc, /sys or /dev, is a finding (:func:`_swept`). A socket is not
# (opening one fails at once: the desktop's ``rfb.sock``, ``gateway.sock``), nor a folder, nor a regular file. The rule
# is the folder, not the name: every folder in which the gateway opens, writes by its name or locks a file while it
# dispatches a member's message is one of these (``runtime/``, ``state/``: the class review of 4.2.6), or the file is
# one the look names by itself (``cron/jobs.json``, the manifests; ``backups/config/``, where the gateway writes its
# next good copy of config.yaml by a name of the clock, is swept too); ``tests/contract/test_dispatch_reads.py`` records
# the dispatch on Hermes' own path and fails on a folder that is neither. Besides those, the folders Hermes writes
# in a member's turn only after its session database failed (``sessions/``: a transcript's rescue copy, the legacy
# index; ``pending_messages/``), and those of the Nous provider's rate guard (``rate_limits/``): a failure of the
# database a writer of the home can bring about, and a provider an operator can choose. And the folders the commands an
# operator may let members run open files in (COMMAND_FILES: ``cron/``, ``memories/``, ``pending/memory/``,
# ``pending/skills/``, ``pastes/``, ``proxy/``; ``tests/contract/test_command_reads.py``).
STATE_FOLDERS = ("cache", "bot-desktop", "telemetry/shared_metrics", "logs", "cache/scratch", "runtime", "state",
                 "backups/config", "sessions", "pending_messages", "rate_limits",
                 "cron", "memories", "pending/memory", "pending/skills", "pastes", "proxy")
# Files on which the gateway takes a lock without a time limit in a member's dispatch, on its event loop
# (``hermes_cli/active_sessions.py:_FileLock``: ``fcntl.flock(LOCK_EX)``, at every message that starts a turn): a lock
# another process holds there stops the event loop until it is let go (the class review of 4.2.6, executed on main,
# 1.0.6 and 0.23.2). A regular file is all the kind there can tell, so the look asks the lock itself, without waiting
# (:func:`_held`). The contract test records every blocking lock of the dispatch and fails on one not named here.
LOCKED_FILES = ("runtime/active_sessions.lock",)
# Entries of the folders the look lists only to sweep them by kind (STATE_FOLDERS but STATE_WHOLE_FOLDERS), together:
# Hermes keeps state there that grows with a busy profile, so they do not take from HOME_ENTRIES: ``sessions/`` holds a
# request dump of every failed model call (``agent/agent_runtime_helpers.py``, ``agent/turn_recovery.py``), which
# Hermes removes only with its session and only with ``sessions.auto_prune`` (off by default), and a transcript per
# session where the session database cannot be opened; ``logs/`` and ``backups/config/`` Hermes rotates. A profile in
# long use is no finding (the second review of 4.2.6: past 100 000 the look failed one): each dump holds a whole
# request, some 7 KB at the least in the contract world's member profile, so a million entries are gigabytes of dumps.
# The sweep costs what the listing costs (:class:`_Sweep`); in the gateway's process under CPU load each entry listed
# waits for the interpreter lock besides (one thread of CPU work beside it: 10 000 entries listed in 6.3 s, measured).
SWEPT_ENTRIES = 1_000_000
# The swept folders whose entries grow with the use of the profile (``sessions/``, above): swept at the check, not
# listed in the runtime hook's signature at every member's message (``hooks.check_inputs``), which takes the folder's
# own kind and mode and the kind of each file of STATE_FILES there; a FIFO put among its entries after a check is named
# by the next check, at most ``hooks.CHECK_TTL`` later (Hermes appends to a session's transcript there only after its
# session database was replaced or quarantined).
GROWN_FOLDERS = ("sessions",)

# YAML Hermes reads from a profile's home in a member's routed turn beside config.yaml, the manifests and the skills'
# frontmatter (the fremd review of 4.2.5, executed on main, 1.0.6 and 0.23.2: 1 153 bytes of aliases in
# ``status_phrases.yaml`` held every routed turn 97 s, and the look did not read the file): the status phrases of every
# turn (``gateway/status_phrases.py``: ``status_phrases.yaml`` and ``status_phrases``, each a file or a folder of
# ``*.yaml``/``*.yml``), the language overlay (``agent/i18n_layers.py``: ``locales/<lang>[.<surface>].yaml``), the
# context-length cache (``agent/model_metadata.py``: ``context_length_cache.yaml``) and the profile's own record
# (``gateway/session_group_controls.py``: ``profile.yaml``), and the skin of every tool's progress line
# (``hermes_cli/skin_engine.py:load_skin``: ``skins/<name>.yaml``, the default skin's too; the fremd review's second
# round: aliases there expanded at the first tool of a turn), and the egress proxy's listen settings
# (``agent/proxy_sources/iron_proxy.py``: ``proxy/proxy.yaml``). The look reads every YAML file at the top of the home
# (whatever Hermes adds there next) and in these folders, as Hermes reads them; the status phrase files a
# ``display`` section names (``path``, ``paths``) are locked keys of the allowlist instead.
YAML_SUFFIXES = (".yaml", ".yml")
HOME_YAML_FOLDERS = ("status_phrases", "status_phrases.yaml", "locales", "skins", "proxy")
# Folders the look lists to find files Hermes opens by their names: the top of the home, its YAML folders and the state
# folders. Hermes opens such a file by its name, which a process that may search the folder and not list it can do, so a
# folder of these that is there and cannot be listed is a finding (:data:`UNLISTED`; the independent review of 4.2.6,
# executed on main: a FIFO at ``cache/prompt_cache_routes.json`` in a ``cache/`` of mode 0311 passed and held the turn,
# for a gateway that does not run as root).
LISTED_FOLDERS = ("",) + HOME_YAML_FOLDERS + STATE_FOLDERS
# Hermes' copies of config.yaml (``hermes_cli/config_backups.py``: ``backups/config/config.yaml.<reason>.<time>``):
# the newest ``good`` one (the greatest name) is parsed with Hermes' loader when the file breaks
# (``load_newest_good_backup``, 0.23.2, 1.0.6 and main) and read while a turn's configuration loads: YAML too, whatever
# its suffix. Hermes parses no other copy, of another reason or beside the file (those it moves into the folder keep
# their reason, ``_LEGACY_SIBLING_GLOBS``), and tries no older good one: the look bounds every good copy (a superset of
# the newest, whatever order a release picks) and no other (the review of 4.2.5: a broken ``corrupt`` copy Hermes never
# loads failed the profile).
CONFIG_COPIES = ("backups/config",)
CONFIG_COPY_PREFIX = "config.yaml.good."


def _yaml_name(name: str) -> bool:
    """Whether Hermes' readers take a file of that name as YAML (the suffix compared in any case, as
    ``gateway/status_phrases.py`` compares it)."""
    return name.lower().endswith(YAML_SUFFIXES)


def home_paths(home: Path) -> list[Path]:
    """Every file of ``home`` the member-profile check has Hermes open, or opens itself with a blocking read, or that
    Hermes opens in a member's routed turn:
    :func:`left_core_paths`, :data:`HOME_FILES`, :data:`HOME_READ_FILES`, ``plugin.yaml`` and ``plugin.yml`` of each
    folder under ``plugins/``,
    the YAML files Hermes reads in a member's turn (:func:`_home_yaml`), Hermes' own state it reads then
    (:func:`_state_paths`), and every file under ``skills/``, walked as
    Hermes walks it, links followed, every path a link makes counted (each
    path Hermes' walk can take is one of these; a folder that cannot be listed is passed over, as Hermes' walk passes it
    over). Without recursion. Raises :class:`HomeTooLarge` where the entries listed exceed :data:`HOME_ENTRIES`, a
    folder is more than :data:`HOME_DEPTH` below ``skills/``, or a link under ``skills/`` leads to a folder it is in."""
    return _home_look(Path(home))[0]


def _home_look(home: Path) -> tuple[list[Path], _Sweep]:
    """``(home_paths(home), what the listings of the top of the home and of its STATE_FOLDERS leave for the sweep)``,
    under one budget."""
    budget = _Budget()
    paths = left_core_paths(home, budget) + [home / name for name in HOME_FILES + HOME_READ_FILES + SKILL_ROOT_FILES]
    plugins = home / "plugins"
    folders = sorted(name for name, is_dir in _listing(plugins, budget, plugins) if is_dir)
    paths += [plugins / name / manifest for name in folders for manifest in MANIFESTS]
    # Hermes also reads the manifests of platform plugins under plugins/platforms/ of the home, as its resolver lists the
    # platforms' toolsets (hermes_cli/config.py:_platform_manifest_paths; the second review of this round)
    if "platforms" in folders:
        platforms = plugins / "platforms"
        found = sorted(name for name, is_dir in _listing(platforms, budget, platforms) if is_dir)
        paths += [platforms / name / manifest for name in found for manifest in MANIFESTS]
    sweep = _Sweep()
    top = _listing(home, budget, home, sweep)
    paths += _home_yaml(home, budget, top)
    paths += _state_paths(home, budget, top, sweep) + _skill_files(home / "skills", budget)
    return list(dict.fromkeys(paths)), sweep


def _state_paths(home: Path, budget: _Budget, top: list[tuple[str, bool]], sweep: _Sweep) -> list[Path]:
    """The files of Hermes' own state in home it reads whole or in pages in a member's turn: :data:`STATE_FILES`,
    :data:`STATE_LIMITS`, :data:`STATE_PAGED` whether they are there or not, each ``*.json`` that is no folder at the
    top of the home (:data:`STATE_JSON_FOLDERS`) and each entry of ``cache/`` that is no folder
    (:data:`STATE_WHOLE_FOLDERS`); ``top``: the listing of the home, each further entry listed taken from ``budget``,
    and the entries of the STATE_FOLDERS left in ``sweep``."""
    listed = {"": top}
    swept = _Budget(SWEPT_ENTRIES, SWEPT_MANY)
    for folder in STATE_FOLDERS:
        # a folder whose files are named (cache/, pending_messages/) takes from the home's budget; one the look lists
        # only to sweep it by kind from its own, larger one (request dumps, old session transcripts, logs pile up)
        listed[folder] = _listing(home / folder, budget if folder in STATE_WHOLE_FOLDERS else swept, home / folder,
                                  sweep)
    named = [home / name for name in STATE_FILES + tuple(STATE_LIMITS) + STATE_PAGED + LOCKED_FILES]
    found = sorted([home / folder / name for folder in STATE_JSON_FOLDERS for name, is_dir in listed.get(folder, ())
                    if not is_dir and name.lower().endswith(".json")]
                   + [home / folder / name for folder in STATE_WHOLE_FOLDERS for name, is_dir in listed.get(folder, ())
                      if not is_dir and not name.lower().endswith(APPENDED)])
    return list(dict.fromkeys(named + found))


def _home_yaml(home: Path, budget: _Budget, top: Optional[list[tuple[str, bool]]] = None) -> list[Path]:
    """The YAML files at the top of ``home`` (``top``: its listing, listed here without) and in its
    :data:`HOME_YAML_FOLDERS` that are no folder (a link followed;
    what is no regular file :func:`_unreadable` names), each entry listed taken from ``budget``; ``config.yaml`` and
    the files :func:`left_core_paths` gives are left to them."""
    known = {home / name for name in LEFT_CORE_FILES}
    top = _listing(home, budget, home) if top is None else top
    found = [home / name for name, is_dir in top if not is_dir and _yaml_name(name)]
    for folder in HOME_YAML_FOLDERS:
        found += [home / folder / name for name, is_dir in _listing(home / folder, budget, home / folder)
                  if not is_dir and _yaml_name(name)]
    for folder in CONFIG_COPIES:
        found += [home / folder / name for name, is_dir in _listing(home / folder, budget, home / folder)
                  if not is_dir and name.startswith(CONFIG_COPY_PREFIX)]
    return sorted(path for path in found if path not in known)


def _home_yaml_file(home: Path, path: Path) -> bool:
    """Whether ``path`` is one of :func:`_home_yaml`'s files of ``home`` (parsed whole by the look)."""
    if path.name.startswith(CONFIG_COPY_PREFIX) and any(path.parent == home / folder for folder in CONFIG_COPIES):
        return True
    return _yaml_name(path.name) and (path.parent == home or (path.parent.parent == home
                                                              and path.parent.name in HOME_YAML_FOLDERS))


def _skill_files(root: Path, budget: _Budget) -> list[Path]:
    """Every file under ``root``, folders first in name order, links to folders followed (:func:`home_paths`)."""
    try:
        info = os.stat(root)
    except OSError:
        return []
    if not stat.S_ISDIR(info.st_mode):
        return []
    files: list[Path] = []
    # (folder, how deep below root, the (device, inode) of root and every folder down to it)
    stack: list[tuple[Path, int, tuple[tuple[int, int], ...]]] = [(root, 0, ((info.st_dev, info.st_ino),))]
    while stack:
        folder, depth, chain = stack.pop()
        below = []
        for name, is_dir in sorted(_listing(folder, budget, root)):
            path = folder / name
            if not is_dir:
                files.append(path)
                continue
            try:
                info = os.stat(path)
            except OSError:
                continue                  # gone, or cannot be looked at: Hermes' walk cannot enter it either
            node = (info.st_dev, info.st_ino)
            if node in chain:
                raise HomeTooLarge(path, LOOP)
            if depth + 1 > HOME_DEPTH:
                raise HomeTooLarge(root, TOO_DEEP)
            below.append((path, depth + 1, chain + (node,)))
        stack.extend(reversed(below))
    return files


_KINDS = ((stat.S_ISFIFO, "a FIFO"), (stat.S_ISCHR, "a character device"), (stat.S_ISBLK, "a block device"),
          (stat.S_ISSOCK, "a socket"), (stat.S_ISDIR, "a folder"))


def home_unreadable(home: Path, config_text: Optional[str] = None) -> list[tuple[Path, str]]:
    """What keeps the member-profile check from asking Hermes about the profile whose home is ``home``, before it asks
    anything: ``(path, what)`` of a home beyond what the check walks (:func:`home_paths`: :data:`TOO_MANY`,
    :data:`TOO_DEEP`, :data:`LOOP`), else of each file of :func:`home_paths` that is no regular file
    (:func:`left_core_unreadable`; a FIFO in place of ``.env`` or ``auth.json`` stalled Hermes' toolset resolver, one in
    place of a ``SKILL.md`` its skill finder, executed on 1.0.5) or a file Hermes reads whole that is larger than
    :data:`SMALL_FILE_LIMIT` (:data:`TOO_LARGE`), else :func:`_beyond` (the files Hermes reads whole together, and the
    YAML of ``config.yaml``, of the manifests under ``plugins/`` and of each skill's frontmatter). ``config_text``: the
    text ``config.yaml`` is about to hold (the plugin's preparation, not written yet), judged in its place by
    :func:`_beyond`."""
    home = Path(home)
    try:
        paths, swept = _home_look(home)
    except HomeTooLarge as exc:
        return [(exc.path, exc.what)]

    def whole(path: Path) -> bool:
        return read_whole(home, path)
    found = [(home / folder if folder else home, UNLISTED) for folder in LISTED_FOLDERS
             if _unlisted(home / folder if folder else home)]
    found += _unreadable(paths, whole, lambda path: whole_limit(home, path))
    named = {path for path, _what in found}
    found += [(path, what) for path, what in _swept(swept) if path not in named]
    named = {path for path, _what in found}
    found += [(path, what) for path, what in _held(home) if path not in named]
    return found or _dotenv_grows(home) or _beyond(paths, whole, config_path(home), home / "plugins", home,
                                                  config_text)


HELD = "held by another process"                # a lock of LOCKED_FILES, or a lease on a file Hermes opens
# How long a lock of LOCKED_FILES that the gateway does not hold itself must stay held before the look names it. The
# gateway takes it at every message that starts a turn and at the turn's end, for a read and a write of a small file
# with fsync and a liveness check of each entry, and under load holds it far longer than that work: the second review
# of 4.2.6 measured 35 to 200 ms at the median and 919 ms at most in one process with Hermes' own registry and 1 to 8
# threads of CPU work, and five tries 20 ms apart named it in 0.9 to 19 % of the questions while only the gateway held
# it. A hold of the gateway's own process, or of the live gateway of the home's root, is never a finding
# (:func:`_gateway_pids`); this bound is for every other holder, and for a holder the kernel's list does not name (no
# /proc/locks: another platform, or a holder outside this pid namespace), where the gateway's own holds count too. With
# no holder named, eight threads of CPU work on two cores and turns back to back (the harshest load measured for this
# bound, 2026-12-20), the look saw the lock held without a free moment for 7.9 s at the longest, Hermes' single holds
# 0.8 s at most: the bound is four times that span. A lock another process keeps holds the gateway's event loop for
# good; one held this long is no healthy holder's.
HELD_AFTER = 30.0
# The same for a holder the kernel's list names, other than the gateway: a process of Hermes' own beside the gateway
# (its CLI in the same profile claims a slot in the same registry) holds the lock as briefly as the gateway does, the
# plugin's own ``check-profile`` and ``apply`` for a moment. Five times the gateway's longest hold under load: a holder
# that keeps the lock 25 s at a time and lets it go for 60 ms between (the independent look at this answer, executed)
# is named after 5 s, not never.
HELD_AFTER_OTHER = 5.0
LOCK_PAUSE = 0.02                               # seconds between two questions while a lock is held
HELD_GAP = 1.0                                  # a lock seen held twice this far apart may have been let go between
LOCKS_READ = 8 << 20                            # bytes of /proc/locks read at most
# (device, inode) of a lock file -> [first seen held, last seen held, the other processes that held it]: how long a
# lock has been seen held, shared by every question of this process (the hook's at each message, the check's), so a
# lock that stays held is waited for once and then named at once while the same processes hold it.
_HELD_SINCE: dict[tuple[int, int], list] = {}
_HELD_GUARD = threading.Lock()
# (device, inode) by stat -> the file's key in the kernel's list of locks, ``<major>:<minor>:<inode>`` (learned from
# this process's own lock of it, ``/proc/self/fdinfo``): where a file system reports another device to stat than
# the one the kernel's list names (btrfs subvolumes), the key made from stat finds no holder.
_LOCK_KEYS: dict[tuple[int, int], bytes] = {}
_FDINFO_KEY = re.compile(rb"^lock:\s*\d+:\s*FLOCK\s+\S+\s+\S+\s+\d+\s+([0-9a-f]+:[0-9a-f]+:\d+)\s", re.M)


def _lock_holders(info: os.stat_result) -> Optional[frozenset[int]]:
    """The processes that hold a ``flock`` of the file ``info`` describes, by the kernel's list ``/proc/locks`` (the
    pid of each lock of the file's device and inode; a process that waits for it, ``->``, left out); None where the
    list cannot be read (no /proc: another platform). The pid is the process that took the lock (a thread's lock is
    its process's); a holder outside this pid namespace is not listed."""
    known = _LOCK_KEYS.get((info.st_dev, info.st_ino))
    key = b" " + known + b" " if known else \
        f" {os.major(info.st_dev):02x}:{os.minor(info.st_dev):02x}:{info.st_ino} ".encode()
    try:
        with open("/proc/locks", "rb") as fh:
            data = fh.read(LOCKS_READ)
    except OSError:
        return None
    pids = set()
    for line in data.split(b"\n"):
        if key not in line:
            continue
        fields = line.split()
        if len(fields) < 6 or fields[1] != b"FLOCK":        # "<n>: FLOCK ADVISORY WRITE <pid> <dev>:<ino> 0 EOF"
            continue                                        # a waiter ("<n>: -> FLOCK ..."), or a POSIX/OFD lock
        try:
            pids.add(int(fields[4]))
        except ValueError:
            pids.add(0)
    return frozenset(pids)


def _learn_key(fd: int, key: tuple[int, int]) -> None:
    """Learn the kernel's key of the file open as ``fd`` while this process holds its lock (once a process and file:
    one read of ``/proc/self/fdinfo/<fd>``, which lists the lock with the key the kernel's list of locks uses)."""
    try:
        with open(f"/proc/self/fdinfo/{fd}", "rb") as fh:
            found = _FDINFO_KEY.search(fh.read(1 << 16))
    except OSError:
        return
    if found:
        _LOCK_KEYS[key] = found.group(1)


def _gateway_pids(home: Path) -> frozenset[int]:
    """This process and the live gateway of the default home where ``home`` is a profile's (``<root>/profiles/<name>``:
    a multiplexing gateway serves its profiles in its own process), as Hermes' liveness reader names it from the
    default home's records; this process alone where it cannot be asked (the plugin's ``check-profile`` and ``apply``
    run beside the gateway, the runtime hook in it). Never from the profile's own home: whoever can write it could
    name a process of theirs there (the gateway's pid file and state record), and a FIFO there would hold the reader
    (the independent look at this answer, executed)."""
    pids = {os.getpid()}
    if home.parent.name == "profiles":
        try:
            pid = live_gateway_pid(home.parent.parent)
        except Exception:  # noqa: BLE001 -- no Hermes here, or its reader failed: this process only
            pid = None
        if pid:
            pids.add(pid)
    return frozenset(pids)


def _stays_held(fd: int, info: os.stat_result, home: Path) -> bool:
    """Whether the lock of the open file ``fd`` (``info`` its stat, in ``home``) stays held by a process other than the
    gateway, :data:`HELD_AFTER_OTHER` seconds where the kernel's list names it, :data:`HELD_AFTER` where it names none:
    asked without waiting (``flock(LOCK_EX | LOCK_NB)``, let go at once)
    every :data:`LOCK_PAUSE` seconds until it is free, or held by the gateway alone (:func:`_gateway_pids`, by
    :func:`_lock_holders`), or has been seen held that long (by this question or another of this process,
    :data:`_HELD_SINCE`; while the same other processes hold it, from their first sight on)."""
    import fcntl

    key = (info.st_dev, info.st_ino)
    gateway: Optional[frozenset[int]] = None
    while True:
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            pass
        except OSError:
            return False                                    # cannot be asked here (as the gateway's own lock cannot)
        else:
            if key not in _LOCK_KEYS:
                _learn_key(fd, key)
            fcntl.flock(fd, fcntl.LOCK_UN)
            with _HELD_GUARD:
                _HELD_SINCE.pop(key, None)
            return False
        holders = _lock_holders(info)
        others = None
        if holders:
            if not holders <= {os.getpid()} and gateway is None:
                gateway = _gateway_pids(home)               # asked once a question, where this process holds none
            if holders <= (gateway or {os.getpid()}):
                with _HELD_GUARD:
                    _HELD_SINCE.pop(key, None)
                return False                                # the gateway's own claim
            others = holders - (gateway or {os.getpid()})
        now = time.monotonic()
        with _HELD_GUARD:
            seen = _HELD_SINCE.get(key)
            if seen is None or not (now - seen[1] <= HELD_GAP or (others and seen[2] == others)):
                seen = _HELD_SINCE[key] = [now, now, others]
            seen[1] = now
            lasted = now - seen[0]
        if lasted >= (HELD_AFTER_OTHER if others else HELD_AFTER):
            return True
        time.sleep(LOCK_PAUSE)


def _held(home: Path) -> list[tuple[Path, str]]:
    """``[(path, HELD)]`` for each file of :data:`LOCKED_FILES` of ``home`` that is a regular file whose lock a process
    other than the gateway keeps (:func:`_stays_held`), or that another process holds a lease on. A hold that ends
    sooner costs the question its time; a hold of the gateway's costs it one read of /proc/locks. What it cannot see: a
    lock taken after the question (the hook asks at every message), a lock of a kind Hermes does not take there
    (``lockf``), and one left by a process that ended under the pid the gateway has now (the kernel's list names the
    pid that took it)."""
    try:
        import fcntl  # noqa: F401
    except ImportError:                              # no flock (Windows): Hermes' registry has none there either
        return []
    out: list[tuple[Path, str]] = []
    for name in LOCKED_FILES:
        path = Path(home) / name
        try:
            info = os.stat(path)
            if not stat.S_ISREG(info.st_mode):
                continue                              # not there, or another kind: named by the sweep
            fd = os.open(path, os.O_RDONLY | getattr(os, "O_NONBLOCK", 0) | getattr(os, "O_CLOEXEC", 0))
        except BlockingIOError:
            out.append((path, HELD))                  # a lease on it
            continue
        except OSError:
            continue
        try:
            if _stays_held(fd, info, Path(home)):
                out.append((path, HELD))
        finally:
            os.close(fd)
    return out


def held_locks(home: Path) -> list[tuple[Path, str]]:
    """:func:`_held` for the runtime hook, which asks it at every member's message (a lock taken after the last check
    would hold that message's dispatch)."""
    return _held(Path(home))


def _leased(path: Path) -> bool:
    """Whether another process holds a lease on the regular file ``path`` that a blocking open for reading waits
    for (``F_SETLEASE`` with ``F_WRLCK``: Hermes' open then waits ``/proc/sys/fs/lease-break-time``, 45 s by default,
    and the holder can take the lease again; the class review of 4.2.6, executed on main, at ``SOUL.md``). Asked with
    an open that does not block (it fails at once where a blocking one would wait). ``F_GETLEASE`` cannot tell: it
    names only a lease of the caller's own open file. A read lease, which holds Hermes' writes and not its reads, is
    not seen here."""
    try:
        fd = os.open(path, os.O_RDONLY | getattr(os, "O_NONBLOCK", 0) | getattr(os, "O_CLOEXEC", 0))
    except BlockingIOError:
        return True
    except OSError:
        return False
    os.close(fd)
    return False


# Hermes fills in ``${NAME}`` and ``${NAME:-default}`` in each value of a profile's ``.env`` and ``.op.env`` from the
# lines before it and the environment, each time it reads the file (``hermes_cli/dotenv_parser.py:
# resolve_dotenv_assignments``; python-dotenv's on 0.23.2), also when the check asks Hermes about the home's
# left-core features and when a member's turn builds the profile's secret scope. A value that names an earlier one
# several times grows with each line: the independent review of 4.2.6, fourth round (executed on main): 2 498 bytes of
# ``.env`` grew to 10^9 characters, took the check 16 to 21 s and 1.2 GB, one line more ended it out of memory, while
# the look passed. The look bounds what the file grows to, without building it: each reference counted as the longest
# the line it names can be (one the file does not set as HOME_ENV_REF, a value of the environment), each value to
# HOME_ENV_VALUE and the file to HOME_ENV_TEXT. The homes of a gateway in use held no reference in their ``.env``
# (2026-12-19). ``config.yaml``, whose references Hermes fills in from these values at every load, may hold
# HOME_CONFIG_REFS of them (those homes: at most 2).
HOME_ENV_REF = 32 << 10
HOME_ENV_VALUE = 256 << 10
HOME_ENV_TEXT = 1 << 20
HOME_CONFIG_REFS = 16
# Hermes fills in each line that carries a value from a copy of the environment and of every name set before it
# (``hermes_cli/dotenv_parser.py:resolve_dotenv_assignments``: ``{**lookup_env, **resolved_values}`` per line; python-
# dotenv the same on 0.23.2), so the reading takes time that grows with the lines times the names, an empty value too,
# references or none (the class review of 4.2.6, executed on main: 19 349 names in 128 KiB, every value empty, passed
# the look and took the check 138 s and a member's turn 281 s more; its second look: 1 024 names over 177 249 lines,
# 6.4 s a reading, and one name over 262 128 lines 0.54 s). Measured on main (2 cores, the shortest of three): 1 024
# lines of as many names 14 ms a reading, 2 048 52 ms, 4 096 295 ms; the check reads the file a dozen times and more.
# Hermes knows 333 names (``OPTIONAL_ENV_VARS``) and its ``.env.example`` sets 225: ``.env`` and ``.op.env`` may hold
# this many lines with a value together (a name set again counts again), and HOME_ENV_LINES lines at all (a quoted
# value may span several), so the look's own reading stays small too.
HOME_ENV_NAMES = 1024
HOME_ENV_LINES = 16 * HOME_ENV_NAMES
_ENV_REFERENCE_ANY = re.compile(r"\$\{[^}]*\}")     # as Hermes finds them in config.yaml's values
_ENV_REFERENCE = re.compile(r"\$\{([^}:]*)(?::-([^}]*))?\}")
_ENV_LINE = re.compile(r"\s*(?:export\s+)?([^=\s#]+)\s*=(.*)")
_ENV_LINE_END = re.compile(r"\r\n|\n|\r")             # python-dotenv's line ends


def _dotenv_grows(home: Path) -> list[tuple[Path, str]]:
    """``[(path, ENV_NAMES)]`` where ``.env`` and ``.op.env`` of ``home`` set more than :data:`HOME_ENV_NAMES` values
    together (a name set again counts again; the file where they pass it), or one holds more than
    :data:`HOME_ENV_LINES` lines, else ``[(path, GROWS)]`` for the first of them whose values, their
    references filled in as Hermes fills them in, can grow beyond :data:`HOME_ENV_VALUE` one or :data:`HOME_ENV_TEXT`
    together; ``[]`` else (and for a file that is not there or cannot be read: other findings name that). Read as
    Hermes reads it (:func:`_dotenv_readings`: its decoder and its parser, multi-line values, a NUL dropped, UTF-16; the
    independent review of 4.2.6, fifth round, executed on main: each of these hid a chain from a line-by-line
    reading)."""
    names = 0
    for name in (".env", ".op.env"):
        path = Path(home) / name
        try:
            raw = read_small(path)
        except (OSError, ValueError):
            continue
        if _dotenv_lines(raw) > HOME_ENV_LINES:
            return [(path, ENV_NAMES)]       # before it is parsed: the look's own reading of it is bounded too
        readings = _dotenv_readings(raw)
        names += max((sum(1 for _key, value in assignments if value is not None) for assignments in readings),
                     default=0)
        if names > HOME_ENV_NAMES:
            return [(path, ENV_NAMES)]
        for assignments in readings:
            longest: dict[str, int] = {}
            total = 0
            for key, value in assignments:
                if value is None:
                    continue
                grown = len(value)
                for ref_name, default, token in _dotenv_references(value):
                    grown += max(longest.get(ref_name, HOME_ENV_REF), len(default or "")) - len(token)
                longest[key] = max(longest.get(key, 0), grown)
                total += grown
                if grown > HOME_ENV_VALUE or total > HOME_ENV_TEXT:
                    return [(path, GROWS)]
    return []


def _dotenv_texts(raw: bytes) -> list[str]:
    """A ``.env`` file's ``raw`` bytes as each of Hermes' readings decodes them: its decoder
    (``hermes_cli.dotenv_parser.decode_dotenv_bytes``, 1.0.4 and newer: UTF-16, a NUL dropped) or the same rules here."""
    texts = []
    try:
        from hermes_cli.dotenv_parser import decode_dotenv_bytes
        texts.append(decode_dotenv_bytes(raw))
    except Exception:  # noqa: BLE001 -- an older Hermes: the same rules below
        pass
    if raw.startswith((b"\xff\xfe", b"\xfe\xff")):
        texts.append(raw.decode("utf-16", errors="replace"))
    texts.append(raw.decode("utf-8", errors="replace").lstrip("\ufeff").replace("\x00", ""))
    return list(dict.fromkeys(texts))


def _dotenv_lines(raw: bytes) -> int:
    """The most lines any of Hermes' readings of a ``.env`` file's ``raw`` bytes takes them to hold: its parser
    (python-dotenv's, 0.23.2 to main) ends a line at CR LF, at LF and at CR, and at no other character (a vertical tab,
    a form feed, NEL, U+2028 end none: the second review of 4.2.6, NB2, executed on main), and reads a last line
    without an end too; counted without parsing."""
    return max((text.count("\n") + text.count("\r") - text.count("\r\n") + (text[-1:] not in ("", "\n", "\r"))
                for text in _dotenv_texts(raw)), default=0)


def _dotenv_readings(raw: bytes) -> list[list[tuple[str, Optional[str]]]]:
    """The assignments of a ``.env`` file's ``raw`` bytes as each of Hermes' readings takes them, uninterpolated:
    decoded as Hermes decodes them (:func:`_dotenv_texts`), then its parser (``parse_dotenv_text``) or python-dotenv's
    (0.23.2), which take a quoted value over several lines. Without either parser (the plugin's unit tests) each line
    ``NAME=value``, the lines ended as python-dotenv ends them."""
    readings: list[list[tuple[str, Optional[str]]]] = []
    for text in _dotenv_texts(raw):
        parsed = None
        try:
            from hermes_cli.dotenv_parser import parse_dotenv_text
            parsed = list(parse_dotenv_text(text))
        except Exception:  # noqa: BLE001 -- an older Hermes, or none
            try:
                import io

                from dotenv.parser import parse_stream
                parsed = [(b.key, b.value) for b in parse_stream(io.StringIO(text)) if b.key is not None]
            except Exception:  # noqa: BLE001 -- no python-dotenv (the unit tests)
                parsed = None
        if parsed is None:
            parsed = [(m.group(1).strip("'\""), m.group(2)) for m in map(_ENV_LINE.match, _ENV_LINE_END.split(text))
                      if m]
        readings.append(parsed)
    return readings


def _dotenv_references(value: str) -> list[tuple[str, Optional[str], str]]:
    """``(name, default, the reference as written)`` of each reference in a raw ``.env`` value, as python-dotenv
    finds them (``dotenv.variables.parse_variables``, the parser Hermes fills them in with), else by its pattern."""
    return [(m.group(1).strip(), m.group(2), m.group(0)) for m in _ENV_REFERENCE.finditer(value)]


def skill_roots_unreadable(home: Path) -> list[tuple[Path, str]]:
    """:func:`home_unreadable` for every folder Hermes' skill finder walks for the profile whose home is ``home``, as
    Hermes names them (``tools.skills_tool.skill_search_dirs``, published plugin API: the home's ``skills/``, a project's
    skills, ``skills.external_dirs`` of its configuration, which may lie anywhere), each walked with links followed under
    one bound of :data:`HOME_ENTRIES`: the look at the home covers ``skills/`` only (the review of PR #714 at
    ``fdf723d1``: a folder of links that fan out named in ``skills.external_dirs`` held the check and the apply). Asked
    only after :func:`home_unreadable` found nothing, since Hermes reads the configuration to answer. ``[]`` where Hermes
    cannot be asked (the skill list then fails on its own)."""
    roots = _skill_roots(home)
    if not roots:
        return []
    budget = _Budget()
    files: list[Path] = []
    try:
        for root in roots:
            files += _skill_files(root, budget)
    except HomeTooLarge as exc:
        return [(exc.path, exc.what)]

    def whole(path: Path) -> bool:
        return path.name in SKILL_INDEX_FILES
    return _unreadable(files, whole) or _beyond(files, whole, None, None)


def _skill_roots(home: Path) -> Optional[list[Path]]:
    """The folders Hermes' skill finder walks for the profile whose home is ``home`` (``skill_search_dirs``), or None."""
    try:
        from tools.skills_tool import skill_search_dirs
    except ImportError:
        return None
    try:
        with home_override(home):
            roots, _active = skill_search_dirs()
        return [Path(folder) for _tier, folder in roots]
    except Exception:
        return None


def read_whole(home: Path, path: Path) -> bool:
    """Whether Hermes reads ``path``, a file of :func:`home_paths` of ``home``, whole while the check runs: every one
    but ``auth.lock`` (a lock it opens, never reads) and, under ``skills/``, all but :data:`SKILL_INDEX_FILES`. A
    contract test records the files Hermes opens and fails on one this does not name."""
    home, path = Path(home), Path(path)
    if path == home / "auth.lock" or any(path == home / name for name in STATE_PAGED + LOCKED_FILES):
        return False
    return path.name in SKILL_INDEX_FILES or home / "skills" not in path.parents


def whole_limit(home: Path, path: Path) -> int:
    """The most Hermes may read of ``path``, a file of :func:`home_paths` of ``home`` it reads whole: its bound in
    :data:`STATE_LIMITS`, else :data:`SMALL_FILE_LIMIT`."""
    home, path = Path(home), Path(path)
    return next((limit for name, limit in STATE_LIMITS.items() if path == home / name), SMALL_FILE_LIMIT)


def limit_named(path: Path) -> int:
    """The bound a finding names for ``path`` that is too large (:func:`whole_limit`, told by the end of the path)."""
    text = Path(path).as_posix()
    return next((limit for name, limit in STATE_LIMITS.items() if text.endswith("/" + name)), SMALL_FILE_LIMIT)


def left_core_unreadable(home: Path) -> list[tuple[Path, str]]:
    """``(path, what it is)`` of each file of ``home`` Hermes' left-core reading opens (:func:`left_core_paths`) that
    is there but no regular file (a link is followed, as Hermes follows it), is larger than :data:`SMALL_FILE_LIMIT`
    (Hermes reads each whole), or cannot be looked at; or the folder of saved logins when it holds more than
    :data:`HOME_ENTRIES`. Hermes opens these files without such a check: a FIFO without a writer stalls its reading,
    and :func:`left_core_installs` with it (executed on 1.0.5 for .env, auth.json, config.yaml, gateway.json and
    cron/jobs.json), a device is read without end. Asked before :func:`left_core_installs`, so that a check never waits
    on the home."""
    try:
        paths = left_core_paths(home)
    except HomeTooLarge as exc:
        return [(exc.path, exc.what)]
    return _unreadable(paths, lambda _path: True)


def _unreadable(paths: list[Path], whole: Any, limit: Any = None) -> list[tuple[Path, str]]:
    """``(path, what it is)`` of each of ``paths`` that is there and no regular file (a link followed), or for which
    ``whole(path)`` (Hermes reads it whole) and that is larger than ``limit(path)`` (default :data:`SMALL_FILE_LIMIT`)
    or a link into :data:`_VIRTUAL_ROOTS`. One that cannot be looked
    at (a folder above it this process may not search, a loop of links) is passed over: Hermes' open fails there too,
    and nothing waits. A folder of :data:`LEFT_CORE_FOLDERS` among ``paths`` is :data:`UNLISTED`."""
    out: list[tuple[Path, str]] = []
    for path in paths:
        try:
            info = os.stat(path)
        except OSError:
            continue
        mode = info.st_mode
        if stat.S_ISDIR(mode) and any(path.parts[-len(Path(f).parts):] == Path(f).parts for f in LEFT_CORE_FOLDERS) \
                and _unlisted(path):
            out.append((path, UNLISTED))
        elif not stat.S_ISREG(mode):
            out.append((path, next((what for test, what in _KINDS if test(mode)), "no regular file")))
        elif whole(path) and info.st_size > (SMALL_FILE_LIMIT if limit is None else limit(path)):
            out.append((path, TOO_LARGE))
        elif whole(path) and _virtual(path):
            out.append((path, VIRTUAL))
        elif whole(path) and _leased(path):
            out.append((path, HELD))     # only where Hermes opens it: not a skill's other files
    return out


def _swept(sweep: _Sweep) -> list[tuple[Path, str]]:
    """``(path, what it is)`` of each entry the listings of the top of a home and of its :data:`STATE_FOLDERS` left in
    ``sweep`` that is a FIFO or a device (a link followed), or a regular file a link takes into
    :data:`_VIRTUAL_ROOTS`, and of each folder there with regular files whose own path leads there: Hermes opens files
    there by names no list of the plugin can hold for every release, without looking at what they are. A folder, a
    socket (an open fails at once) and an entry that cannot be looked at are passed over. In path order."""
    out = [(folder, VIRTUAL) for folder in sweep.folders if _virtual(folder)]
    for path in sweep.odd:
        try:
            mode = os.stat(path).st_mode
        except OSError:
            continue
        if stat.S_ISFIFO(mode) or stat.S_ISCHR(mode) or stat.S_ISBLK(mode):
            out.append((path, next(what for test, what in _KINDS if test(mode))))
        elif stat.S_ISREG(mode) and _virtual(path):
            out.append((path, VIRTUAL))
    return sorted(out)


# Where a link may lead to a file that looks regular and is none: ``/proc``, ``/sys`` and ``/dev`` show regular files of
# size 0 whose read never ends or waits (``/proc/kmsg`` waits for the kernel's next message).
_VIRTUAL_ROOTS = ("/proc", "/sys", "/dev")


def _virtual(path: Path) -> bool:
    """Whether ``path`` resolves (every link on the way followed, a folder above it too) into :data:`_VIRTUAL_ROOTS`."""
    try:
        real = os.path.realpath(path)
    except (OSError, ValueError):
        return True
    return any(real == root or real.startswith(root + os.sep) for root in _VIRTUAL_ROOTS)


def _beyond(paths: list[Path], whole: Any, config: Optional[Path], plugins: Optional[Path],
            home: Optional[Path] = None, config_text: Optional[str] = None) -> list[tuple[Path, str]]:
    """``[(path, what)]`` where the regular files of ``paths`` Hermes reads whole (``whole(path)``) hold more than
    :data:`HOME_READ_BYTES` together (:data:`TOO_MUCH`, the file where they pass it), else of the first YAML document
    among them beyond what the check lets Hermes parse (:func:`_yaml_shape`): ``config`` (``config.yaml``), the manifests
    of the folders of ``plugins``, the YAML files of ``home`` Hermes reads in a turn (:func:`_home_yaml`) and the
    frontmatter of each of :data:`SKILL_INDEX_FILES`, read as Hermes reads it
    (``agent/skill_utils.py:parse_frontmatter``); the YAML parsed together is bounded by :data:`HOME_YAML_BYTES`. Each
    document is read without blocking, made into the text Hermes' readers make of it (a file they read two ways is
    :data:`TWO_WAYS`), and parsed by both parsers Hermes' loader loads with, events only (:func:`_yaml_shape`): nothing is built, so neither deep nesting nor an alias costs more than the text, and what
    one parser reads where the other stops is counted as Hermes would load it. The values of ``config`` and of the
    files of ``home`` Hermes loads in every routed turn (the copies of config.yaml aside) are bounded together by
    :data:`HOME_TURN_VALUES` (:data:`TURN_VALUES`, the file where they pass it). ``[]`` when none is. ``config_text``:
    the text of ``config`` in place of the file's."""
    total = 0
    for path in paths:
        if whole(path):
            try:
                info = os.stat(path)
            except OSError:
                continue
            if path == config and config_text is not None:
                total += len(config_text.encode("utf-8", errors="surrogatepass"))
                if total > HOME_READ_BYTES:
                    return [(path, TOO_MUCH)]
            elif stat.S_ISREG(info.st_mode):
                total += info.st_size
                if total > HOME_READ_BYTES:
                    return [(path, TOO_MUCH)]
    parsed = turn = looked = turn_bytes = 0
    for path in paths:
        if path == config or (plugins is not None and path.name in MANIFESTS and plugins in path.parents) \
                or (home is not None and _home_yaml_file(home, path)):
            front = False
        elif path.name in SKILL_INDEX_FILES:
            front = True
        else:
            continue
        if path == config and config_text is not None:
            text = config_text           # what the plugin is about to write there
        else:
            try:
                raw = read_small(path)
            except (OSError, ValueError):
                continue                 # not there, or named above
            if raw.startswith(_TWO_MARKS):
                return [(path, TWO_WAYS)]    # Hermes' readers read it two ways (:data:`_TWO_MARKS`)
            # the text Hermes' readers make of the file (bytes that are no UTF-8 replaced, as the readers of skills do,
            # where the others fail; line ends as text mode reads them, universal newlines, so the frontmatter's fence is
            # found where Hermes finds it: the second review of 4.2.4, a SKILL.md with only CR line ends hid it)
            text = _hermes_text(raw, errors="replace")
        if front:
            text = _frontmatter(text)
            if text is None:
                continue                 # no frontmatter: Hermes parses nothing
        parsed += len(text)
        if parsed > HOME_YAML_BYTES:
            return [(path, TOO_MUCH)]
        each_turn = path == config or (home is not None and _home_yaml_file(home, path)
                                       and not any(path.parent == home / folder for folder in CONFIG_COPIES))
        if each_turn:
            turn_bytes += len(text)
            if turn_bytes > HOME_TURN_BYTES:
                return [(path, TOO_MUCH)]
        values: list[int] = []
        references: list[int] = []
        # the most values this file may hold before one of the bounds below names it: the parsers stop counting there
        limit = HOME_LOOK_VALUES - looked
        if each_turn:
            limit = min(limit, HOME_TURN_VALUES - turn)
        if path == config and home is not None:
            limit = min(limit, HOME_CONFIG_VALUES)
        # the language overlay: texts Hermes fills in with str.format (HOME_FORMAT_WIDTH)
        formatted = home is not None and path.parent == home / "locales"
        what = _yaml_shape(text, values, references, limit, formatted)
        if what is not None:
            return [(path, what)]
        if path == config and home is not None and max(references, default=0) > HOME_CONFIG_REFS:
            return [(path, GROWS)]
        if path == config and home is not None and max(values, default=0) > HOME_CONFIG_VALUES:
            return [(path, CONFIG_VALUES)]
        if each_turn:
            turn += max(values, default=0)       # YAML Hermes loads in every routed turn (HOME_TURN_VALUES)
            if turn > HOME_TURN_VALUES:
                return [(path, TURN_VALUES)]
        looked += max(values, default=0)
        if looked > HOME_LOOK_VALUES:
            return [(path, LOOK_VALUES)]
    return []


def _yaml_parsers() -> list[tuple[str, Any]]:
    """``(name, parse)`` of each parser Hermes' YAML loader can take a document's structure from, ``parse(text)``
    giving its events. ``hermes_yaml.safe_load`` (0.23.2, 1.0.4 to 1.0.7 and main) loads with ruamel's C parser and,
    where that raises a YAML error, loads again with ruamel's pure parser (``pure=True``), both as YAML 1.1. The two
    parsers do not read the same documents alike (the review bot on PR #714 at 398d4d50, #731: a tab after a key's colon
    stops the pure parser and the C parser reads on; a differential run of both over generated documents found three
    families, documents only C reads, documents only the pure parser reads, and documents both read with other events),
    so the look counts the events of each: what one of them reads is what Hermes may load. Without ruamel (the plugin's
    unit tests) PyYAML's two parsers stand in, C (libyaml) where PyYAML has it, then the one written in Python. Each
    builds no document, so neither deep nesting nor an alias costs more than the text."""
    try:
        from ruamel.yaml import YAML
    except ImportError:
        import yaml  # type: ignore

        loaders = [("C", getattr(yaml, "CSafeLoader", None)), ("pure", yaml.SafeLoader)]
        return [(name, lambda text, loader=loader: yaml.parse(text, Loader=loader))
                for name, loader in loaders if loader is not None]
    try:
        from ruamel.yaml.main import CParser
    except ImportError:
        CParser = None  # noqa: N806 -- ruamel's own name for it

    def parse(text: str, pure: bool) -> Iterator[Any]:
        parser = YAML(typ="safe", pure=pure)
        parser.version = (1, 1)
        return parser.parse(text)
    return ([("C", lambda text: parse(text, False))] if CParser is not None else []) \
        + [("pure", lambda text: parse(text, True))]


def _yaml_shape(text: str, values: Optional[list[int]] = None, references: Optional[list[int]] = None,
                limit: Optional[int] = None, formatted: bool = False) -> Optional[str]:
    """:data:`TOO_NESTED` when a collection of the YAML ``text`` is nested deeper than :data:`HOME_YAML_DEPTH`,
    :data:`TOO_MANY_VALUES` when a document holds more than :data:`HOME_VALUES` values once what its aliases repeat is
    counted each time it stands (each mapping, list, key and item counts), or holds itself (an alias inside its own
    anchor), :data:`TOO_COSTLY` when a scalar costs Hermes' loader more than its size (:func:`_costly`), as either
    parser Hermes' loader loads with reads it (:func:`_yaml_parsers`); else None, also for text
    neither parser reads (Hermes' load fails on it too, and other findings name that). Counted from each parser's events,
    in one pass: the size of an anchored node is known when it ends. A parser that stops at an error has its events up
    to there counted: Hermes' C loader builds the nesting it reads before the error ends its load. ``values``: where
    the values of all its documents go, for each parser, read to its end or to where it stopped. ``limit``: the most
    values the caller lets the text hold; each parser's count stops after the document that passes it (``values`` then
    holds a number above ``limit``, and the caller names the finding), so the look counts at most one document more
    than its bounds let Hermes load (the class review of 4.2.6: counted to the end, 127 KB of aliases took the look
    515 s).
    ``formatted``: the text's values are templates Hermes fills in with ``str.format`` (:data:`WIDE`,
    :func:`_wide_format`)."""
    # without a bound of the caller's (the plugin's own readers, before they hand a text to Hermes' loader): the values
    # of one document, after which a loader of one document stops anyway (``expected a single document``)
    limit = HOME_VALUES if limit is None else limit
    read = False
    for name, parse in _yaml_parsers():
        # The pure reader refuses a whole text with one character YAML calls not printable before its first event (the
        # second review of 4.2.4): such characters are read as spaces for it, which changes no collection; the C parser
        # reads the text as Hermes hands it over.
        source = text if name == "C" else _NOT_PRINTABLE.sub(" ", text)
        try:
            what = _shape_of(parse(source), values, references, limit, formatted)
        except Exception:
            continue
        read = True
        if what is not None:
            return what
    if read:
        return None
    # No parser read the whole text: closed by the count of what can open a collection, which bounds the nesting (a
    # text neither parser reads holds no real profile's settings).
    opening = text.count("[") + text.count("{") + text.count("- ") + text.count("? ")
    return TOO_NESTED if opening > 10 * HOME_YAML_DEPTH else None


def _shape_of(events: Iterable[Any], counted: Optional[list[int]] = None,
              referenced: Optional[list[int]] = None, limit: Optional[int] = None,
              formatted: bool = False) -> Optional[str]:
    """:func:`_yaml_shape` of one parser's ``events``; raises where the parser does (what it counted until then was
    within the bounds). ``counted``: where the values of all its documents together go, also those read before the
    parser stopped at an error or the count stopped at a bound (Hermes' loader reads them each time too: the
    independent review of 4.2.6, a status phrase file without its closing bracket cost a turn 3 s and counted 0).
    Keys that Hermes' loader would put into one dict with one hash are counted too (:func:`_key_hash`,
    :data:`COLLIDES`), and so are the text a document grows to with its aliases written out and the keys along each path
    (:data:`EXPANDS`). ``referenced``: where the ``${...}`` references of all its documents go, aliases written out (the
    independent review of 4.2.6, fifth round: behind an anchor, 900 references passed a count of the text).
    ``limit``: the count stops, without a finding, at the end of the document where the values of all documents pass
    it (:func:`_yaml_shape`; within a document, the bounds of one document name what is wrong more precisely).

    The work is linear in the events, whatever the aliases repeat: an anchor names a node of its own document only (a
    YAML composer forgets the anchors at the end of each document, and an alias to one of an earlier document fails
    Hermes' load), so the anchors are forgotten there too; an alias adds the key hashes of its anchor once per distinct
    hash, and only after its values were found within :data:`HOME_VALUES`, so the hashes it adds are never more than
    the values it is counted with, at most HOME_VALUES a document, and ``limit`` ends the count after the document
    that passes it (the class review of 4.2.6: an alias of 7 bytes replayed 48 000 keys of an anchor of an earlier
    document, document after document, and 127 KB took the look 515 s)."""
    anchors: dict[Any, tuple[int, int, int]] = {}    # anchor -> (values, characters, references), aliases written out
    # [values, anchor, mapping?, a key comes next?, characters, characters of the keys above, of the last key,
    #  references, where its key hashes start in ``events``]
    stack: list[list[Any]] = []
    total = seen = text = refs = 0   # values and characters of the open document; values, references of all documents
    hashes: dict[int, int] = {}      # hash of a key that is a number -> how often, in the open document (aliases too)
    events_: list[tuple[int, int]] = []          # (hash, how often) of each key counted in the open document, in order
    spans: dict[Any, tuple[int, int]] = {}       # anchored collection -> its stretch of ``events_``
    replayed: dict[Any, dict[int, int]] = {}     # anchored collection -> its key hashes, made at its first alias
    open_anchors: dict[Any, int] = {}            # anchors of the collections open on the stack
    complex_keys = 0                 # keys that are collections or aliases, in the open document
    try:
        for event in events:
            kind = type(event).__name__
            keyed = bool(stack) and stack[-1][2] and stack[-1][3]       # this node is a key of a mapping
            above = (stack[-1][5] + (stack[-1][6] if stack[-1][2] else 0)) if stack else 0
            if kind in ("MappingStartEvent", "SequenceStartEvent"):
                if len(stack) >= HOME_YAML_DEPTH:
                    return TOO_NESTED
                if keyed:
                    complex_keys += 1
                    if complex_keys > HOME_KEY_COLLISIONS:
                        return COLLIDES
                anchor = getattr(event, "anchor", None)
                if anchor is not None:
                    open_anchors[anchor] = open_anchors.get(anchor, 0) + 1
                stack.append([1, anchor, kind == "MappingStartEvent", True, 2, above, 0, 0, len(events_)])
                seen += 1
                continue
            if kind in ("MappingEndEvent", "SequenceEndEvent"):
                size, anchor, _mapping, _key_next, chars, _above, _last, found, start = stack.pop()
                keyed = bool(stack) and stack[-1][2] and stack[-1][3]   # the closed collection was a key there
                if anchor is not None:
                    open_anchors[anchor] -= 1
                    spans[anchor] = (start, len(events_))
                    replayed.pop(anchor, None)       # a name given again names the new collection
            elif kind == "ScalarEvent":
                value = getattr(event, "value", "")
                size, anchor, chars = 1, getattr(event, "anchor", None), len(value) + 2 if isinstance(value, str) else 2
                found = len(_ENV_REFERENCE_ANY.findall(value)) if isinstance(value, str) and "${" in value else 0
                seen += 1
                if _costly(event):
                    return TOO_COSTLY
                if formatted and isinstance(value, str) and "{" in value and _wide_format(value):
                    return WIDE
                if keyed and _collides(hashes, events_, _key_hash(event)):
                    return COLLIDES
            elif kind == "AliasEvent":
                name = getattr(event, "anchor", None)
                if open_anchors.get(name):
                    return TOO_MANY_VALUES       # an alias inside its own anchor: expands without end
                (size, chars, found), anchor = anchors.get(name, (1, 2, 0)), None
                seen += size
                if (stack[-1][0] if stack else total) + size > HOME_VALUES:
                    return TOO_MANY_VALUES       # before its keys are added: never more work than values
                if keyed:
                    complex_keys += 1
                    if complex_keys > HOME_KEY_COLLISIONS:
                        return COLLIDES
                # what the aliased collection's keys add where it is merged or repeated, once per distinct hash (made
                # once per anchor from its stretch of events_, which holds no more entries than its values)
                counts = replayed.get(name)
                if counts is None and name in spans:
                    counts = {}
                    start, end = spans[name]
                    for value, times in events_[start:end]:
                        counts[value] = counts.get(value, 0) + times
                    replayed[name] = counts
                for value, times in list((counts or {}).items()):
                    if _collides(hashes, events_, value, times):
                        return COLLIDES
            else:
                if kind == "DocumentEndEvent":
                    # the next document starts afresh: its own values, text, keys, and anchors (a composer forgets them)
                    total, text, hashes, complex_keys, anchors = 0, 0, {}, 0, {}
                    events_, spans, replayed, open_anchors = [], {}, {}, {}
                    if limit is not None and seen > limit:
                        return None              # past the caller's bound: it names the finding
                continue
            if keyed:
                stack[-1][6] = chars             # the key under which the next value stands
                if stack[-1][5] + chars > HOME_KEY_PATH:
                    return EXPANDS
            if stack and stack[-1][2]:
                stack[-1][3] = not stack[-1][3]  # key, value, key, ...
            if anchor is not None:
                anchors[anchor] = (size, chars, found)
            if stack:
                stack[-1][0] += size
                stack[-1][4] += chars
                stack[-1][7] += found
                if stack[-1][0] > HOME_VALUES:
                    return TOO_MANY_VALUES
                if stack[-1][4] > HOME_TEXT:
                    return EXPANDS
            else:
                total += size
                text += chars
                refs += found
                if total > HOME_VALUES:
                    return TOO_MANY_VALUES
                if text > HOME_TEXT:
                    return EXPANDS
        return None
    finally:
        if counted is not None:
            counted.append(seen)
        if referenced is not None:
            referenced.append(refs)


# Hermes' readers build text from what they load: the status phrases of a turn with ``str()`` of each item, the
# language overlay a key for each leaf from the keys above it (``agent/i18n_layers.py:flatten``), the skin a name. An
# alias is one value and its anchor's whole text wherever it stands (the independent review of 4.2.6, third round, at
# Hermes' readers on main: 12 000 aliases of an 82 KB text in ``status_phrases.yaml`` took the turn's phrases 3.8 s and
# 959 MB; a 20 000-character key repeated by alias down 64 levels of ``locales/en.yaml`` gave each leaf a key of 1.28 MB,
# 1 000 leaves 1 s and 1.28 GB, 4 000 more than 4 GB). A document is bounded in the text it grows to with its aliases
# written out, and each path in the characters of its keys; real documents hold no such aliases, their longest key
# paths are a few dozen characters, and the largest YAML of the homes of a gateway in use was 12 KB.
HOME_TEXT = 1 << 20
HOME_KEY_PATH = 1024


# Python's hash of a number is not salted (``hash(n * (2**61 - 1)) == 0`` for every int ``n``; a float's derives from
# its value the same way), and a dict whose keys share one hash is built in time that grows with the square of its keys:
# ruamel's constructor checks each key against those before it (``check_mapping_key``), and Hermes deep-copies the
# loaded configuration at every ``load_config()`` (the independent review of 4.2.6, executed on main: 9 943 such keys in
# ``model.extra_body`` held every member's turn beyond 150 s, the check 192 s). A hash of a string is salted per process.
# The keys of one document that Hermes reads as numbers are counted by hash (the keys of an anchored collection again
# wherever an alias repeats or merges it: ``<<`` puts them into one dict, and so does ``!!omap`` across its items), and so
# are keys that are collections or aliases (a tuple's hash derives from its items'): more than this many is a finding.
# A real document uses a number as a key for a Discord id, a few times at most.
HOME_KEY_COLLISIONS = 64
_KEY_NUMBER = (("int", re.compile(r"[-+]?(?:0|[1-9][0-9]*)"), 10), ("int", re.compile(r"[-+]?0x[0-9a-fA-F]+"), 16),
               ("int", re.compile(r"[-+]?0b[01]+"), 2), ("int", re.compile(r"[-+]?0o?[0-7]+"), 8),
               ("float", re.compile(r"[-+]?(?:[0-9]+)?\.[0-9]*(?:[eE][-+]?[0-9]+)?"), 0))


def _key_hash(event: Any) -> Optional[int]:
    """The hash of the key ``event`` (a scalar) as Hermes' loader builds it where that is a number (YAML 1.1: plain, or
    with an explicit tag), else None (a string: its hash is salted)."""
    tag, style = getattr(event, "tag", None), getattr(event, "style", None)
    value = getattr(event, "value", None)
    if not isinstance(value, str) or (tag is None and style not in (None, "")):
        return None
    if tag is not None and not str(tag).endswith((":int", ":float")):
        return None
    text = value.replace("_", "").strip()
    if ":" in text and _SEXAGESIMAL.fullmatch(text) and text.count(":") < HOME_YAML_PARTS:
        try:                             # a base-60 number (YAML 1.1): its value, as the constructor computes it
            sign, digits = (-1, text[1:]) if text.startswith("-") else (1, text.lstrip("+"))
            whole, _, fraction = digits.partition(".")
            number = 0
            for part in whole.split(":"):
                number = number * 60 + int(part or "0")
            return hash(sign * (number + float("0." + fraction) if fraction or "." in digits else number))
        except (ValueError, OverflowError):
            return None
    for kind, pattern, base in _KEY_NUMBER:
        if pattern.fullmatch(text):
            try:
                if kind == "float":
                    return hash(float(text))
                sign = -1 if text.startswith("-") else 1
                digits = text.lstrip("+-")
                digits = digits[2:] if base in (16, 2) or digits[:2] in ("0o",) else digits
                return hash(sign * int(digits or "0", base))
            except (ValueError, OverflowError):
                return None
    return None


def _collides(hashes: dict[int, int], events: list[tuple[int, int]], value: Optional[int], times: int = 1) -> bool:
    """Count the key hash ``value`` ``times`` in the document and note it in its ``events`` (whose stretches are the
    anchored collections' keys, for their aliases: no cost per open collection); whether it passed
    :data:`HOME_KEY_COLLISIONS`."""
    if value is None:
        return False
    hashes[value] = hashes.get(value, 0) + times
    events.append((value, times))
    return hashes[value] > HOME_KEY_COLLISIONS


# A YAML 1.1 sexagesimal integer (``1:30`` is 90): Hermes' loader computes it part by part with a growing base
# (ruamel ``SafeConstructor.construct_yaml_int``, YAML 1.1: ``value += digit * base; base *= 60``), in time that grows
# with the square of its parts; Python's limit on the digits of an int does not apply, each part is short. Measured on
# main (#738 point 2, ``hermes_yaml.safe_load``, C parser, and the pure one): 256 KiB of ``1:00:00…`` took 0.68 s and
# 0.76 s, 512 KiB 15.9 s, 1 000 KiB 38.7 s; ``1:59:59…`` 1.8 s at 256 KiB; an explicit ``!!int`` takes any style and any
# digits per part the same way. Of 33 forms measured (ints in every base, floats, sexagesimal floats, timestamps,
# binary, long keys, merge keys, anchors, tags, plain, quoted and block scalars, comments) only this one grew faster than
# its bytes; ints of more than 4 300 decimal digits and sexagesimal floats past a float's range fail at once. A real
# profile writes a time as two or three parts: a scalar of more than HOME_YAML_PARTS parts is a finding where it can
# be read as such a number. Without a tag that is a plain scalar of digits and colons (the resolver's pattern, ASCII,
# underscores, a sign and a fraction aside; a quoted one too, which is a string, to be safe); with a tag, any value of
# that many colons: the constructor reads each part with Python's ``int()``, which takes spaces, a sign and every
# Unicode digit (the independent review of 4.2.6, executed on main: ``!!int 1:+0:+0…``, ``!!int "1: 0: 0…"`` and
# Arabic-Indic zeros, 614 KB each, passed and cost a turn 7 to 20 s more).
HOME_YAML_PARTS = 64
_SEXAGESIMAL = re.compile(r"[-+]?[0-9:]*(?:\.[0-9]*)?")


def _costly(event: Any) -> bool:
    """Whether the scalar ``event`` can be read as a sexagesimal number of more than :data:`HOME_YAML_PARTS` parts."""
    value = getattr(event, "value", None)
    if not isinstance(value, str) or value.count(":") < HOME_YAML_PARTS:
        return False
    if getattr(event, "tag", None) is not None:
        return True                      # an explicit tag (``!!int`` in any spelling): every part goes through int()
    return _SEXAGESIMAL.fullmatch(value.replace("_", "")) is not None


# Hermes fills in the texts of a profile's language overlay with ``str.format`` (``agent/i18n.py:t``, the only place
# Hermes formats text it read from a home's file: the class review of 4.2.6 swept the 97 calls of ``format`` and
# ``format_map`` on main whose template is no literal; the others format Hermes' own constants), and catches no
# ``MemoryError``: a width in a format field is allocated as asked (executed on main: ``{minutes:>1000000000}`` in
# ``locales/en.yaml`` made the progress notice of a long turn 1 GB, 4 * 10^9 ended the process). Hermes' own
# locales ask for 9 at most (``{verb:9}``): a width or precision above HOME_FORMAT_WIDTH, or one taken from an argument
# (``{detail:>{minutes}}``), is a finding. Python reads any Unicode digits there. A text grows with its fields too, and
# Hermes fills one text into another (``gateway/run_busy.py``: the busy notice's detail is itself a ``t()``; the class
# review's second look, executed on main: two texts of 7 000 ``{detail}`` each made 24 characters 1.18 * 10^9): Hermes'
# own texts hold at most 7 fields and 1 110 characters (all its locales, main), so a text of the overlay may hold
# HOME_FORMAT_FIELDS fields and HOME_FORMAT_TEXT characters (three texts filled into each other stay within a few MB).
HOME_FORMAT_WIDTH = 64
HOME_FORMAT_FIELDS = 12
HOME_FORMAT_TEXT = 4096
_FORMATTER = string.Formatter()
_SPEC_NUMBER = re.compile(r"\d+")


def _wide_format(text: str) -> bool:
    """Whether the template ``text`` is longer than :data:`HOME_FORMAT_TEXT`, holds more than
    :data:`HOME_FORMAT_FIELDS` replacement fields, or one that asks ``str.format`` for a width or precision above
    :data:`HOME_FORMAT_WIDTH` or for one from another field. A template ``str.format`` cannot parse is none past its
    length: Hermes' ``t()`` returns it unformatted."""
    if len(text) > HOME_FORMAT_TEXT:
        return True
    fields = 0
    try:
        for _literal, field, spec, _conversion in _FORMATTER.parse(text):
            if field is None:
                continue
            fields += 1
            if fields > HOME_FORMAT_FIELDS:
                return True
            if not spec:
                continue
            if "{" in spec:
                return True
            if any(len(number.lstrip("0")) > 4 or int(number) > HOME_FORMAT_WIDTH
                   for number in _SPEC_NUMBER.findall(spec)):
                return True
    except ValueError:
        return False
    return False


# Hermes' readers of a home's YAML files do not drop the same byte order marks at the start of a file: one decodes it as
# UTF-8 (``utils.load_yaml_file_readonly``: ``read_config_doc_readonly``, the routed scope's ``secrets:``), the others as
# UTF-8 with one mark dropped (``config_backend.read_path``, the manifests, the frontmatter), the frontmatter reader drops
# one more (``agent/skill_utils.py:parse_frontmatter``), and of what is left ruamel's C parser drops two, its pure parser
# one (executed on main: ``\ufeff\ufeffa: 1`` is ``{a: 1}`` to the C parser and ``{"\ufeffa": 1}`` to the pure one).
# A file with one mark reads alike everywhere; one with more is read two ways (:data:`TWO_WAYS`).
_TWO_MARKS = b"\xef\xbb\xbf" * 2


def _frontmatter(text: str) -> Optional[str]:
    """The YAML of the frontmatter of a skill's ``text`` as Hermes' reader finds it (``parse_frontmatter``: the text
    starts with ``---`` and a line ``---`` ends it), or None where it has none."""
    end = re.search(r"\n---\s*\n", text[3:]) if text.startswith("---") else None
    return None if end is None else text[3:end.start() + 3]


# What the plugin's own readers do not hand to Hermes' loader: nesting that ends the process (Python 3.11 to 3.13), a
# scalar or keys whose cost grows faster than their size (:func:`_costly`, :func:`_key_hash`).
_NOT_LOADED = (TOO_NESTED, TOO_COSTLY, COLLIDES)

# Characters YAML 1.1 does not take as printable (ruamel's and PyYAML's ``Reader.NON_PRINTABLE``).
_NOT_PRINTABLE = re.compile("[^\x09\x0A\x0D\x20-\x7E\x85\xA0-\uD7FF\uE000-\uFFFD\U00010000-\U0010FFFF]")


def config_unreadable(home: Path) -> list[tuple[Path, str]]:
    """What keeps a reader of ``config.yaml`` of ``home`` alone, such as the withdrawal's timer, from having Hermes'
    reader parse it: no regular file, larger than :data:`SMALL_FILE_LIMIT`, a link into :data:`_VIRTUAL_ROOTS`, a lease
    on it, YAML read two ways, nested too deep, more than :data:`HOME_VALUES` values with its aliases written out
    (Hermes' reader loads one document), or what Hermes' reader builds in more than linear time (:data:`TOO_COSTLY`,
    :data:`COLLIDES`, :data:`EXPANDS`). Not the bounds of what a member's turn loads (:data:`HOME_TURN_BYTES`,
    :data:`HOME_TURN_VALUES`, :data:`HOME_CONFIG_VALUES`): the check refuses such a profile, and its file is still one
    Hermes reads, so it is no lost second line (the class review of 4.2.6: under those bounds a config.yaml of 130 KiB
    had the timer withdraw its server; 4.2.5 read it)."""
    path = config_path(home)
    found = _unreadable([path], lambda _path: True)
    if found:
        return found
    try:
        raw = read_small(path)
    except (OSError, ValueError):
        return []                        # not there: the caller says so
    if raw.startswith(_TWO_MARKS):
        return [(path, TWO_WAYS)]
    values: list[int] = []
    what = _yaml_shape(_hermes_text(raw, errors="replace"), values, None, HOME_VALUES)
    if what is not None:
        return [(path, what)]
    return [(path, TOO_MANY_VALUES)] if max(values, default=0) > HOME_VALUES else []


def shown(path: Any) -> str:
    """``path`` (or a name) as text that can be printed, logged and sent anywhere: the bytes of a file name that are no
    UTF-8 (Python keeps them as lone surrogates, which no UTF-8 writer takes) are shown as ``\\xNN``."""
    text = os.fsdecode(path) if isinstance(path, (bytes, os.PathLike)) else str(path)
    try:
        return text.encode("utf-8", "surrogateescape").decode("utf-8", "backslashreplace")
    except UnicodeError:
        return text.encode("utf-8", "backslashreplace").decode("utf-8")


class LeftCoreBlocked(RuntimeError):
    """Hermes has a left-core migration, and a file of the home its reading opens is no regular file
    (:func:`left_core_unreadable`, in ``unreadable``): Hermes is not asked, since its reading would wait on it."""

    def __init__(self, unreadable: list[tuple[Path, str]]) -> None:
        super().__init__(", ".join(f"{path} is {what}" for path, what in unreadable))
        self.unreadable = unreadable


def left_core_installs(home: Path) -> list[tuple[str, str]]:
    """``(plugin, label)`` of every feature that left Hermes' core whose catalog plugin Hermes would install into the
    profile whose home is ``home`` by itself: one Hermes counts the profile as using
    (``hermes_cli.left_core_migration.feature_in_use``, read-only, the home's files only, never the process
    environment) where Hermes' own records in the home do not rule the install out (:func:`_left_core_ruled_out`).
    Hermes installs such a plugin at the next agent start there (``agent/agent_init.py:_load_tools``, also in a
    member's routed turn) and for every served profile at gateway start (``gateway/run_startup.py:
    recover_left_core_in``). ``[]`` where this Hermes has no such mechanism (or no Hermes). Raises
    :class:`LeftCoreBlocked`, before Hermes is asked, where a file of the home its reading opens is no regular file
    (:func:`left_core_unreadable`), and :class:`LeftCoreUnknown` where it has one and cannot answer, by cause."""
    try:
        from hermes_cli.left_core_migration import LEFT_CORE, feature_in_use
    except ModuleNotFoundError as exc:
        # only the module itself missing means this Hermes has no such mechanism; a name it lacks, or an import of its
        # own that fails, is a Hermes that has one and cannot answer
        if exc.name in ("hermes_cli", "hermes_cli.left_core_migration"):
            return []
        raise LeftCoreUnknown(True, exc) from exc
    except Exception as exc:
        raise LeftCoreUnknown(True, exc) from exc
    unreadable = left_core_unreadable(Path(home))
    if unreadable:
        raise LeftCoreBlocked(unreadable)
    try:
        rows = [(row, str(row.plugin), str(getattr(row, "label", "") or row.plugin)) for row in LEFT_CORE]
        try:
            import inspect

            signature: Any = inspect.signature(feature_in_use)
        except (TypeError, ValueError):       # no signature to read (a builtin): the call itself says
            signature = None
        if signature is not None and rows:
            signature.bind(rows[0][0], Path(home), process_env=False)
    except Exception as exc:
        raise LeftCoreUnknown(True, exc) from exc
    ruled_out = _left_core_ruled_out(Path(home))
    found: set[tuple[str, str]] = set()
    for row, plugin, label in rows:
        try:
            used = feature_in_use(row, Path(home), process_env=False)
        except Exception as exc:
            raise LeftCoreUnknown(False, exc) from exc
        if used and not ruled_out(row):
            found.add((plugin, label))
    return sorted(found)


def left_core_installs_as_written(home: Path, config: dict[str, Any]) -> list[tuple[str, str]]:
    """:func:`left_core_installs` of ``home`` as it will be once its ``config.yaml`` holds ``config`` (plain data, the
    file an apply is about to write), nothing written: Hermes is asked about a stand-in home, a folder of the same name
    whose every entry is a link to the entry of ``home`` but ``config.yaml``, which holds ``config``. Hermes' reading
    of a home takes the home's files only (:func:`left_core_installs`) and reads them anew at each question, and gives
    no reason with its answer (``feature_in_use`` answers yes or no, on 0.23.2, 1.0.6 and main): so a dry run and the
    choice of a member profile judge a feature the profile uses for more than one reason as the apply's check of the
    written file will (#738 point 3). Raises as :func:`left_core_installs` does, and ``OSError`` where the stand-in
    cannot be made."""
    import tempfile

    home = Path(home)
    with tempfile.TemporaryDirectory(prefix="dsp-as-written-") as folder:
        stand_in = Path(folder) / home.name
        stand_in.mkdir()
        with os.scandir(home) as entries:
            for entry in entries:
                if entry.name != "config.yaml":
                    os.symlink(home / entry.name, stand_in / entry.name)
        (stand_in / "config.yaml").write_text(_yaml_text(config), encoding="utf-8")
        return left_core_installs(stand_in)


def prepared_unreadable(home: Path, config: dict[str, Any]) -> list[tuple[Path, str]]:
    """:func:`home_unreadable` with ``config`` (plain data: ``config.yaml`` as the plugin's preparation is about to
    write it) in place of the file: what the apply's check of the written file will find (the class review of 4.2.6,
    executed on main: with 480 skills the preview passed and the written file held 1 037 values, which the apply's check
    refused). Counted from the YAML text :func:`_yaml_text` makes of it, which holds the same values as the file Hermes'
    writer makes."""
    return home_unreadable(Path(home), config_text=_yaml_text(config))


def _yaml_text(config: dict[str, Any]) -> str:
    """``config`` (plain data) as YAML text Hermes' loader (YAML 1.1) reads back as the same data: every string double
    quoted, so none reads as another type (``off``, ``y``, ``1:30`` are a bool and a number to YAML 1.1; the independent
    review of 4.2.6: the stand-in home's file read otherwise than the one the apply writes)."""
    style = "\""
    try:
        import io

        from ruamel.yaml import YAML
    except ImportError:
        import yaml  # type: ignore

        class _Dumper(yaml.SafeDumper):
            pass
        _Dumper.add_representer(str, lambda r, d: r.represent_scalar("tag:yaml.org,2002:str", d, style=style))
        return yaml.dump(config, Dumper=_Dumper, sort_keys=False, allow_unicode=True)
    out = io.StringIO()
    writer = YAML(typ="safe")
    writer.default_flow_style = False
    writer.representer.add_representer(str, lambda r, d: r.represent_scalar("tag:yaml.org,2002:str", d, style=style))
    writer.dump(config, out)
    return out.getvalue()


def _left_core_ruled_out(home: Path) -> Any:
    """``row -> bool``: whether Hermes' own records in ``home`` rule out that Hermes ever installs that left-core row's
    plugin there by itself, read as Hermes' installer decides before it installs
    (``hermes_cli/left_core_migration/migrate.py:_pending``, on 0.23.2 the module itself; every path that installs
    such a plugin goes through it). Ruled out, by the home's config.yaml as Hermes reads it (``_read_config``):

    * the plugin is marked installed (``_left_core_installed``: Hermes installs each such plugin into a home at most
      once, and a removal afterwards sticks);
    * Hermes' default installer recorded it (``_default_plugins_installed``: likewise; Hermes 0.23.2's installer does
      not read this record);
    * the home never ran the feature in Hermes' core (``_predates_split`` is false: the row has a ``left_at`` and the
      config is stamped at or above it without a record of core-era use, or it is a Hermes Labs row and the config is
      unstamped).

    Each holds once it holds: Hermes adds to the two records and never takes from them, raises the stamp and never
    lowers it, and records core-era use only while the stamp is below ``left_at``. A condition counts only where
    ``_pending``'s code refers to what it reads (``_marked`` with ``_INSTALLED_KEY`` or ``_DEFAULT_INSTALLED_KEY``,
    ``_predates_split``), so a Hermes whose installer decides another way rules nothing out; a name that is missing,
    a call that raises or answers other than ``True``/``False`` rules nothing out either (the finding stays). Not
    taken, because each changes without the home's config.yaml: the plugin's folder in the home (a finding of its own
    while it is there), a marker of a placed copy under ``cache/``, a recent failed install, a catalog that lacks the
    plugin, ``security.allow_lazy_installs``."""
    def nothing(_row: Any) -> bool:
        return False

    try:
        try:
            from hermes_cli.left_core_migration import migrate
        except ImportError:
            # 0.23.2: one module, no migrate in it; anywhere else the module has no _pending (nothing ruled out)
            import hermes_cli.left_core_migration as migrate      # type: ignore[no-redef]
        decides = frozenset(migrate._pending.__code__.co_names)
        marked, predates = migrate._marked, migrate._predates_split
        keys = []
        for name in ("_INSTALLED_KEY", "_DEFAULT_INSTALLED_KEY"):
            key = getattr(migrate, name, None)
            if "_marked" in decides and name in decides and isinstance(key, str):
                keys.append(key)
        stamped = "_predates_split" in decides
        config = migrate._read_config(home)
        if not isinstance(config, dict):
            return nothing
    except Exception:
        return nothing

    def ruled_out(row: Any) -> bool:
        try:
            if any(marked(config, key, row) is True for key in keys):
                return True
            return stamped and predates(home, row) is False
        except Exception:
            return False
    return ruled_out


def builtin_speech_providers() -> tuple[Optional[frozenset[str]], Optional[frozenset[str]]]:
    """Hermes' own speech-to-text and text-to-speech providers (``BUILTIN_STT_PROVIDERS``,
    ``BUILTIN_TTS_PROVIDERS``: under ``speech/`` on newer Hermes, ``tools/`` on 0.23.2); not on the published plugin
    API, read-only. None for a list it cannot read."""
    def frozen(names: Any) -> Optional[frozenset[str]]:
        try:
            return frozenset(str(n) for n in names)
        except TypeError:
            return None

    stt = tts = None
    try:
        from speech.transcription.settings import BUILTIN_STT_PROVIDERS
        stt = frozen(BUILTIN_STT_PROVIDERS)
    except ImportError:
        try:
            from tools.transcription_common import BUILTIN_STT_PROVIDERS as OLD_STT
            stt = frozen(OLD_STT)
        except Exception:
            stt = None
    except Exception:
        stt = None
    try:
        from speech.command_provider import BUILTIN_TTS_PROVIDERS
        tts = frozen(BUILTIN_TTS_PROVIDERS)
    except ImportError:
        try:
            from tools.tts_tool import BUILTIN_TTS_PROVIDERS as OLD_TTS
            tts = frozen(OLD_TTS)
        except Exception:
            tts = None
    except Exception:
        tts = None
    return stt, tts


def project_root() -> Optional[Path]:
    try:
        from hermes_cli.config import get_project_root
    except ImportError:
        return None
    try:
        return Path(get_project_root())
    except Exception:
        return None


def effective_gateway_config(home: os.PathLike | str) -> Any:
    """Hermes' own ``GatewayConfig`` for ``home`` (``gateway.config.load_gateway_config``). For the CLI only:
    the loader bridges configuration into the process environment, which the gateway process must not
    get from a plugin."""
    try:
        from gateway.config import load_gateway_config
    except ImportError as exc:
        raise HermesUnavailable(f"gateway.config.load_gateway_config: {exc}") from exc
    with home_override(home):
        return load_gateway_config()


# ── the running gateway ──────────────────────────────────────────────────────────────────────────────

def live_gateway_pid(home: os.PathLike | str) -> Optional[int]:
    """PID of the gateway that serves ``home`` (Hermes' verified liveness reader), or None."""
    try:
        from gateway.status import live_gateway_pid_for_home
    except ImportError as exc:
        raise HermesUnavailable(f"gateway.status.live_gateway_pid_for_home: {exc}") from exc
    try:
        pid = live_gateway_pid_for_home(Path(home))
    except Exception:
        return None
    return int(pid) if pid else None


def gateway_record(root: os.PathLike | str) -> Optional[dict[str, Any]]:
    """The running gateway's own record of the default home (``gateway_state.json``, Hermes' reader), or
    None when there is none or its process is gone. Carries ``served_profiles`` (the profiles routes may
    send to; empty when multiplexing is off) and ``multiplex_standalone_reason``."""
    try:
        from gateway.status import read_runtime_status, runtime_status_pid_is_live
    except ImportError:
        return None
    try:
        record = read_runtime_status(Path(root) / "gateway_state.json")
        if not isinstance(record, dict) or not runtime_status_pid_is_live(record):
            return None
        return record
    except Exception:
        return None


def process_environ(pid: int, keys: Iterable[str]) -> Optional[dict[str, str]]:
    """``keys`` from the environment of process ``pid`` (psutil), or None when it cannot be read."""
    try:
        import psutil  # type: ignore
    except ImportError:
        return None
    try:
        env = psutil.Process(int(pid)).environ()
    except Exception:
        return None
    return {k: str(env[k]) for k in keys if k in env}


def process_started_at(pid: int) -> Optional[float]:
    """Wall-clock start time of process ``pid`` (psutil, a Hermes dependency), or None when unknown."""
    try:
        import psutil  # type: ignore
    except ImportError:
        return None
    try:
        return float(psutil.Process(int(pid)).create_time())
    except Exception:
        return None


def now() -> float:
    return time.time()


# ── the running turn ─────────────────────────────────────────────────────────────────────────────────

def session_env(name: str) -> str:
    """One ``HERMES_SESSION_*`` value of the running turn (task-local; ``""`` when unbound)."""
    try:
        from gateway.session_context import get_session_env
    except ImportError:
        return ""
    try:
        return str(get_session_env(name, "") or "")
    except Exception:
        return ""


def secret(name: str) -> Optional[str]:
    """A credential of the current profile scope (``agent.secret_scope.get_secret``)."""
    try:
        from agent.secret_scope import get_secret
    except ImportError:
        return None
    try:
        value = get_secret(name)
    except Exception:
        return None
    return str(value) if value else None


# ── what Hermes will give a member turn (read-only; not on the published API, see the module) ─────

UNREGISTERED = " (not registered)"     # appended to a toolset name the resolver is to see as never registered


def effective_discord_toolsets(home: os.PathLike | str, config: Optional[dict[str, Any]] = None, *,
                               unregistered: Iterable[str] = ()) -> Optional[frozenset[str]]:
    """The Discord toolsets Hermes resolves for a turn routed to ``home``: its effective user config (managed
    overlay included, ``hermes_cli.config_effective.load_user_config_effective``, what the gateway reads for
    a routed turn) through Hermes' own resolver (``hermes_cli.tools_config._get_platform_tools``). ``config``: the
    profile's ``config.yaml`` as it is about to be written (plain data), taken the way Hermes loads the file
    (:func:`effective_config`) instead of the file on disk, so the configuration manager asks about what it writes
    before it lets anyone in. Neither name is on the published plugin API; there is no public way to ask "what would
    this profile's turn get", and the member-profile check must not guess it. Read-only; None when either is missing
    or fails (the check then relies on its own rules).

    ``unregistered``: toolset names to resolve as a process would that has not registered them (the plugin not
    loaded for the profile, or its tool failed to register), without touching the registry: each is replaced in the
    profile's Discord list by a name no toolset has (the name with :data:`UNREGISTERED` appended). Hermes reads a
    saved list as explicit only when it names a configurable or a registered plugin toolset; an unknown name in it
    resolves to no tool and is passed through as itself (``_get_platform_tools``: ``_composite_toolsets``,
    ``_merge_mcp_servers``), as the unregistered name would be. The stand-ins are left out of the answer."""
    try:
        from hermes_cli.config_effective import load_user_config_effective
        from hermes_cli.tools_config import _get_platform_tools
    except ImportError:
        return None
    stand_ins = {str(name): str(name) + UNREGISTERED for name in unregistered}
    try:
        with home_override(home):
            loaded = load_user_config_effective(config_path(home)) if config is None \
                else effective_config(copy.deepcopy(config))
            if loaded is None:
                return None
            if stand_ins:
                loaded = _with_stand_ins(loaded, stand_ins)
            resolved = {str(t) for t in _get_platform_tools(loaded, "discord")}
            return frozenset(resolved - set(stand_ins.values()))
    except Exception:
        return None


def _with_stand_ins(loaded: dict[str, Any], stand_ins: dict[str, str]) -> dict[str, Any]:
    """A copy of ``loaded`` whose ``platform_toolsets.discord`` list names each key of ``stand_ins`` by its value."""
    section = loaded.get("platform_toolsets")
    listed = section.get("discord") if isinstance(section, dict) else None
    if not isinstance(listed, list):
        return loaded
    out = dict(loaded)
    out["platform_toolsets"] = {**section, "discord": [stand_ins.get(str(n), n) for n in listed]}
    return out


def toolset_names() -> Optional[frozenset[str]]:
    """The toolsets Hermes knows that its resolver can turn on for a platform: every entry of its toolset table
    (``toolsets.TOOLSETS``) that is a toolset of its own (no ``includes``, no ``hermes-<platform>`` bundle, no
    session posture; the resolver never turns those on by name: ``hermes_cli/tools_config.py:
    _recover_platform_native_toolsets``, ``_configurable_subset_of``), and every plugin toolset as the resolver sees
    it (``hermes_cli.tools_config._get_plugin_toolset_keys``: the live registry, or the last launch's list while
    discovery runs). A configurable toolset the resolver turns on is one of the first (it resolves it through that
    table) or named in the saved list, which the plugin writes. Neither name is on the published plugin API, and
    there is no public list of what a profile's turn could get; read-only. None without Hermes or when either
    fails."""
    try:
        from hermes_cli.tools_config import _get_plugin_toolset_keys
        from toolsets import TOOLSETS
    except ImportError:
        return None
    try:
        own = {str(name) for name, spec in TOOLSETS.items()
               if isinstance(spec, dict) and not spec.get("includes") and not spec.get("posture")
               and not str(name).startswith("hermes-")}
        return frozenset(own | {str(key) for key in _get_plugin_toolset_keys()})
    except Exception:
        return None


def effective_config(config: dict[str, Any]) -> Optional[dict[str, Any]]:
    """``config`` (a profile's ``config.yaml`` as plain data, as written) the way Hermes loads it for a routed turn:
    ``${VAR}`` references expanded, the administrator's managed overlay applied over every leaf, root model keys
    moved under ``model`` (``hermes_cli.config_effective._effective``, the pipeline of ``load_user_config_effective``
    that the gateway reads a routed profile with, ``gateway/run.py:_load_gateway_config``, applied to data in memory:
    without reading the file again, its last-good recovery or the backup it writes). Not on the published plugin
    API, and there is no public way to ask what Hermes makes of a profile's file; read-only. None without Hermes or
    when it fails. Values stay in memory: callers show paths only."""
    try:
        from hermes_cli.config_effective import _effective
    except ImportError:
        return None
    try:
        out = _effective(dict(config))
        return to_plain(out) if isinstance(out, dict) else None
    except Exception:
        return None


def managed_env_values() -> Optional[dict[str, str]]:
    """The administrator's managed ``.env`` (``hermes_cli.managed_scope.load_managed_env``: ``HERMES_MANAGED_DIR`` or
    ``/etc/hermes``), which Hermes lays over every profile's secret scope, the member profile's included
    (``agent.secret_scope.build_profile_secret_scope``). Not on the published plugin API; read-only. ``{}`` without
    Hermes or a managed scope; None when it cannot be read. Values stay in memory: callers show names only."""
    try:
        from hermes_cli.managed_scope import load_managed_env
    except ImportError:
        return {}
    try:
        return {str(k): str(v) for k, v in (load_managed_env() or {}).items()}
    except Exception:
        return None


def skill_names(home: os.PathLike | str) -> Optional[frozenset[str]]:
    """The names of every skill Hermes finds for the profile whose home is ``home``, disabled ones included: what a
    member could load by typing ``/<skill>`` unless the profile disables it for Discord. The names Hermes' catalog
    loads them by (``tools.skills_tool.find_all_skills(skip_disabled=True)``) and the ``name:`` of every
    ``SKILL.md`` under its skill folders (``skill_search_dirs``, ``tools.skill_usage.read_skill_name``: the name
    the gateway's disabled check compares, also for a duplicate the catalog names by path); all on the published
    plugin API. None when it cannot be asked, and without asking where a folder it would walk is beyond what the check
    looks at (:func:`skill_roots_unreadable`: Hermes' finder and the plugin's own walk would take without a bound)."""
    try:
        from tools.skill_usage import read_skill_name
        from tools.skills_tool import find_all_skills, skill_search_dirs
    except ImportError:
        return None
    if skill_roots_unreadable(Path(home)):
        return None
    try:
        with home_override(home):
            names = {str(s["name"]) for s in find_all_skills(skip_disabled=True) if s.get("name")}
            roots, _active = skill_search_dirs()
            for _tier, folder in roots:
                for skill_md in sorted(Path(folder).rglob("SKILL.md")):
                    names.add(str(read_skill_name(skill_md, skill_md.parent.name)))
        return frozenset(n for n in names if n)
    except Exception:
        return None


def bundles_dir(home: os.PathLike | str) -> Path:
    """The folder Hermes reads skill bundles from for the profile whose home is ``home``: ``HERMES_BUNDLES_DIR`` of
    this process when set, else ``<home>/skill-bundles`` (``agent/skill_bundles.py:_bundles_dir``; the module is not
    on the published plugin API, so its rule is mirrored here)."""
    override = os.environ.get("HERMES_BUNDLES_DIR", "").strip()
    return Path(override).expanduser() if override else Path(home) / "skill-bundles"


def bundle_names(home: os.PathLike | str) -> Optional[frozenset[str]]:
    """The names a member could type as ``/<bundle>`` in the profile whose home is ``home``: every ``*.yaml`` and
    ``*.yml`` in :func:`bundles_dir`, under its ``name:`` and its file stem (Hermes slugifies the name, falling back
    to the stem). Read with ``hermes_yaml.safe_load`` (published plugin API). ``frozenset()`` without the folder;
    None when a file cannot be read or parsed (the caller fails closed)."""
    folder = bundles_dir(home)
    try:
        if not stat.S_ISDIR(os.stat(folder).st_mode):
            return frozenset()
    except (FileNotFoundError, NotADirectoryError):
        return frozenset()
    except OSError:
        return None
    try:
        from hermes_yaml import safe_load
    except ImportError:
        import yaml  # type: ignore

        safe_load = yaml.safe_load
    names: set[str] = set()
    try:
        for path in sorted(list(folder.glob("*.yaml")) + list(folder.glob("*.yml"))):
            names.add(path.stem)
            # the text Hermes' reader parses (``agent/skill_bundles.py``: UTF-8, a byte order mark dropped); one it
            # reads two ways, or nested deeper than its loader takes, cannot be listed
            text = _hermes_text(read_small(path))
            if text is None or _yaml_shape(text) in _NOT_LOADED:
                return None
            data = safe_load(text)
            if isinstance(data, dict) and str(data.get("name") or "").strip():
                names.add(str(data["name"]).strip())
    except Exception:
        return None
    return frozenset(n for n in names if n)


def reference_kinds(text: str) -> Optional[list[str]]:
    """The kinds of the ``@`` references Hermes would expand in ``text`` (``agent.context_references``, on the
    published plugin API: ``file``, ``folder``, ``diff``, ``staged``, ``git``, ``url`` and plugins' prefixes);
    None when it cannot be asked."""
    try:
        from agent.context_references import parse_context_references
    except ImportError:
        return None
    try:
        return [str(ref.kind) for ref in parse_context_references(str(text or ""))]
    except Exception:
        return None


def tag_safe_display_name(name: Any) -> Optional[str]:
    """``name`` as Hermes puts a sender's display name into a shared session's ``[name]`` label
    (``gateway.platforms.helpers.tag_safe_display_name``, on the published plugin API: one line, shortened, ``[``,
    ``]`` and ``|`` dropped); None when it cannot be asked."""
    try:
        from gateway.platforms.helpers import tag_safe_display_name as _tag_safe
    except ImportError:
        return None
    try:
        return str(_tag_safe(name))
    except Exception:
        return None


def dotenv_values(home: os.PathLike | str, name: str = ".env") -> Optional[dict[str, str]]:
    """The names ``<home>/.env`` assigns, with their values, as Hermes reads the file into the profile's secret
    scope (``agent.secret_scope.load_env_file``, on the published plugin API). Only Hermes' reader opens the file;
    the plugin looks at nothing but its type, size and access (``os.stat``, ``os.access``). ``{}`` without the file;
    None when it exists but cannot be read: no regular file (a folder, a FIFO), larger than
    :data:`SMALL_FILE_LIMIT`, not readable by this process, or Hermes' reader missing or failing (a check then
    fails, as for any file of the home it cannot read). Values stay in memory: callers show names only.

    Hermes' reader answers ``{}`` when its own read fails, as for a file without assignments (the header of
    comments Hermes writes into a new profile's ``.env`` is one). That answer is taken as it is: it is what Hermes
    loads into the profile's scope from this file at that moment, which is what the check asks. A read that fails
    once after ``os.access`` passed is seen by the next check. ``name``: ``.op.env``, the layer Hermes reads beside
    it."""
    path = Path(home) / name
    try:
        info = os.stat(path)               # a symbolic link to a file is followed, as Hermes' reader does
    except (FileNotFoundError, NotADirectoryError):
        return {}
    except OSError:                        # a folder above it this process may not search
        return None
    if not stat.S_ISREG(info.st_mode) or info.st_size > SMALL_FILE_LIMIT or not os.access(path, os.R_OK):
        return None                        # Hermes' reader answers {} for a file it cannot open: not "nothing set"
    try:
        from agent.secret_scope import load_env_file
    except ImportError:
        return None
    try:
        return {str(k): str(v) for k, v in (load_env_file(path) or {}).items()}
    except Exception:
        return None


def dotenv_loaded_values(home: os.PathLike | str, name: str = ".env") -> Optional[dict[str, str]]:
    """The names ``<home>/.env`` assigns, with their values as written, as Hermes' loader of the process environment
    reads the file (``hermes_cli.env_loader._parse_dotenv_file``, not on the published plugin API, read-only: what
    ``load_hermes_dotenv`` publishes into the environment of a process that runs in the profile, and what
    ``resolve_home_dotenv`` reads for a home). On Hermes 0.23.2 that is python-dotenv's parser, and the secret scope's
    reader (:func:`dotenv_values`) is another: ``'DISCORD_BOT_TOKEN'=x``, ``export<TAB>DISCORD_BOT_TOKEN=x`` and a
    file with two byte order marks set ``DISCORD_BOT_TOKEN`` for the loader and another name for the secret scope
    (executed; from 1.0.4 on both read through one tokenizer). The check takes the findings of both readings. ``{}``
    without the file, and without Hermes (the plugin's unit tests); None where it exists but cannot be read, as for
    :func:`dotenv_values`, or Hermes' loader is missing or fails. ``name`` as for :func:`dotenv_values`."""
    path = Path(home) / name
    try:
        info = os.stat(path)
    except (FileNotFoundError, NotADirectoryError):
        return {}
    except OSError:
        return None
    if not stat.S_ISREG(info.st_mode) or info.st_size > SMALL_FILE_LIMIT or not os.access(path, os.R_OK):
        return None
    try:
        from hermes_cli.env_loader import _parse_dotenv_file
    except ModuleNotFoundError as exc:
        # only the module itself missing means no such loader (the plugin's unit tests); a Hermes whose loader lacks
        # the name cannot say what it loads
        return {} if exc.name in ("hermes_cli", "hermes_cli.env_loader") else None
    except ImportError:
        return None
    try:
        return {str(k): str(v) for k, v in _parse_dotenv_file(path) if v is not None}
    except Exception:
        return None


# The most a check reads of one small file of a profile's home (the working directory's HEAD, gateway.json,
# cron/jobs.json, a platform plugin's manifest, a skill bundle), and the largest .env it lets Hermes' reader read: a
# larger one counts as unreadable.
SMALL_FILE_LIMIT = 1 << 20


def read_small(path: os.PathLike | str, limit: Optional[int] = None) -> bytes:
    """The bytes of the regular file ``path`` (a symbolic link to one is followed), at most ``limit`` (default
    :data:`SMALL_FILE_LIMIT`). Raises ``FileNotFoundError`` (or ``NotADirectoryError``) when it is not there, another
    ``OSError`` when it is no regular file (a folder, a FIFO, a device) or cannot be read, ``ValueError`` when it is
    larger. Opened without blocking, so a FIFO in its place cannot stall the caller. A check turns each of these into
    a finding, never into an error that ends a run."""
    limit = SMALL_FILE_LIMIT if limit is None else limit
    fd = os.open(os.fspath(path), os.O_RDONLY | getattr(os, "O_BINARY", 0) | getattr(os, "O_NONBLOCK", 0))
    try:
        if not stat.S_ISREG(os.fstat(fd).st_mode):
            raise OSError(errno.EINVAL, "not a regular file", os.fspath(path))
        chunks: list[bytes] = []
        size = 0
        while size <= limit:
            chunk = os.read(fd, min(1 << 16, limit + 1 - size))
            if not chunk:
                break
            chunks.append(chunk)
            size += len(chunk)
        if size > limit:
            raise ValueError(f"{os.fspath(path)} is larger than {limit} bytes")
        return b"".join(chunks)
    finally:
        os.close(fd)


def env_classification() -> tuple[dict[str, str], dict[str, str]]:
    """Hermes' own classification of .env names: ``(name -> category, TERMINAL_* name -> terminal: key)`` from
    ``hermes_cli.config.OPTIONAL_ENV_VARS`` and ``TERMINAL_CONFIG_ENV_MAP`` (``hermes_cli.config`` is on the
    published plugin API); empty without Hermes."""
    try:
        from hermes_cli.config import OPTIONAL_ENV_VARS, TERMINAL_CONFIG_ENV_MAP
    except ImportError:
        return {}, {}
    try:
        categories = {str(k): str((v or {}).get("category") or "") for k, v in OPTIONAL_ENV_VARS.items()
                      if isinstance(v, dict)}
        terminal = {str(env): str(key) for key, env in TERMINAL_CONFIG_ENV_MAP.items()}
        return categories, terminal
    except Exception:
        return {}, {}


# ── read-only capability probe (not on the published API, see the module) ──────────────────────────

def route_capabilities() -> tuple[frozenset[str], bool]:
    """``(ProfileRoute field names, routes follow config.yaml)``. ``gateway.profile_routing`` is not on the
    published plugin API; this reads the dataclass's field list and one module flag, nothing else, so the
    plugin uses a route field (``history_backfill``, NousResearch/hermes-agent#155908 ask 1) and live route
    reloading (ask 2, announced by ``ROUTES_FOLLOW_CONFIG = True`` in that module) as soon as Hermes has
    them, without a version comparison. Any failure reads as 'neither'."""
    try:
        import dataclasses

        from gateway import profile_routing
        fields = frozenset(f.name for f in dataclasses.fields(profile_routing.ProfileRoute))
        return fields, getattr(profile_routing, "ROUTES_FOLLOW_CONFIG", False) is True
    except Exception:
        return frozenset(), False


def ships_file(*parts: str) -> bool:
    """Whether the Hermes checkout ships the file ``parts`` (relative to its project root). A probe for a
    behaviour that has no configuration key; nothing is imported."""
    root = project_root()
    return bool(root) and root.joinpath(*parts).is_file()


def ships_plugin_file(*parts: str) -> bool:
    """:func:`ships_file` for a file of a plugin Hermes ships: ``parts`` relative to its bundled plugins folder where
    Hermes finds it (:func:`bundled_plugins_dir`, ``HERMES_BUNDLED_PLUGINS`` included)."""
    plugins = bundled_plugins_dir()
    return plugins is not None and plugins.joinpath(*parts).is_file()


# ── the settings page (dashboard backend) ────────────────────────────────────────────────────────────

class SettingsNotStored(ConfigNotWritable):
    """The plugin's settings were written but do not read back as written (someone wrote in between)."""


def set_plugin_settings(home: os.PathLike | str, values: dict[str, Any]) -> list[str]:
    """Set ``plugins.entries.ctx_discord_policy.settings.<key>`` of ``home``'s ``config.yaml`` to ``values`` and
    nothing else: read as written (:func:`read_config_raw`, refuses an unreadable or broken file), changed in
    memory, replaced atomically (:func:`write_config_raw`, refuses a managed install), read back and compared.
    Returns the keys whose value changed. The caller holds the plugin's configuration lock."""
    document = read_config_raw(home)
    node: Any = document
    for key in ("plugins", "entries", PLUGIN, "settings"):
        child = node.get(key) if isinstance(node, dict) else None
        if child is None:
            node[key] = {}
            child = node[key]
        if not isinstance(child, dict):
            raise ConfigNotWritable(f"{config_path(home)}: {key} is not a mapping; fix config.yaml first")
        node = child
    changed = sorted(k for k, v in values.items() if k not in node or to_plain(node[k], distinct=False) != v)
    if not changed:
        return []
    for key in changed:
        node[key] = values[key]
    write_config_raw(home, document)
    after = read_config_raw(home)
    stored = (((after.get("plugins") or {}).get("entries") or {}).get(PLUGIN) or {}).get("settings") or {}
    wrong = sorted(k for k in values if to_plain(stored.get(k), distinct=False) != values[k])
    if wrong:
        raise SettingsNotStored(f"{config_path(home)}: {', '.join(wrong)} did not read back as written")
    return changed


def broadcast_settings_changed(written: Iterable[str]) -> None:
    """``plugin.ctx_discord_policy.settings.changed`` to every connected client, as Hermes' own settings form
    sends it (``hermes_cli.plugin_events.broadcast_plugin_event``); a process without a gateway drops it."""
    try:
        from hermes_cli.plugin_events import broadcast_plugin_event
    except ImportError:
        return
    with contextlib.suppress(Exception):
        broadcast_plugin_event(PLUGIN, "settings.changed", {"written": sorted(written)})


def dashboard_public_url() -> str:
    """The dashboard's public URL as the operator declared it (``HERMES_DASHBOARD_PUBLIC_URL``, else
    ``dashboard.public_url`` of the active profile), or ``""``. For the settings page's origin check of a
    browser without Fetch Metadata."""
    value = os.environ.get("HERMES_DASHBOARD_PUBLIC_URL", "").strip()
    if value:
        return value
    try:
        config = read_config_plain(current_home(), distinct=False) or {}
    except HermesUnavailable:
        return ""
    section = config.get("dashboard") if isinstance(config.get("dashboard"), dict) else {}
    url = section.get("public_url")
    return url.strip() if isinstance(url, str) else ""
