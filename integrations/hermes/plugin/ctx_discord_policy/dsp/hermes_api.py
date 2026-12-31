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
``tui_gateway.launch_profile_policy.owner_secret_scope`` (:func:`env_values`: a profile's own environment) and
``gateway.bridged_env.BRIDGED_ENV_MARKER_PREFIX`` with ``gateway.bridged_env.bridged_env_digest``
(:func:`exported_from_config`: which of it Hermes wrote there from config.yaml),
``hermes_cli.managed_scope.get_managed_dir`` and ``hermes_cli.managed_scope._DEFAULT_MANAGED_DIR`` (:func:`managed_folder`:
where the administrator's files are), ``gateway.run_sessions_only.running_gateway_is_sessions_only`` (:func:`serves_no_bot`),
``gateway.run.load_gateway_config_for_runner``, ``gateway.run._profile_runtime_scope`` and
``plugins.platforms.discord.adapter.DiscordAdapter`` (:func:`who_gets_in`, in a process of its own: whom Hermes lets in by a
configuration that is not written yet), ``tui_gateway.launch_profile_policy.capture_launch_env``,
``hermes_cli.env_loader.has_nonblank_dotenv_value``, ``hermes_cli.env_loader.get_secret_source_values`` and
``gateway.config_loader.bridged_allow_all_users`` (:func:`held`: what the running gateway goes by there),
``hermes_cli.env_loader._parse_dotenv_file`` (:func:`dotenv_loaded_values`, :func:`dotenv_readings`: a profile's .env as the
loader of a process's environment reads it),
``hermes_cli.plugins._resolve_hook_callback_timeout`` (:func:`hook_wait`: how long Hermes waits for a hook),
``agent.agent_runtime_helpers.strip_think_blocks`` (:func:`visible_text`: what of a model's text Hermes sends),
``hermes_cli.plugins.discover_plugins`` and ``hermes_cli.plugins.get_plugin_manager`` (:func:`load_plugins`: loads a
profile's plugins, which Hermes' gateway does with the same call),
``gateway.profile_routing`` (:func:`route_capabilities`: which route fields Hermes knows), and
``speech.transcription.settings.BUILTIN_STT_PROVIDERS``, ``speech.command_provider.BUILTIN_TTS_PROVIDERS``,
``tools.transcription_common.BUILTIN_STT_PROVIDERS`` and ``tools.tts_tool.BUILTIN_TTS_PROVIDERS``
(:func:`builtin_speech_providers`: Hermes' own speech providers), and ``hermes_cli.left_core_migration.LEFT_CORE``,
``hermes_cli.left_core_migration.feature_in_use`` (:func:`left_core_installs`, :func:`left_core_platforms`,
:func:`platform_env_names`: the features that left Hermes' core,
which Hermes installs into a home that uses one, and the platforms among them), and
``hermes_cli.left_core_migration.migrate`` (on 0.23.2 the module above: its ``_read_config``, ``_marked``,
``_predates_split``, ``_INSTALLED_KEY``, ``_DEFAULT_INSTALLED_KEY`` and the names ``_pending``'s code refers to;
:func:`_left_core_ruled_out`: the records Hermes' installer reads before it installs), and
``hermes_cli.fallback_config.get_fallback_chain`` and
``hermes_cli.runtime_provider_custom.named_custom_provider_config_path`` (:func:`fallback_providers`,
:func:`names_own_endpoint`: which model routes a profile's configuration has beside its main provider). One writes:
``hermes_cli.config_backups.backup_config`` with ``hermes_cli.config_backups.list_config_backups``
(:func:`keep_good_copy`: the good copy of a member profile's file the plugin wrote, which Hermes writes itself of a
file it parses as the active home and falls back to when the file breaks; nothing else of Hermes' backups is
touched).

Nothing here assigns to a Hermes object or wraps a Hermes function. Private names of Hermes are read only where
listed above (of ``_pending`` only the names its code refers to, :func:`_left_core_ruled_out`; it is never called).
"""

from __future__ import annotations

import bisect
import codecs
import contextlib
import copy
import dataclasses
import errno
import functools
import itertools
import json
import os
import platform
import re
import shutil
import stat
import sys
import time
from dataclasses import dataclass
from datetime import datetime, timezone
from pathlib import Path
from typing import Any, Container, Iterable, Iterator, Mapping, Optional

from .plain import plain_key, same

PLUGIN = "ctx_discord_policy"
# Hermes' profile id rule (``hermes_constants`` / ``hermes_cli.profiles``), mirrored so the plugin can
# compute a profile's home without the private profiles module. ``default`` is the root home.
PROFILE_ID = re.compile(r"[a-z0-9][a-z0-9_-]{0,63}")


class HermesUnavailable(RuntimeError):
    """A Hermes name the plugin needs is missing (another Hermes version) or failed."""


class ConfigNotWritable(RuntimeError):
    """The Hermes configuration may not or could not be read or written. Hermes' writer can raise once it has replaced the
    file: whether anything was changed the file itself says (``apply._as_it_was``)."""


# ── one check, one look ──────────────────────────────────────────────────────────────────────────────

_LOOKS: Optional[dict[tuple[str, ...], Any]] = None


@contextlib.contextmanager
def looking_once() -> Iterator[None]:
    """Within the block what :func:`once` marks is asked for once: the look at a home (:func:`home_unreadable`), the list of
    its skills (:func:`skill_names`), what Hermes ships. One check asks for each up to five times, and with thousands of skills
    nothing else takes as long. For the checker's process (``dsp.managed.examine``), where a change meanwhile is seen by the
    next check."""
    global _LOOKS
    _LOOKS = {}
    try:
        yield
    finally:
        _LOOKS = None


def once(look: Any) -> Any:
    @functools.wraps(look)
    def taken(*args: Any, **options: Any) -> Any:
        if _LOOKS is None or options:
            return look(*args, **options)
        key = (look.__name__, *map(str, args))
        if key not in _LOOKS:
            _LOOKS[key] = look(*args)
        return _LOOKS[key]

    return taken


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


def load_plugins(home: os.PathLike | str) -> bool:
    """The plugins of the profile at ``home`` are loaded in this process, as Hermes loads them for the first message there
    (``hermes_cli.plugins.discover_plugins``: does nothing where they are); whether this plugin's copy is among them. Where
    Hermes looked for them before and did not find it, as the profile had no configuration then, it looks once more."""
    try:
        from hermes_cli.plugins import discover_plugins, get_plugin_manager
    except ImportError as exc:
        raise HermesUnavailable(f"hermes_cli.plugins.discover_plugins: {exc}") from exc

    def there() -> bool:
        return any(p.get("name") == PLUGIN and p.get("enabled") and not p.get("error")
                   for p in get_plugin_manager().list_plugins())

    with home_override(home):
        discover_plugins()
        if not there():
            discover_plugins(force=True)
        return there()


# ── configuration ────────────────────────────────────────────────────────────────────────────────────

def config_path(home: os.PathLike | str) -> Path:
    return Path(home) / "config.yaml"


def managed_system() -> Optional[str]:
    """Name of the package manager that owns this Hermes, or None (configuration writable). Hermes reads the marker of this
    process's home for it (:data:`MANAGED_MARKER`), which is looked at first (:func:`_refuse_what_waits`)."""
    try:
        from hermes_cli import config as hc
    except ImportError as exc:
        raise HermesUnavailable(f"hermes_cli.config: {exc}") from exc
    home = current_home()
    _refuse_what_waits(home, [home / MANAGED_MARKER])
    if not hc.is_managed():
        return None
    with contextlib.suppress(Exception):
        from hermes_constants import get_managed_system
        return str(get_managed_system() or "a package manager")
    return "a package manager"


def read_config_raw(home: os.PathLike | str) -> dict[str, Any]:
    """``config.yaml`` of ``home`` exactly as written (comment-preserving document, no defaults); ``{}`` when
    the file does not exist. Raises ``ConfigNotWritable`` when it exists but cannot be read or parsed, and before Hermes is
    asked where its read would wait (:func:`_refuse_what_waits`)."""
    _refuse_what_waits(home)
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
    _refuse_what_waits(home)
    try:
        with home_override(home):
            atomic_config_replace(path, document)
    except Exception as exc:
        raise ConfigNotWritable(f"{path}: {exc}") from exc
    with contextlib.suppress(OSError):
        path.chmod(0o600)


# What Hermes opens of a home when it reads or writes the home's configuration for the plugin: the file; the marker of a
# package manager (``hermes_constants.get_managed_system``: ``exists()``, then read whole; on the first load of a home's
# configuration and at every write; 0.23.2, 1.0.6 to 1.0.8 and main); and the newest copy of the file of each reason
# (:func:`_copies_read`).
MANAGED_MARKER = ".managed"


def _refuse_what_waits(home: os.PathLike | str, paths: Optional[list[Path]] = None) -> None:
    """Raise ``ConfigNotWritable`` where a file Hermes is about to open for :func:`read_config_raw` or
    :func:`write_config_raw` (or one of ``paths`` of ``home``) is a FIFO or a device, leads into :data:`_VIRTUAL_ROOTS` from a home outside (``/dev/shm`` holds
    files as any other folder does; a folder or a socket in its place fails Hermes' open at once), or is
    larger than all Hermes may read whole of a member profile's home (:data:`HOME_READ_BYTES`): Hermes opens it as it is
    and reads it whole, and that would wait, not end or not fit, with the plugin's configuration lock held. The
    member-profile check looks at its home before that, more closely (:func:`home_unreadable`); an operators' profile, the
    profiles a ``release`` gives back, the withdrawal's timer and the default profile's file have no other look."""
    home = Path(home)
    inside = _virtual(home)
    if paths is None:
        # any number of entries: this is no look at the home, and the default profile's has what it has
        paths = [config_path(home), home / MANAGED_MARKER, *_copies_read(home, _Budget(sys.maxsize))]
    for path in paths:
        try:
            info = os.stat(path)
        except OSError:
            continue                      # not there, or nothing that opens: Hermes' own error says so
        what = _kind(info.st_mode)
        if what in ("a folder", "a socket"):
            continue
        if what is None and not inside and _virtual(path) and not os.path.realpath(path).startswith("/dev/shm/"):
            what = VIRTUAL
        if what:
            raise ConfigNotWritable(f"{shown(path)} is {what}, not a regular file: Hermes would wait on it when it reads "
                                    "the profile's configuration; make it a regular file or remove it")
        if info.st_size > HOME_READ_BYTES:
            raise ConfigNotWritable(f"{shown(path)} is larger than {HOME_READ_BYTES} bytes: Hermes would read it whole when "
                                    "it reads the profile's configuration; make it smaller or remove it")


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
                copied = read_small(newest[0])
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
    Hermes' readers read it two ways, or, with ``nested``, it is beyond what the check has Hermes' loader parse:
    :func:`_yaml_shape`; Hermes' own catalog is read without that look, as Hermes reads it)."""
    try:
        try:
            from hermes_yaml import safe_load
        except ImportError:
            import yaml  # type: ignore

            safe_load = yaml.safe_load
        text = _hermes_text(data)
        if text is None or (nested and _yaml_shape(text) is not None):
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
    mapping that read as one (used by checks that must treat every such case as 'not configured';
    :func:`config_read_problem` says which case it is). A reader of the default profile's own file passes
    ``distinct=False``: it takes such a file as before. So do two readers of a member profile's own file, where that is
    the closed side: ``hooks.holds_stream``, which would let the profile's answers stream past the filter if it read
    nothing, and ``tools._named_for_discord``; the check refuses the profile whatever they answer."""
    return _read_plain(home, distinct)[0]


def config_is_empty(home: os.PathLike | str) -> bool:
    """Whether ``config.yaml`` of ``home`` is not there, or holds nothing but comments: it reads as no mapping
    (:func:`read_yaml_cached` answers None), and nothing about it is unknown."""
    try:
        text = read_small(config_path(home), limit=_WHOLE_FILE).decode("utf-8-sig")
    except (FileNotFoundError, NotADirectoryError):
        return True
    except (OSError, ValueError):
        return False
    return all(not line.strip() or line.lstrip().startswith("#") for line in text.splitlines())


MISSING_CONFIG = "missing"


def config_read_problem(home: os.PathLike | str) -> Optional[str]:
    """Why :func:`read_config_plain` answers None for a member profile's ``config.yaml``: :data:`MISSING_CONFIG`, or the
    reader's own words (Hermes' reader refuses the file, or the plain copy the check compares cannot hold it: two keys
    that read as one, more values than it copies); None where it reads."""
    return _read_plain(home, True)[1]


def _read_plain(home: os.PathLike | str, distinct: bool) -> tuple[Optional[dict[str, Any]], Optional[str]]:
    path = config_path(home)
    try:
        if not path.is_file():
            return None, MISSING_CONFIG
    except OSError as exc:                # it cannot be looked at: unreadable
        return None, shown(exc)
    try:
        data = read_config_raw(home)
        return (to_plain(data, distinct=distinct), None) if isinstance(data, dict) else (None, "it holds no mapping")
    except (ConfigNotWritable, HermesUnavailable, ValueError) as exc:
        return None, shown(exc)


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
    what reads back passes ``distinct=False``). A key that is no text in the document is its text marked
    (``plain.NotText``, :func:`plain.plain_key`). Without recursion, so a deep document cannot end it either."""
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
            target[plain_key(key)] = copied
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
    the default profile's own readers pass ``distinct=False``). With ``limit`` also None where the document is beyond what
    the check has Hermes' loader parse (:func:`_yaml_shape`); without (the default profile's file, which the bot runs by)
    only where it is nested too deep. Read without blocking (:func:`read_small`), so a FIFO put
    in its place after the signature was taken cannot stall the caller. For hot paths (hooks)."""
    path = Path(path)
    try:
        st = path.stat()
    except OSError:
        return None
    if limit is not None and st.st_size > limit:
        return None
    signature = (st.st_mtime_ns, st.st_ctime_ns, st.st_size, st.st_ino)
    kept = f"{path}\0{distinct}\0{limit is None}"        # a document beyond the look's bounds is one only without a limit
    cached = _YAML_CACHE.get(kept)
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
        beyond = _yaml_shape(text) if text is not None else TWO_WAYS
        data = safe_load(text) if beyond is None or (limit is None and beyond not in (TOO_NESTED, TWO_WAYS)) else None
        value = to_plain(data, distinct=distinct) if isinstance(data, dict) else None
    except Exception:
        value = None
    _YAML_CACHE[kept] = (signature, value)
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


def env_values(home: os.PathLike | str, keys: Iterable[str]) -> dict[str, str]:
    """The ``keys`` the operator set for the profile at ``home``: in its ``.env`` (with the secret sources and the
    administrator's managed ``.env`` Hermes lays over it) and, for the profile this process runs as, in the environment the
    process was started with. That is the mapping Hermes binds around the profile's own work
    (``tui_gateway.launch_profile_policy.owner_secret_scope``, not on the published plugin API, read-only; without it the
    files alone, ``agent.secret_scope.build_profile_secret_scope``, which is), less what Hermes put there itself
    (:func:`exported_from_config`).

    Asked for by ``home`` and never by the scope of the caller: a gateway that serves several profiles refuses to read such
    a name outside a profile's scope (``agent.secret_scope.UnscopedSecretError``). The plugin's own threads have none, and
    a hook runs in the scope of the profile the message was routed to."""
    try:
        from agent.secret_scope import build_profile_secret_scope
    except ImportError as exc:
        raise HermesUnavailable(f"agent.secret_scope.build_profile_secret_scope: {exc}") from exc
    files = build_profile_secret_scope(Path(home))
    try:
        from tui_gateway.launch_profile_policy import owner_secret_scope

        found = owner_secret_scope(Path(home))
    except Exception:
        found = files
    return {key: str(found[key]) for key in keys
            if found.get(key) is not None and (key in files or not exported_from_config(key, found))}


def env_value(home: os.PathLike | str, key: str) -> Optional[str]:
    """One of :func:`env_values`."""
    return env_values(home, (key,)).get(key)


def exported_from_config(name: str, env: Mapping[str, str]) -> bool:
    """Whether Hermes wrote ``name`` into ``env`` itself, from the bot profile's config.yaml: its loader exports
    ``discord.allowed_roles`` as ``DISCORD_ALLOWED_ROLES`` (and the other gates likewise) and puts a marker beside each
    (``gateway.bridged_env``, not on the published plugin API, read-only). Such a value is no setting of its own: it follows
    config.yaml as Hermes loads it (:func:`as_loaded` says what that is now), and stays for a while when the key is gone."""
    try:
        from gateway.bridged_env import BRIDGED_ENV_MARKER_PREFIX, bridged_env_digest
    except ImportError:
        return False
    marker = env.get(BRIDGED_ENV_MARKER_PREFIX + name)
    return marker is not None and bridged_env_digest(env.get(name)) == marker


ALONE, UNSCOPED, SCOPED = "alone", "unscoped", "scoped"


@dataclass(frozen=True)
class Held:
    """What a gateway that runs can read of who gets in, beside the files. ``how`` its Discord adapter reads: a gateway of one
    profile (:data:`ALONE`) the environment of its process, into which it takes ``.env`` at each turn; one of several, as it
    connects the bot when it starts, that environment too, and never ``.env`` again (:data:`UNSCOPED`); once it connected the
    bot anew, a copy of its own, over which it lays ``.env`` when config.yaml changes, and in which stays what ``.env`` no
    longer says (:data:`SCOPED`). ``dotenv``: the gates of ``environment`` that count before config.yaml's (from ``.env`` or a
    secret source; every one of a copy), ``gates``: the others. What Hermes wrote there from config.yaml is left out: that
    follows the file."""
    how: str
    environment: dict[str, str]
    dotenv: dict[str, str]
    gates: dict[str, str]


def bound_scope() -> Optional[Mapping[str, str]]:
    """The profile's environment Hermes bound where this is called, None without one."""
    try:
        from agent.secret_scope import current_secret_scope
    except ImportError:
        return None
    return current_secret_scope()


def held(home: os.PathLike | str, bound: Optional[Mapping[str, str]]) -> list[Held]:
    """Every :class:`Held` of this process, a gateway whose bot profile is ``home``: what its adapter reads now (``bound``: the
    copy its connection has, None without one), and what it reads once it is connected anew. Raises ``HermesUnavailable``
    where Hermes does not say."""
    try:
        from agent.secret_scope import is_multiplex_active
        from gateway.config_loader import bridged_allow_all_users
        from hermes_cli.env_loader import get_secret_source_values, has_nonblank_dotenv_value
        from tui_gateway.launch_profile_policy import capture_launch_env
    except ImportError as exc:
        raise HermesUnavailable(f"Hermes does not say what the running gateway goes by ({exc})") from exc
    # allow_all_users has no marker: while it is Hermes' own, or once Hermes took it out again, it is none of the operator's
    granted = bridged_allow_all_users() is not None or "GATEWAY_ALLOW_ALL_USERS" not in os.environ

    def own(environment: Mapping[str, str]) -> dict[str, str]:
        return {name: str(value) for name, value in environment.items() if is_gate(name)
                and not exported_from_config(name, environment) and not (granted and name == "GATEWAY_ALLOW_ALL_USERS")}

    process, supplied = dict(os.environ), get_secret_source_values(Path(home))
    dotenv = {name: value for name, value in own(process).items() if name in supplied or has_nonblank_dotenv_value(name)}
    gates = {name: value for name, value in own(process).items() if name not in dotenv}
    if not is_multiplex_active():
        return [Held(ALONE, process, dotenv, gates)]
    # a copy has the profile's names only; the rest (the administrator's folder, a proxy) every reader takes from the process
    rest = {name: value for name, value in process.items() if not is_gate(name) and not _is_marker(name)}
    copies = [capture_launch_env(), *([{**rest, **bound}] if bound is not None else [])]
    return [Held(UNSCOPED, process, dotenv, gates), *(Held(SCOPED, copy, own(copy), {}) for copy in copies)]


@dataclass(frozen=True)
class View:
    """What Hermes decides by, once: the environment of its process, the gates of a ``.env``, which count before config.yaml's
    (None: no such file), and whose it is. ``running``: how the gateway that runs reads it (:attr:`Held.how`), None: one that
    starts. ``as_connected``: what lets people in by it does so now, too: nothing the connected adapter has not taken yet."""
    environment: dict[str, str]
    dotenv: Optional[dict[str, str]]
    running: Optional[str]
    as_connected: bool = True

    def counts(self, names: Iterable[str]) -> dict[str, str]:
        """What of it people get in by: the gates, and the variables ``names``."""
        named = set(names)
        return {**{k: v for k, v in self.environment.items() if is_gate(k) or k in named}, **(self.dotenv or {})}

    def key(self, names: Iterable[str]) -> str:
        """The same for two views Hermes decides alike by."""
        named = set(names)
        return repr((self.running, self.as_connected, self.dotenv and sorted(self.dotenv.items()),
                     sorted((k, v) for k, v in self.environment.items() if is_gate(k) or k in named or k == MANAGED_DIR)))


def views(home: os.PathLike | str, pid: Optional[int], running: Iterable[Held], settled: bool, names: Iterable[str],
          given: Optional[Mapping[str, Optional[str]]] = None, on_the_way: Mapping[str, bool] = {}) -> list[View]:
    """Every :class:`View` the bot profile at ``home`` can be decided by: the ones of the gateway that runs (``running``; none
    without one), by what it holds and, where it reads ``.env`` again, with the file as it is now; and the next gateway's,
    with the environment that one (``pid``; None: this process) was started with, or with the one it has, which it hands to a
    gateway it starts itself. ``given``, where none runs with the bot: what the last one was started with of what counts, None
    for what it had not: the next is started so by its service or container, which has none of what counts here only.
    ``settled``: no ``.env`` has changed since the running one started. ``names``: what else in an
    environment counts, being named in a file as ``${NAME}``; of two views that differ in nothing that counts one is left.
    ``on_the_way``: what counts beside them (:func:`named_on_the_way`).
    Raises ``HermesUnavailable`` where one cannot be told."""
    files = profile_files(home)
    loaded = dotenv_loaded_values(home)
    beside = names_in_op_env(home)
    if loaded is None or beside is None:
        raise HermesUnavailable("its .env (or .op.env) cannot be read")
    if any(map(is_gate, beside)):
        raise HermesUnavailable("its .op.env sets who gets in, which Hermes reads only at times: move that to .env")
    scope = {} if (read := dotenv_values(home)) is None else read
    apart = {name for name in {*filter(is_gate, {*loaded, *scope}), *names} if _spaced(loaded.get(name)) != _spaced(scope.get(name))}
    for path, content in _as_read([Path(home) / ".env"]):
        first, *others = (set(enumerate(_what_counts(reading, names))) for reading in dotenv_readings(path, content))
        apart |= {name for other in others for _number, (name, _value) in first ^ other}
    if apart and hermes_available():         # 0.23.2: a name in quotes, or a tab after "export"; a file that is no UTF-8
        raise HermesUnavailable(f"its .env sets {', '.join(sorted(apart))} so that Hermes reads it at one place otherwise than at another: "
                                "write it as NAME=value, in a file saved as UTF-8")
    # one the file sets to nothing is none to the profile's scope, and stays one to Hermes' loader
    written = {name: value for name, value in {**{k: "" for k, v in loaded.items() if not v.strip()}, **files}.items()
               if is_gate(name)}
    own = written if written or (Path(home) / ".env").exists() else None
    started = started_with(os.getpid() if pid is None else pid)
    if pid not in (None, os.getpid()):                 # its ${NAME}s were read by this process' environment just now
        differs = sorted(name for name in named_in(loaded)
                         if name not in loaded and os.environ.get(name) != started.get(name))
        if differs:
            raise HermesUnavailable(f"its .env names {', '.join(differs)}, which this process has not as process {pid} has: do this "
                                    "in /policy, or where the bot does not run, stop that process first")
    differs = sorted(name for name, outside in on_the_way.items() if outside and for_dotenv(home, name) != started.get(name))
    if differs:
        raise HermesUnavailable(f"its .env takes {', '.join(differs)} from the environment, which is not here what the gateway is "
                                f"started with: {'do this in /policy, or ' if pid not in (None, os.getpid()) else ''}write the value into "
                                f".env itself. {BY_HAND}")
    out = []
    for has in running:
        now = {**{k: v for k, v in has.environment.items() if not is_gate(k) and not _is_marker(k)}, **has.gates}
        later = {**now, **{name: value for name, value in files.items() if not is_gate(name)}}
        if has.how != SCOPED:
            out.append(View(now, has.dotenv, has.how, settled))
            out.append(View({**later, **has.dotenv, **files}, own, None))
        else:                                          # config.yaml's ${NAME}s are read before .env is laid over the copy
            out.append(View(now, {**has.dotenv, **written}, has.how, settled))
        if has.how != UNSCOPED:
            out.append(View(later, {**has.dotenv, **written}, has.how, settled))
    # what config.yaml said once, handed on by the gateway that started this one: Hermes replaces or drops it by the file
    left = {name for name in started if _is_marker(name) or exported_from_config(name, started)}
    next_one = {name: value for name, value in started.items() if name not in left}
    out.append(View({**next_one, **files}, own, None))
    if given is not None:
        rest = {name: value for name, value in next_one.items() if not is_gate(name) and name not in given}
        out.append(View({**rest, **{k: v for k, v in given.items() if v is not None}, **files}, own, None))
    different: dict[str, View] = {}
    for view in out:
        environment = {k: v for k, v in view.environment.items() if k and "=" not in k and "\0" not in f"{k}{v}"}
        view = dataclasses.replace(view, environment=environment)
        different.setdefault(view.key(names), view)
    return list(different.values())


def profile_files(home: os.PathLike | str) -> dict[str, str]:
    """What the files of the profile at ``home`` set for it now: its ``.env``, its secret sources, the administrator's
    ``.env``."""
    try:
        from agent.secret_scope import build_profile_secret_scope
    except ImportError as exc:
        raise HermesUnavailable(f"agent.secret_scope.build_profile_secret_scope: {exc}") from exc
    return {str(k): str(v) for k, v in build_profile_secret_scope(Path(home)).items()}


# the way out that is left where it cannot be known what a gateway is started with
BY_HAND = ("Where that is not possible or does not help, look at what lets people in, at each place that sets it: allow_all_users and the "
           "allowed channels in config.yaml, DISCORD_ALLOW... and GATEWAY_ALLOW... in .env, in a secret source and in the gateway's "
           "service or container, what these name, and HERMES_MANAGED_DIR. If nobody gets in by that once no role is left, take the "
           "role out of discord.allowed_roles in config.yaml by hand; this command goes on then")


def names_in_dotenvs(home: os.PathLike | str) -> set[str]:
    """The names the ``.env`` files of ``home`` set, its own and the administrator's: what :func:`profile_files` has beside them is a
    secret source's."""
    return {name for values in (dotenv_values(home), dotenv_loaded_values(home), managed_env_values()) for name in values or ()}


def names_in_op_env(home: os.PathLike | str) -> Optional[set[str]]:
    """The names ``.op.env`` of ``home`` sets by one of Hermes' two readers, None where it cannot be read."""
    readings = [read(home, ".op.env") for read in (dotenv_values, dotenv_loaded_values)]
    return None if None in readings else {name for reading in readings for name in reading or ()}


def for_dotenv(home: os.PathLike | str, name: str) -> Optional[str]:
    """What a line of ``home``'s ``.env`` that takes ``${name}`` from the environment gets for it in this process: never what Hermes
    took into the environment from that file (``hermes_cli.env_loader._DOTENV_PUBLISHED``). Raises ``HermesUnavailable`` where this
    runs in another profile and has a variable of that name: Hermes gives such a line some of them there, by a list of its own, and
    for the rest nothing, and one may come from the ``.env`` of that other profile."""
    if not runs_in(home):
        if name in os.environ:
            raise HermesUnavailable(f"its .env takes {name} from the environment, and what that line gets is not known in another profile "
                                    f"where {name} is set, too: run this in the default profile. {BY_HAND}")
        return None
    return (started_with(os.getpid()) if name in names_in_dotenvs(home) else os.environ).get(name)


def runs_in(home: os.PathLike | str) -> bool:
    """Whether ``home`` is the profile this process runs in, as Hermes tells where it reads a ``.env``."""
    try:
        from hermes_constants import get_routing_process_hermes_home
    except ImportError:
        return False
    return Path(home).resolve() == Path(get_routing_process_hermes_home()).resolve()


def started_with(pid: int) -> dict[str, str]:
    """The environment process ``pid`` was started with. Raises ``HermesUnavailable`` where it cannot be read."""
    try:
        import psutil  # type: ignore

        started = dict(psutil.Process(int(pid)).environ())
    except Exception as exc:
        raise HermesUnavailable(_unread(pid, type(exc).__name__)) from exc
    if not started:                        # a library that renames its process writes over it
        raise HermesUnavailable(_unread(pid, "it is empty"))
    return started


def _unread(pid: int, why: str) -> str:
    if int(pid) == os.getpid():
        return f"what this process was started with cannot be read ({why}). {BY_HAND}"
    return (f"the environment of the gateway (process {pid}) cannot be read ({why}): run this as the gateway's user, or in /policy. "
            f"{BY_HAND}")


_GATES = ("DISCORD_ALLOW", "GATEWAY_ALLOW")          # the start of the names Hermes lets people in by


def given_gates(started: Mapping[str, str]) -> dict[str, str]:
    """What lets people in of the environment ``started`` of a gateway, without what one before it handed on from config.yaml."""
    return {name: value for name, value in started.items() if is_gate(name) and not exported_from_config(name, started)}


def is_gate(name: str) -> bool:
    """Whether Hermes lets people in by a variable of this name."""
    return name.startswith(_GATES)


def _is_marker(name: str) -> bool:
    try:
        from gateway.bridged_env import BRIDGED_ENV_MARKER_PREFIX
    except ImportError:
        return False
    return name.startswith(BRIDGED_ENV_MARKER_PREFIX)


def named_in(value: Any) -> set[str]:
    """The variables ``value`` (a text, or a block of them) names as ``${NAME}``, which Hermes puts the value of there."""
    if isinstance(value, dict):
        return set().union(*map(named_in, value.values()))
    if isinstance(value, (list, tuple)):
        return set().union(*map(named_in, value))
    found = _NAMED.findall(value) if isinstance(value, str) else ()
    return {part.strip() for body in found for part in (body, body.partition(":")[0], body.strip().removeprefix("env:"))} - {""}


_NAMED = re.compile(r"\$\{([^}]*)\}")


def named_by_gates(files: Iterable[bytes]) -> set[str]:
    """The variables a configuration file among ``files`` names in a setting that lets people in: one whose name has
    ``allow`` in it, wherever it stands (``allow_from``, ``allowed_roles``, ``allow_all_users``, ``DISCORD_ALLOWED_USERS``).
    One that cannot be read as a block names every variable its text does."""
    def within(value: Any) -> set[str]:
        if isinstance(value, dict):
            return set().union(*(named_in(v) if "allow" in str(k).lower() else within(v) for k, v in value.items()))
        return set().union(*map(within, value)) if isinstance(value, (list, tuple)) else set()

    out: set[str] = set()
    for data in files:
        block = yaml_mapping(data) if data.strip() else {}
        out |= named_in(data.decode("utf-8", "replace")) if block is None else within(block)
    return out


def named_on_the_way(home: os.PathLike | str, names: Iterable[str], beside: Iterable[tuple[str, Optional[bytes]]]) -> dict[str, bool]:
    """The variables that count by the files, beside ``names``, those config.yaml names in a setting that lets people in: what a
    gate in a ``.env`` (``home``'s, and those among ``beside``) takes as ``${NAME}``, and what one that counts takes in turn, by its
    line there or by config.yaml's top level. True for one a line of a ``.env`` takes from the environment, where what that file
    sets it to below, or by the same line (``A=${A:-no}``), says nothing of it: a gate and one of ``names`` are here only as such.
    Raises ``HermesUnavailable`` where it is not known what one of these files says, or what such a line takes."""
    own = project_root()
    lines: list[tuple[_Lines, Container[str]]] = [
        (_Lines(reading, fills=False), ()) for name, content in _as_read([Path(home) / ".env"]) for reading in dotenv_readings(name, content)]
    # Hermes reads these itself where it is asked, too. What the files set is there by then; as a gateway starts, a line has not all of it
    for name, content in beside:
        if name.endswith(".env"):
            fills = own is not None and Path(name) == own / ".env"
            for reading in dotenv_readings(name, content):
                each = _Lines(reading, fills=fills)
                lines.append((each, profile_files(home) if fills else each.names))
    tops = [yaml_mapping(content) or {} for name, content in beside if name.endswith("config.yaml") and content]
    with contextlib.suppress(Exception):                    # of a file that is no block, every name counts already
        tops.append({str(name): value for name, value in read_config_raw(home).items()})
    names = set(names)
    left, seen, found = {*names, *(name for each, _set_there in lines for name in each.names if is_gate(name))}, set[str](), dict[str, bool]()
    twice = set[str]()
    while left:
        name = left.pop()
        seen.add(name)
        outside, at_the_top = set[str](), named_in([top.get(name) for top in tops])
        for each, set_there in lines:
            takes = each.outside(name)
            outside |= takes
            twice |= {other for other in takes if other in set_there}
        found.update(dict.fromkeys(outside, True))
        for other in at_the_top:
            found.setdefault(other, False)
        left |= (outside | at_the_top) - seen
    if twice:
        raise HermesUnavailable(f"the administrator's .env, or the one in Hermes' own folder, takes {', '.join(sorted(twice))} from the "
                                "environment where it lets people in, and a .env or a secret source sets that, too, which a line above it "
                                "has not: write the value itself into that line")
    late = sorted(name for name, outside in found.items() if outside and any(name in top for top in tops))
    if late:                                                # and at each turn it reads .env again
        raise HermesUnavailable(f"config.yaml sets {', '.join(late)} at its top level, and a line of .env takes that where it lets people "
                                "in: Hermes has it there only once it has read that line: write the value itself into that line")
    return {name: outside for name, outside in found.items() if outside or not is_gate(name) and name not in names}


def _what_counts(reading: Iterable[tuple[str, str]], names: Iterable[str]) -> list[tuple[str, str]]:
    """The lines of a ``.env`` (``reading``, :func:`dotenv_readings`) that set a gate or one of ``names``, or what such a line takes
    in turn."""
    reading = list(reading)
    takes: dict[str, set[str]] = {}
    for name, value in reading:
        takes.setdefault(name, set()).update(_ENV_NAMED.findall(value))
    counts, left = set[str](), {*names, *filter(is_gate, takes)}
    while left:
        counts |= left
        left = set[str]().union(*(takes.get(name, ()) for name in left)) - counts
    return [(name, _spaced(value)) for name, value in reading if name in counts]


def _spaced(value: Optional[str]) -> str:
    return " ".join((value or "").split())


@dataclass(frozen=True)
class _Content:
    """A file as it was read, for a reader of Hermes', which takes its path and reads it whole."""
    data: bytes

    def read_bytes(self) -> bytes:
        return self.data


def dotenv_readings(name: str, content: Optional[bytes]) -> list[list[tuple[str, str]]]:
    """What the ``.env`` ``name`` with ``content`` assigns, every line in its order and each value as it is written, by the parser
    of Hermes' loader (:func:`dotenv_loaded_values` names it), once for every text Hermes may read there: the file as it stands, and
    as a gateway that starts leaves it before it reads it (``hermes_cli.env_loader._sanitize_env_file_if_needed``: UTF-16 as UTF-8,
    no NUL, another character for what is no UTF-8). Raises ``HermesUnavailable`` where the file cannot be read, or that parser is
    not there or fails: that is no file that says nothing."""
    if content is None:
        raise HermesUnavailable(f"{name} cannot be read")
    wide = content.startswith((codecs.BOM_UTF16_LE, codecs.BOM_UTF16_BE))
    texts = [content]
    with contextlib.suppress(UnicodeDecodeError):           # then Hermes leaves the file as it is, too
        text = content.decode("utf-16") if wide else content.decode("utf-8-sig", "replace")
        texts.append(text.replace("\0", "").encode())
    try:
        from hermes_cli.env_loader import _parse_dotenv_file
    except ImportError as exc:
        with contextlib.suppress(ImportError):
            import hermes_cli

            if hasattr(hermes_cli, "__path__"):              # not the plugin's unit tests, which run without Hermes
                raise HermesUnavailable(f"Hermes' reader of {name} is not where it was ({exc})") from exc
        return [[(key, value or "") for key, value in _as_people_write(_env_text(content))]]
    try:
        return [[(str(k), str(v)) for k, v in _parse_dotenv_file(_Content(text)) if v is not None] for text in dict.fromkeys(texts)]
    except Exception as exc:
        raise HermesUnavailable(f"Hermes' reader does not say what {name} sets ({type(exc).__name__})") from exc


class _Lines:
    """The lines of a ``.env`` (``reading``, :func:`dotenv_readings`), asked for what the value a name ends up with takes as ``${NAME}``
    from the environment, not from a line above, as Hermes fills them in (``hermes_cli/env_loader.py``:
    ``_resolve_dotenv_assignments``). ``fills``: the one of Hermes' own folder, which only fills in what is not set: there the
    environment goes before a line above."""

    def __init__(self, reading: Iterable[tuple[str, str]], *, fills: bool) -> None:
        self.names: dict[str, int] = {}                      # name -> its last line
        self._lines: list[tuple[set[int], set[str]]] = []    # what each takes: lines above, variables of the environment
        self._told: set[int] = set()
        for number, (name, value) in enumerate(reading):
            takes = set(_ENV_NAMED.findall(value))
            above = {self.names[other] for other in takes if other in self.names}
            self._lines.append((above, takes if fills else {other for other in takes if other not in self.names}))
            self.names[name] = number

    def outside(self, name: str) -> set[str]:
        """Those of ``name``. What a line takes is told once, whichever name leads there."""
        out: set[str] = set()
        left = {self.names[name]} if name in self.names else set[int]()
        while left:
            number = left.pop()
            self._told.add(number)
            above, outside = self._lines[number]
            out |= outside
            left |= above - self._told
        return out


def gate_lines(values: Mapping[str, str]) -> bytes:
    """The gates among ``values`` as a ``.env``: Hermes takes one from there before config.yaml's, and config.yaml's before
    any other environment's. Raises ``ValueError`` for a value that may read as another in such a line."""
    gates = {k: str(v) for k, v in values.items() if is_gate(k)}
    for name, value in gates.items():
        if set(value) & set("'\\$\r\n\0"):
            raise ValueError(f"{name} has a quote, a backslash, a $ or a line end in it")
    return "".join(f"{name}='{value}'\n" for name, value in sorted(gates.items())).encode()


def _managed_folder() -> Optional[Path]:
    """The administrator's managed folder (``hermes_cli.managed_scope.get_managed_dir``), None without one."""
    try:
        from hermes_cli.managed_scope import get_managed_dir
    except ImportError:
        return None
    folder = get_managed_dir()
    return Path(folder) if folder is not None else None


MANAGED_DIR = "HERMES_MANAGED_DIR"        # names the administrator's folder; Hermes takes it from no file, only as it is started


def managed_folder(named: Optional[str] = None) -> Optional[Path]:
    """The administrator's folder for a Hermes started with ``named`` as :data:`MANAGED_DIR` ("": without; None: as this process
    was), None where there is none. Raises ``HermesUnavailable`` where that cannot be told: ``get_managed_dir`` calls a folder
    it may not look at none, and the gateway may look at it, as another user."""
    try:
        from hermes_cli.managed_scope import _DEFAULT_MANAGED_DIR as usual
    except ModuleNotFoundError:
        return None
    except ImportError:
        usual = Path("/etc/hermes")
    named = (os.environ.get(MANAGED_DIR, "") if named is None else named).strip()
    folder = named or usual
    if folder is None or not named and "PYTEST_CURRENT_TEST" in os.environ:                  # as Hermes has it
        return None
    try:
        return Path(folder) if stat.S_ISDIR(os.stat(folder).st_mode) else None
    except (FileNotFoundError, NotADirectoryError):
        return None
    except OSError as exc:
        raise HermesUnavailable(f"the administrator's folder {folder} cannot be looked at ({type(exc).__name__}), and the gateway "
                                "may go by it: do this as the gateway's user, or in /policy") from exc


def managed_mark(folder: Optional[Path]) -> Optional[list[int]]:
    """Which folder ``folder`` is: another container can have another one of that name. None without one."""
    if folder is None:
        return None
    info = os.stat(folder)
    return [info.st_dev, info.st_ino]


def files_beside_config(home: os.PathLike | str, folders: Iterable[Path]) -> list[tuple[str, Optional[bytes]]]:
    """What decides who gets in beside ``home``'s config.yaml and the environment, as it is: the older ``gateway.json``, the
    administrator's files in ``folders``, and the ``.env`` of Hermes' own folder. None for one that cannot be read, absent
    ones left out."""
    own = project_root()
    paths = [Path(home) / LEGACY_CONFIG, *(folder / name for folder in dict.fromkeys(folders) for name in ("config.yaml", ".env")),
             *([own / ".env"] if own else [])]
    return _as_read(paths)


def _as_read(paths: Iterable[Path]) -> list[tuple[str, Optional[bytes]]]:
    """What stands in each of ``paths``, None for one that cannot be read; one that is not there is left out."""
    out: list[tuple[str, Optional[bytes]]] = []
    for path in paths:
        try:
            out.append((str(path), read_small(path)))
        except (FileNotFoundError, NotADirectoryError):
            continue
        except (OSError, ValueError):
            out.append((str(path), None))
    return out


LEGACY_CONFIG = "gateway.json"     # what the gateway read before config.yaml had its settings, and still reads below it


def dotenv_looks(home: os.PathLike | str) -> dict[str, Optional[list[int]]]:
    """What tells one state of each ``.env`` a gateway of ``home`` reads from another (the home's, the administrator's, the one
    of Hermes' own folder), without reading it: the file's number, its size and its times (:func:`_file_times`); None for one
    that is not there."""
    out: dict[str, Optional[list[int]]] = {}
    for path in _dotenvs(home):
        try:
            info = path.stat()
            out[str(path)] = [info.st_ino, info.st_size, *_file_times(path)]
        except OSError:
            out[str(path)] = None
    return out


def _dotenvs(home: os.PathLike | str) -> list[Path]:
    folder, own = _managed_folder(), project_root()
    return [Path(home) / ".env", *([folder / ".env"] if folder else []), *([own / ".env"] if own else [])]


def looks_older(look: Optional[list[int]], started: Optional[float]) -> bool:
    """Whether a ``.env`` that looks so (:func:`dotenv_looks`) came to be so before ``started``, or there is none."""
    return started is not None and (look is None or max(look[2:]) / 1e9 + MARGIN < started)


def environment_written_since(home: os.PathLike | str, started: Optional[float], folders: Iterable[Path]) -> bool:
    """Whether a file a gateway of ``home`` takes its environment from when it starts was written or replaced since one did at
    ``started`` (its ``.env``, config.yaml, whose top-level values Hermes exports then, both in the administrator's ``folders`` and
    the ``.env`` of Hermes' own folder), or either cannot be told (:func:`_file_times`)."""
    if started is None:
        return True
    for path in (config_path(home), *(folder / name for folder in folders for name in ("config.yaml", ".env")), *_dotenvs(home)):
        try:
            if max(_file_times(path)) / 1e9 + MARGIN >= started:
                return True
        except OSError:
            return True
    return False


def _file_times(path: Path) -> list[int]:
    """When the file at ``path`` came to be what is found there, in nanoseconds: when it was written, when it was put there or
    changed in any other way (``st_ctime``, which nobody sets: a copy can keep the time its original was written at), and both
    of every link on the way to it. For one that is not there the folder answers it would be in: taking a file away is a change
    of its folder."""
    try:
        info = path.stat()
    except (FileNotFoundError, NotADirectoryError):
        folder = Path(os.path.realpath(path)).parent
        while not folder.exists():
            folder = folder.parent
        info = folder.stat()
    return [at for found in (info, *(link.lstat() for link in _links(path))) for at in (found.st_mtime_ns, found.st_ctime_ns)]


def _links(path: Path) -> Iterator[Path]:
    """Every link on the way to ``path``, which ends somewhere."""
    path = Path(os.path.abspath(path))
    for step in (*reversed(path.parents), path):
        if step.is_symlink():
            yield step
            yield from _links(step.parent / os.readlink(step) / path.relative_to(step))
            return


MARGIN = 1.0                       # seconds; clock granularity between a file's time or our time.time() and a process' start
NOW = "config.now.yaml"            # what the file holds, in the folder of a question
THEN = "config.then.yaml"          # what the file is to hold


def who_gets_in(home: Path, running: Optional[str], has: Mapping[str, str]) -> dict[str, Any]:
    """Whom Hermes' Discord adapter lets in by config.yaml as it is (:data:`NOW`; ``before``), and once it holds :data:`THEN`
    (``after``). Only in a process of its own whose ``HERMES_HOME`` is ``home``, a folder made for the question
    (:mod:`dsp.managed.admission`): the way there exports what it reads into the environment.

    ``running`` None: by a gateway that starts then, on the way of its start: ``gateway.run`` takes ``.env`` and config.yaml's
    top-level values into the environment as it is imported, ``load_gateway_config_for_runner`` reads the configuration and
    decides whether the gateway serves several profiles, and the adapter takes the gates at a connection
    (``_derive_connect_gates``). Else by the gateway that runs, whose adapter reads what it reads in that way
    (:attr:`Held.how`): it has been started already, so config.yaml comes only after the import, and its adapter is connected by the file as it is and takes
    the change (``_refresh_live_gates``). ``has`` is what counts of its environment: where the import left another gate in the
    process, there is no answer. ``_is_allowed_user`` decides, for a message, a command and a voice alike.

    The bot is in no server here, so ``_resolve_allowed_usernames`` finds no user by name: that is what Hermes is left with
    where Discord does not know the name (any more), and a list of nothing else is none."""
    import asyncio
    from types import SimpleNamespace

    config = config_path(home)
    if running is None:
        shutil.copyfile(home / THEN, config)
    from gateway.config import Platform, PlatformConfig, load_gateway_config
    from gateway.run import _profile_runtime_scope, load_gateway_config_for_runner
    from hermes_constants import get_default_hermes_root, get_hermes_home
    from plugins.platforms.discord.adapter import DiscordAdapter

    for read in (get_hermes_home(), get_default_hermes_root()):
        if Path(read) != Path(home):
            raise HermesUnavailable(f"Hermes reads {read} instead of the folder of the question")

    def scope() -> Any:
        return contextlib.nullcontext() if running in (ALONE, UNSCOPED) else _profile_runtime_scope(home)

    def loaded() -> Any:
        found = load_gateway_config(strict=True)     # a file that cannot be loaded: the runner's own loader would go on without
        if running is None:
            return load_gateway_config_for_runner()
        if running != ALONE:
            from agent.secret_scope import set_multiplex_active

            set_multiplex_active(True)
            with _profile_runtime_scope(home):
                found = load_gateway_config(strict=True)
        return found

    def connected() -> Any:
        adapter = DiscordAdapter(loaded().platforms.get(Platform.DISCORD) or PlatformConfig())
        adapter._client = SimpleNamespace(guilds=(), user=None, get_guild=lambda _id: None)
        with scope():
            adapter._derive_connect_gates()
        return adapter

    @contextlib.contextmanager
    def keeps_its_lists(adapter: Any) -> Iterator[None]:
        """Asked who gets in, the adapter first reads its lists again where a config.yaml looks changed to Hermes, and one does by its
        age alone: Hermes tells a new file by what is in it, too, and one of two seconds by its times (``utils.files``). The names
        found to be nobody's would be on the list again then, until the next connection. Here it is asked by what it has."""
        if not callable(getattr(adapter, "_refresh_live_gates", None)):
            raise HermesUnavailable("Hermes' Discord adapter has no _refresh_live_gates: whether it reads its lists again while it is "
                                    "asked is not known")
        adapter._refresh_live_gates = lambda: None
        try:
            yield
        finally:
            del adapter._refresh_live_gates                 # the class has it: how a gateway that runs takes a change

    def lets_in(adapter: Any) -> dict[str, Any]:
        environment, gates = dict(os.environ), dict(adapter._gate_env_snapshot)
        with scope(), keeps_its_lists(adapter):
            asyncio.run(adapter._resolve_allowed_usernames())
            users, roles, channels = set(adapter._allowed_user_ids), set(adapter._allowed_role_ids), adapter._get_allowed_channels()
            someone = next(str(number) for number in itertools.count() if str(number) not in users)
            guild = SimpleNamespace(id=0, get_member=lambda _id: None)
            everyone = None
            if adapter._is_allowed_user(someone, None, guild=guild, channel_ids={"0", *channels}):
                everyone = ("'*' in the user allowlist (discord.allow_from or DISCORD_ALLOWED_USERS)" if "*" in users else
                            OPEN_TO_ALL if adapter._discord_allow_all_users() or adapter._gateway_allow_all_users() else
                            OPEN_CHANNELS)
            if (users, roles) != (adapter._allowed_user_ids, adapter._allowed_role_ids):
                raise HermesUnavailable("Hermes' Discord adapter read its lists again while it was asked")
        # it wrote the names it found back over the list it had read, and the next state is to be read from that list
        os.environ.clear()
        os.environ.update(environment)
        adapter._gate_env_snapshot = gates
        return {"everyone": everyone, "roles": sorted(str(role) for role in roles)}

    if running is None:
        after = lets_in(connected())
        shutil.copyfile(home / NOW, config)
        return {"before": lets_in(connected()), "after": after}
    for name in {name for name in has if not is_gate(name)}:
        os.environ[name] = has[name]
    differs = sorted(name for name in {*filter(is_gate, has), *filter(is_gate, os.environ)}
                     if (os.environ.get(name) or "").strip() != (has.get(name) or "").strip())
    if differs:
        raise HermesUnavailable(f"{', '.join(differs)} would read otherwise than in the running gateway, which has what it was "
                                "started with: restart it first")
    shutil.copyfile(home / NOW, config)
    adapter = connected()
    before = lets_in(adapter)
    if (home / THEN).read_bytes() == config.read_bytes():
        return {"before": before, "after": before}
    taken = adapter._live_gate_version
    os.replace(home / THEN, config)
    with scope():
        adapter._refresh_live_gates()
    if adapter._live_gate_version == taken:
        raise HermesUnavailable("Hermes does not take the changed config.yaml")
    return {"before": before, "after": lets_in(adapter)}


OPEN_TO_ALL = "allow_all_users (or GATEWAY_ALLOW_ALL_USERS / DISCORD_ALLOW_ALL_USERS)"
OPEN_CHANNELS = "allowed_channels (or DISCORD_ALLOWED_CHANNELS)"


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


def default_config() -> Optional[dict[str, Any]]:
    """Hermes' ``DEFAULT_CONFIG`` itself (``hermes_cli.config``, on the published plugin API; never changed here): what
    Hermes lays a profile's file over. ``{}`` without Hermes (the plugin's unit tests), None where Hermes is there and
    has none to read."""
    try:
        from hermes_cli.config import DEFAULT_CONFIG
    except ImportError:
        return None if hermes_available() else {}
    return DEFAULT_CONFIG if isinstance(DEFAULT_CONFIG, dict) else None


def hermes_available() -> bool:
    """Whether this process runs with Hermes importable (the gateway, the CLI, the contract suite), as opposed to
    the plugin's own unit tests. A check that cannot ask Hermes fails closed only where Hermes is there to ask."""
    try:
        import hermes_constants  # noqa: F401
    except ImportError:
        return False
    return True


@once
def platform_names() -> frozenset[str]:
    """Every name the running Hermes takes as a platform (as ``Platform(key)`` compares keys: stripped, lower case),
    read anew on each call: ``gateway.config.Platform``'s members, the bundled platform plugins its ``_missing_``
    accepts by directory and by manifest name (:func:`bundled_platforms`), the platforms that left core and the keys
    they were configured under (``hermes_cli.left_core_migration.LEFT_CORE``) and the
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


# What the plugin reads of each row of Hermes' left-core table, there on every Hermes from 0.23.2 on: a text, several texts.
_LEFT_CORE_TEXT = ("plugin", "platform", "plugin_key")
_LEFT_CORE_TEXTS = ("plugin_names", "enable_env", "secret_env", "private_env", "providers")


def _left_core_rows() -> tuple[Any, ...]:
    """The features that left the running Hermes' core for a catalog plugin (``hermes_cli.left_core_migration.LEFT_CORE``), for
    every reader here. Empty without Hermes. Raises :class:`LeftCoreUnknown` where Hermes is there and they cannot be read
    from it: no such module or table (every Hermes from 0.23.2 on has one), a row without a field the plugin reads or with
    another kind of value in it, or no row that names a platform. The member-profile check then has a finding
    (:func:`left_core_installs`), so a reader that only adds names goes on without them."""
    try:
        from hermes_cli.left_core_migration import LEFT_CORE
        rows = tuple(LEFT_CORE)
        for row in rows:
            fields = [(getattr(row, name),) for name in _LEFT_CORE_TEXT] + [getattr(row, name) for name in _LEFT_CORE_TEXTS]
            if not all(isinstance(f, (tuple, list, frozenset)) and all(type(text) is str for text in f) for f in fields):
                raise TypeError("a row of LEFT_CORE holds another kind of value")
        if not any(row.platform.strip() for row in rows):
            raise ValueError("no row of LEFT_CORE names a platform")
    except Exception as exc:
        missing = isinstance(exc, ModuleNotFoundError) and exc.name in ("hermes_cli", "hermes_cli.left_core_migration")
        if missing and not hermes_available():
            return ()
        raise LeftCoreUnknown(True, exc) from exc
    return rows


def left_core_platforms() -> Optional[frozenset[str]]:
    """The platforms that left the running Hermes' core (:func:`_left_core_rows`, ``platform``: empty for a feature that is
    no platform). None where that cannot be read from Hermes. Empty without Hermes."""
    try:
        return frozenset(row.platform.strip().lower() for row in _left_core_rows() if row.platform.strip())
    except LeftCoreUnknown:
        return None


def _left_core_platform_names() -> set[str]:
    """The platforms of Hermes' left-core rows and the keys they were configured under while bundled (folder, manifest)."""
    try:
        return {name for row in _left_core_rows() if row.platform
                for name in (row.platform, row.plugin_key.rpartition("/")[2], *row.plugin_names)}
    except LeftCoreUnknown:
        return set()


@once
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
    with contextlib.suppress(LeftCoreUnknown):
        names |= {name for row in _left_core_rows() if row.platform
                  for name in (*row.enable_env, *row.secret_env, *row.private_env)}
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
    """:func:`left_core_installs` cannot say what Hermes would install into a home:
    ``api`` where this plugin version does not fit that Hermes (a name it imports is missing, the predicate's
    signature differs, its rows cannot be read, or the module is not there or does not import), else Hermes' own predicate failed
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
                           # home, its YAML folders and backups/config/ together
HOME_DEPTH = 32            # folders below skills/
HOME_READ_BYTES = 32 << 20     # bytes of the files Hermes reads whole, together
HOME_YAML_BYTES = 4 << 20      # YAML the look parses, together: config.yaml and its copies, the manifests under
                               # plugins/, frontmatter, the YAML Hermes reads in a turn
HOME_YAML_DEPTH = 100          # nesting of the collections of one YAML document
HOME_VALUES = 100_000      # values of one YAML document with its aliases expanded (:func:`to_plain` counts the same way)
# What was found to cost the readers of a document more than time that grows with its length (#738, point 2): Hermes' loader
# (ruamel's C parser, the pure one where C stops), its comment-preserving reader and writer, its view of a profile's file
# for a turn, and the check's own steps, over about 5 900 forms of scalars, keys and documents, each at two lengths, and
# what an independent reader found beside them. Each bound is far from a real profile (a time has 8 characters, a tag or a
# merge key is rare), and a few of each cost nothing.
HOME_NUMBER = 64           # characters of one number: a base-60 number (YAML 1.1's ``1:20:30``) and the text of a long
                           # number cost the square of their length (524 313 bytes: 8.5 s a load)
HOME_NUMBER_KEYS = 1_000   # keys of one document that are numbers, aliases expanded: Python's hash of a number is the number (modulo
                           # 2**61 - 1), so numbers can be chosen to meet in one place of a mapping, which then costs the
                           # square of their count; the hash of a text cannot (it is salted)
HOME_TAGGED = 64           # values of one document written with a tag (``!`` alone too), or ``.nan``, aliases expanded: Hermes'
                           # writer takes a text tagged ``!!str`` and a number that is none for changed, and goes through
                           # its whole list
HOME_COPIED = HOME_VALUES  # what Hermes' writer copies for the anchored blocks (``&name``) of one document: the values and
                           # comment lines each holds, so one once for each anchored block around it, and of a list in one
                           # its entries and comment lines once for each entry (12 KB of one anchored list: 26 s a write,
                           # with the configuration lock held)
HOME_MERGES = 64           # merge keys (``<<``) of one document, and the blocks a list under one names: the comment-preserving
                           # reader looks for each among all the others that merge the same block
HOME_REFS = 64             # ``${`` of one document's texts, aliases written out: Hermes' reference pattern (``\${([^}]+)}``)
                           # tries one that nothing closes to the end of the text, warns in the log about each it cannot fill
                           # in, each time it reads the file, and writes a value of the ``.env`` out for the others; a member
                           # profile may carry one only as a provider's key, address or header
HOME_FOLDED = 1_000        # lines of one document's folded texts (``>``): Hermes' writer marks each line's end in the text, and
                           # copies the whole text for each
HOME_COMMENTS = 5_000      # comment lines in a row (Hermes' example configuration, all of it commented out, has 2 400): the
                           # comment-preserving reader joins them one by one, and copies what it has for each
# What no event of a parser says, or only once it is paid for, and what a reader says about a value: the parsers read every
# directive before their first event, a tag stands in the events with the prefix its directive gives it written out, and the
# loader warns about single values, each time with several lines and a piece of the file, in the log and kept in memory.
HOME_DIRECTIVES = 64       # lines of one text that start with ``%`` (YAML's directives): the C parser compares each ``%TAG``
                           # with all before it (1 MB of them: 37 s a load); no file Hermes writes has one
HOME_WARNED = 64           # values of a home's documents together the loader warns about: an anchor name used again (``&a``), and a number with
                           # an exponent and no dot (``1e5``); 256 KB of either wrote 25 to 34 MB a load
HOME_TEXT = HOME_YAML_BYTES    # characters of one document's texts and tags with its aliases and the prefixes of its ``%TAG``
                               # lines written out: each place one stands is expanded, searched and written as a text of its
                               # own (256 KB of one long prefix and the lists tagged with it took the loader 3.5 GB). This
                               # and HOME_VALUES hold for the documents of a home together: a turn reads many of them
HOME_ENV_NAMES = 1_000     # names a home's ``.env`` and ``.op.env`` set, together: Hermes copies the names so far for each
                           # (2 000 names: 3.8 s a check); its own example file has 140
HOME_ENV_LINES = 5_000     # lines of the two together: Hermes reads each about thirty times a check
# The files Hermes reads under skills/ while the check runs (its skill finder; DESCRIPTION.md when it builds a prompt):
# the others there (references, scripts, assets) it does not open, so their size is no bound.
SKILL_INDEX_FILES = ("SKILL.md", "DESCRIPTION.md")

# What :func:`home_unreadable` says beside the kind of a file that is no regular file.
UNLISTED = "a folder the check cannot list"     # one Hermes opens files in by their names
TOO_MANY = "too many entries"                   # more than HOME_ENTRIES
TOO_DEEP = "too deep"                           # a folder more than HOME_DEPTH below skills/
LOOP = "a loop of links"                        # a link under skills/ to a folder it is in
TOO_LARGE = "too large"                         # a file Hermes reads whole, larger than SMALL_FILE_LIMIT
TOO_MUCH = "too much to read"                   # beyond HOME_READ_BYTES or HOME_YAML_BYTES, together
TOO_NESTED = "nested too deep"                  # a YAML document nested deeper than HOME_YAML_DEPTH
TOO_MANY_VALUES = "too many values"             # a YAML document, more than HOME_VALUES values with its aliases expanded
VIRTUAL = "a link into /proc, /sys or /dev"     # a file Hermes reads whole that a link takes there
TWO_WAYS = "read two ways"                      # a YAML file that starts with more than one byte order mark
LONG_NUMBER = "a number too long"
NUMBER_KEYS = "too many keys that are numbers"
LIST_AS_KEY = "a list as a key"
TAGGED = "too many tagged values"
TAGGED_BLOCK = "a block tagged as one value"
MERGES = "too many merge keys"
COPIED = "anchored blocks that hold too much"
REFS = "too many references"
FOLDED = "folded texts of too many lines"
COMMENTS = "too many comment lines in a row"
DIRECTIVES = "too many lines that start with %"
WARNED = "too many values its loader warns about"
TOO_MUCH_TEXT = "too much text"
ENV_NAMES = "too many names"
ENV_TEXT = "references that grow too far"
ENV_SPACES = "too many spaces in a row"
# What a YAML document costs its readers more than its length by (:func:`_yaml_shape`): what it holds, and the remedy.
COSTLY = {
    LONG_NUMBER: (f"a number of more than {HOME_NUMBER} characters (YAML also reads 1:20:30 as one)",
                  "put it in quotes if it is text, else write it shorter"),
    NUMBER_KEYS: (f"more than {HOME_NUMBER_KEYS} keys that are numbers, not text",
                  "put them in quotes if they are ids, else take them out"),
    LIST_AS_KEY: ("a mapping with a list as a key", "write each key as one text"),
    TAGGED: (f"more than {HOME_TAGGED} values with a tag (!!str) or numbers .nan",
             "put the texts in quotes in place of the tag, and take the numbers out"),
    TAGGED_BLOCK: ("a block with the tag of one value (!!int, !!str)", "write the value itself"),
    MERGES: (f"more than {HOME_MERGES} merge keys (<<) or blocks merged by them", "write the settings out where they belong"),
    COPIED: (f"blocks with an anchor (&name) that come to more than {HOME_COPIED} values and comment lines, a list in one "
             "counted once for each of its entries (about 300 entries at most)",
             "write such lists and blocks without an anchor"),
    REFS: (f"more than {HOME_REFS} '${{' (references), its YAML aliases written out", "write the texts without them"),
    FOLDED: (f"folded texts ('>') of more than {HOME_FOLDED} lines", "write them as blocks of lines ('|')"),
    COMMENTS: (f"more than {HOME_COMMENTS} comment lines in a row", "take some of them out"),
    DIRECTIVES: (f"more than {HOME_DIRECTIVES} lines that start with '%' (YAML directives)", "take them out"),
    WARNED: (f"more than {HOME_WARNED} anchors named like another (&name) or numbers with an exponent and no dot (1e5), with "
             "the YAML files of the home before it",
             "give each anchor a name of its own, and write such numbers with a dot (1.0e5)"),
    TOO_MUCH_TEXT: (f"more than {HOME_TEXT} characters of text once its YAML aliases and %TAG lines are written out, with "
                    "the YAML files of the home before it", "write it without such aliases and lines"),
    ENV_NAMES: (f"more than {HOME_ENV_NAMES} names or {HOME_ENV_LINES} lines, .env and .op.env together",
                "take out what the profile does not need"),
    ENV_SPACES: ("long rows of spaces that Hermes' parser of the .env takes too long over", "take the spaces out"),
    ENV_TEXT: (f"${{...}} references that come to more than {HOME_TEXT} characters once Hermes fills them in from the .env",
               "write the values out where they are needed"),
}


def bound_text(what: str) -> str:
    """``what`` of :func:`config_unreadable` with the bound it names, for a message about ``config.yaml`` alone."""
    return {TOO_LARGE: f"larger than {SMALL_FILE_LIMIT} bytes",
            TOO_NESTED: f"nested more than {HOME_YAML_DEPTH} deep",
            TOO_MANY_VALUES: f"more than {HOME_VALUES} values with its YAML aliases expanded",
            TWO_WAYS: "more than one byte order mark at its start, so Hermes' readers read it two ways",
            **{what: text for what, (text, _remedy) in COSTLY.items()}}.get(what, what)


class HomeTooLarge(RuntimeError):
    """The look at a member profile's home (:func:`home_paths`) went beyond :data:`HOME_ENTRIES` or
    :data:`HOME_DEPTH`, or found a loop of links: ``path`` and ``what`` (:data:`TOO_MANY`, :data:`TOO_DEEP`,
    :data:`LOOP`)."""

    def __init__(self, path: Path, what: str) -> None:
        super().__init__(f"{shown(path)}: {what}")
        self.path = path
        self.what = what


class _Budget:
    """The entries a look at one home may still list (:data:`HOME_ENTRIES`), and the folders it could not list
    (``unlisted``)."""

    def __init__(self, entries: Optional[int] = None) -> None:
        self.left = HOME_ENTRIES if entries is None else entries
        self.unlisted: list[Path] = []

    def named(self) -> list[tuple[Path, str]]:
        return [(folder, UNLISTED) for folder in self.unlisted]

    def take(self, top: Path) -> None:
        self.left -= 1
        if self.left < 0:
            raise HomeTooLarge(top, TOO_MANY)


def _listing(folder: Path, budget: _Budget, top: Path) -> list[tuple[str, bool]]:
    """``(name, whether it is a folder, links followed)`` of each entry of ``folder``, each one taken from ``budget``
    (``top``: the folder the finding names); what was listed until a listing fails, [] where it cannot be listed (not
    there, no folder, not allowed). One that is there and cannot be listed is noted in ``budget.unlisted``. An entry that
    cannot be looked at counts as no folder (a file whose look fails later)."""
    found: list[tuple[str, bool]] = []
    try:
        with os.scandir(folder) as entries:
            for entry in entries:
                budget.take(top)
                try:
                    is_dir = entry.is_dir()
                except OSError:
                    is_dir = False
                found.append((entry.name, is_dir))
    except OSError:
        if os.path.isdir(folder):
            budget.unlisted.append(folder)
    return found


def left_core_paths(home: Path, budget: Optional[_Budget] = None) -> list[Path]:
    """The files of ``home`` Hermes' left-core reading may open (:data:`LEFT_CORE_FILES`, and each ``*.json`` of
    :data:`LEFT_CORE_FOLDERS` whose name Hermes takes as an account: not starting with a dot), whether they exist or
    not. Each entry listed is taken from ``budget`` (a new one of :data:`HOME_ENTRIES` without): raises
    :class:`HomeTooLarge` beyond it."""
    home = Path(home)
    budget = budget if budget is not None else _Budget()
    paths = [home / name for name in LEFT_CORE_FILES]
    for name in LEFT_CORE_FOLDERS:
        folder = home / name
        paths += sorted(folder / entry for entry, _is_dir in _listing(folder, budget, folder)
                        if entry.endswith(".json") and not entry.startswith("."))
    return paths


# Files of a member profile's home the rest of the member-profile check has Hermes open, beside those of
# :data:`LEFT_CORE_FILES` (``.env`` and ``auth.json`` again: Hermes' toolset resolver looks for xAI credentials there,
# ``_composite_toolsets``): ``auth.lock`` (a lock Hermes opens beside ``auth.json``, never reads); and in
# :func:`home_paths` the manifests under ``plugins/`` and every file under ``skills/`` (Hermes' skill finder walks that
# tree, links followed, and reads each ``SKILL.md``). A contract test records every file the whole check opens with a
# blocking open and fails on one not named here.
HOME_FILES = ("auth.lock", "config.yaml.lock")      # the second beside config.yaml where Hermes writes it (1.0.6 and newer)
# Files of a member profile's home Hermes reads whole outside the check's own questions, before or in a member's turn:
# ``SOUL.md`` (``hermes_cli/config.py:_ensure_default_soul_md`` on the first load of the home's configuration in a
# process, the member-profile check's own included, without a time limit; ``agent/prompt_builder.py:load_soul_md`` in
# every routed Discord turn, which scans the whole text before it cuts it). The fremd review's third round of 4.2.5
# (executed on main, 1.0.6 and 0.23.2): 64 MiB there took a turn's prompt 52 to 84 s, a link to ``/dev/zero`` ended
# the process out of memory, a FIFO held the check; the look did not list the file. ``.op.env``: a second dotenv layer
# Hermes reads beside ``.env`` (``hermes_cli/env_loader.py``: it fills what ``.env`` leaves unset, in a process that
# runs in the profile and in the profile's secret-source hydration), found by the contract test that records what
# Hermes reads to prepare a member's turn; its names are checked like those of ``.env``.
# ``.managed`` (:data:`MANAGED_MARKER`): Hermes reads it on the first load of a home's configuration in a process, the
# member-profile check's own included, and whenever it writes the file (#738: a FIFO there held the check, and an apply
# with the configuration lock).
# Hermes main (a223631c1d15, ``tools/skill_revocation.py``) asks for each skill whether it was revoked since: from the saved
# list of the profile and from the record of what the skills hub installed (``.hub/lock.json``) of every folder at or above
# the skill, read whole while the check runs. Hermes writes both itself and they grow (the list it ships has 128 KB), so
# only what it may read of the home altogether bounds them (:data:`HOME_READ_BYTES`), not the bound of one file.
HUB_LOCK, REVOKED = (".hub", "lock.json"), ("cache", "revoked-skills.json")      # the last two parts of such a path
HOME_READ_FILES = ("SOUL.md", ".op.env", MANAGED_MARKER, "/".join(REVOKED), "/".join(HUB_LOCK),
                   "/".join(("skills", *HUB_LOCK)))

# Where Hermes keeps state of its own in a profile's home, which it opens by names that change with the release while it
# prepares and runs a member's turn, and which the check never has it read (#738, point 1: ``models_dev_cache.json`` at the
# top, prompt-cache routes, endpoint probes and token costs in ``cache/``, the desktop bot's lease; the session registry in
# ``runtime/`` and the index of sent messages in ``state/`` while a message is dispatched). What of it hangs Hermes is
# Hermes' to fix; what the check can say at no risk for a healthy profile is that an entry directly there is no file one
# can read: by kind, whatever its name, never opened (:func:`_state_unreadable`).
STATE_FOLDERS = ("", "cache", "bot-desktop", "runtime", "state")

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
# Hermes' copies of config.yaml (``hermes_cli/config_backups.py``: ``backups/config/config.yaml.<reason>.<time>``). Of each
# reason it reads the newest one whole, to compare the file with it before it makes the next (``backup_config``: ``good``
# after a file that parses, ``corrupt`` after one that does not, others before a change of its own); it parses one, the
# newest ``good`` one, when the file breaks (``load_newest_good_backup``: older ones are not tried). The same on 0.23.2,
# 1.0.6 to 1.0.8 and main. The rest it moves and removes by name only.
CONFIG_COPIES = "backups/config"
GOOD_COPY = "config.yaml.good."
_LEGACY_CORRUPT = re.compile(r"config\.yaml\.corrupt\..*\.bak", re.DOTALL)     # beside the file: moved there before it is read


def _yaml_name(name: str) -> bool:
    """Whether Hermes' readers take a file of that name as YAML (the suffix compared in any case, as
    ``gateway/status_phrases.py`` compares it)."""
    return name.lower().endswith(YAML_SUFFIXES)


def home_paths(home: Path, budget: Optional[_Budget] = None) -> list[Path]:
    """Every file of ``home`` the member-profile check has Hermes open, or opens itself with a blocking read:
    :func:`left_core_paths`, :data:`HOME_FILES`, :data:`HOME_READ_FILES`, ``plugin.yaml`` and ``plugin.yml`` of each
    folder under ``plugins/``,
    the YAML files Hermes reads in a member's turn (:func:`_home_yaml`), the copies of ``config.yaml`` it opens
    (:func:`_copies_read`), and every file under ``skills/``, walked as
    Hermes walks it, links followed, every path a link makes counted (each
    path Hermes' walk can take is one of these). A folder that cannot be listed is noted in ``budget`` (a new one of
    :data:`HOME_ENTRIES` without). Without recursion. Raises :class:`HomeTooLarge` where the entries listed exceed
    :data:`HOME_ENTRIES`, a folder is more than :data:`HOME_DEPTH` below ``skills/``, or a link under ``skills/`` leads to a folder it is in."""
    home = Path(home)
    budget = budget if budget is not None else _Budget()
    paths = left_core_paths(home, budget) + [home / name for name in HOME_FILES + HOME_READ_FILES]
    plugins = home / "plugins"
    folders = sorted(name for name, is_dir in _listing(plugins, budget, plugins) if is_dir)
    paths += [plugins / name / manifest for name in folders for manifest in MANIFESTS]
    # Hermes also reads the manifests of platform plugins under plugins/platforms/ of the home, as its resolver lists the
    # platforms' toolsets (hermes_cli/config.py:_platform_manifest_paths; the second review of this round)
    if "platforms" in folders:
        platforms = plugins / "platforms"
        found = sorted(name for name, is_dir in _listing(platforms, budget, platforms) if is_dir)
        paths += [platforms / name / manifest for name in found for manifest in MANIFESTS]
    paths += _home_yaml(home, budget) + _copies_read(home, budget)
    return list(dict.fromkeys(paths + _skill_files(home / "skills", budget)))


def _home_yaml(home: Path, budget: _Budget) -> list[Path]:
    """The YAML files at the top of ``home`` and in its :data:`HOME_YAML_FOLDERS` that are no folder (a link followed;
    what is no regular file :func:`_unreadable` names), each entry listed taken from ``budget``; ``config.yaml`` and
    the files :func:`left_core_paths` gives are left to them."""
    known = {home / name for name in LEFT_CORE_FILES}
    found = [home / name for name, is_dir in _listing(home, budget, home) if not is_dir and _yaml_name(name)]
    for folder in HOME_YAML_FOLDERS:
        found += [home / folder / name for name, is_dir in _listing(home / folder, budget, home / folder)
                  if not is_dir and _yaml_name(name)]
    return sorted(path for path in found if path not in known)


def _copies_read(home: Path, budget: _Budget) -> list[Path]:
    """The copies of ``config.yaml`` of ``home`` Hermes opens (:data:`CONFIG_COPIES`), as it picks them
    (``list_config_backups``: the regular files of a reason, links followed, the last by name), and those beside the file it
    moves there first. A reason is what stands before the next dot; Hermes has none that holds one."""
    copies = home / CONFIG_COPIES
    newest: dict[str, str] = {}
    for name, is_dir in _listing(copies, budget, copies):
        if not is_dir and name.startswith("config.yaml."):
            reason = name.split(".", 3)[2]
            if name > newest.get(reason, "") and os.path.isfile(copies / name):
                newest[reason] = name
    top = _listing(home, _Budget(sys.maxsize), home)       # a look has counted its entries already (:func:`_home_yaml`)
    beside = [home / name for name, is_dir in top if not is_dir and _LEGACY_CORRUPT.fullmatch(name)]
    return sorted([copies / name for name in newest.values()] + beside)


def _home_yaml_file(home: Path, path: Path) -> bool:
    """Whether ``path`` is one of :func:`_home_yaml`'s files of ``home`` (parsed whole by the look)."""
    if path.name.startswith(GOOD_COPY) and path.parent == home / CONFIG_COPIES:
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


def _kind(mode: int) -> Optional[str]:
    """What an entry of ``mode`` (``os.stat``) is where it is no regular file, else None."""
    return None if stat.S_ISREG(mode) else next((what for test, what in _KINDS if test(mode)), "no regular file")


@contextlib.contextmanager
def as_written_folder() -> Iterator[Path]:
    """An empty folder of the plugin's own (``plugin-data``, 0700) to ask Hermes about a file that is not written yet,
    removed afterwards. A process killed in between leaves it: the next call removes one older than ten minutes."""
    import tempfile

    base = plugin_data_dir()
    for left in base.glob("as-written-*"):
        with contextlib.suppress(OSError):
            if time.time() - left.stat().st_mtime > 600:
                shutil.rmtree(left, ignore_errors=True)
    folder = Path(tempfile.mkdtemp(prefix="as-written-", dir=base))
    try:
        yield folder
    finally:
        shutil.rmtree(folder, ignore_errors=True)


def config_as_written(home: os.PathLike | str, document: dict[str, Any]) -> bytes:
    """``config.yaml`` of ``home`` as :func:`write_config_raw` would leave it with ``document``, without touching it:
    Hermes' own writer (``atomic_config_replace``: it merges ``document`` into the file, comments kept, and lays it out
    anew) run on a copy of the file (:func:`as_written_folder`)."""
    try:
        from hermes_cli.config import atomic_config_replace
    except ImportError as exc:
        raise HermesUnavailable(f"hermes_cli.config.atomic_config_replace: {exc}") from exc
    source = config_path(home)
    with as_written_folder() as folder:
        path = config_path(folder)
        if source.is_file():
            shutil.copyfile(source, path)
            path.chmod(0o600)
        try:
            with home_override(folder):
                atomic_config_replace(path, document)
            return path.read_bytes()
        except Exception as exc:
            raise ConfigNotWritable(f"{source}: {exc}") from exc


def _in_one_line(document: dict[str, Any]) -> bytes:
    """``document`` as YAML of one line, which Hermes' loader reads as the same values: every text stands in double
    quotes, so none of them reads as anything but text (``on``, ``1:20``), and a character YAML takes for a line end or for
    not printable is escaped (JSON escapes only those below a space; the escape it has for one beyond U+FFFF is none of
    YAML's, so the others stay as they are)."""
    line = json.dumps(to_plain(document), ensure_ascii=False, default=str)
    return _NOT_AS_IT_IS.sub(lambda m: f"\\u{ord(m[0]):04x}", line).encode("utf-8", "replace") + b"\n"


_NOT_AS_IT_IS = re.compile("[\x7f-\x9f\u2028\u2029\ufffe\uffff]")


def prepared_unreadable(home: Path, document: dict[str, Any]) -> list[tuple[Path, str]]:
    """What :func:`home_unreadable` would find in ``home`` once its ``config.yaml`` holds ``document``: asked before an
    apply writes it (#731, point 2: a file just under a bound that the plugin's own entries push over it was written,
    and the profile then failed every check until someone cut the file down). ``document`` in one line, filled up with a
    comment to :data:`_WRITER_GROWTH` times what it and the file hold now, stands in for the file first: it has the same
    values and nesting and is larger than Hermes' writer makes it, so a home within the bounds with it needs no copy of
    the file. Only where that is beyond a bound (from about 130 KB on, an eighth of :data:`SMALL_FILE_LIMIT`, or near
    another one) is the file laid out as Hermes would write it (:func:`config_as_written`)."""
    try:
        size = os.stat(config_path(home)).st_size
    except OSError:
        size = 0
    line = _in_one_line(document) + b"# "
    stand_in = line + b"x" * (_WRITER_GROWTH * (size + len(line)) - len(line))
    if not home_unreadable(home, config=stand_in):
        return []
    return home_unreadable(home, config=config_as_written(home, document))


# How much larger than the file and its new content together a file can be that Hermes' writer lays out anew
# (``hermes_yaml.roundtrip_yaml``: mappings indented by 2, sequences by 4). What grows is indentation: a list in a list
# indented by one space a level comes out with four, a mapping with two; a comma in a flow list gets a space. A contract
# test holds documents made to grow against it (the largest, 3.2 times).
_WRITER_GROWTH = 4


@once
def home_unreadable(home: Path, *, config: Optional[bytes] = None) -> list[tuple[Path, str]]:
    """What keeps the member-profile check from asking Hermes about the profile whose home is ``home``, before it asks
    anything: ``(path, what)`` of a home beyond what the check walks (:func:`home_paths`: :data:`TOO_MANY`,
    :data:`TOO_DEEP`, :data:`LOOP`), else of each folder it cannot list (:data:`UNLISTED`: Hermes opens files in it by their
    names, which a process that may search a folder but not list it can do, so what is there cannot be looked at), and of each
    file of :func:`home_paths` that is no regular file
    (:func:`left_core_unreadable`; a FIFO in place of ``.env`` or ``auth.json`` stalled Hermes' toolset resolver, one in
    place of a ``SKILL.md`` its skill finder, executed on 1.0.5) or a file Hermes reads whole that is larger than
    :data:`SMALL_FILE_LIMIT` (:data:`TOO_LARGE`), else of each entry of Hermes' own state it could not read to an end
    (:func:`_state_unreadable`), else :func:`_beyond` (the files Hermes reads whole together, and the
    YAML of ``config.yaml``, of the manifests under ``plugins/`` and of each skill's frontmatter). ``config``: the content
    ``config.yaml`` is about to have, looked at in the place of the file's (:func:`prepared_unreadable`)."""
    home = Path(home)
    budget = _Budget()
    try:
        paths = home_paths(home, budget)
    except HomeTooLarge as exc:
        return [(exc.path, exc.what)]

    def whole(path: Path) -> bool:
        return read_whole(home, path)
    ours = config_path(home)
    if config is not None and len(config) > SMALL_FILE_LIMIT:
        return [(ours, TOO_LARGE)]
    return budget.named() + _unreadable([p for p in paths if config is None or p != ours], whole) \
        or _state_unreadable(home) or _beyond(paths, whole, ours, home / "plugins", home, config)


def _state_unreadable(home: Path) -> list[tuple[Path, str]]:
    """``(path, what it is)`` of each entry directly in :data:`STATE_FOLDERS` of ``home`` that Hermes could not read to an
    end if it opened it: a FIFO or a device (a link followed), a link into :data:`_VIRTUAL_ROOTS`, and a ``*.json``
    larger than all Hermes may read whole of a home (:data:`HOME_READ_BYTES`; Hermes reads its JSON whole). A folder is
    none, nor is a socket (an open of one fails at once; Hermes keeps some at the top). Each entry's kind comes from the
    listing; only links and ``*.json`` are looked at one by one. Every entry is looked at: these folders grow with use, so
    many entries are no finding (100 000 take about 0.2 s). One of these folders that is there and cannot be listed is
    :data:`UNLISTED`: Hermes opens what it keeps there by its name."""
    out: list[tuple[Path, str]] = []
    for name in STATE_FOLDERS:
        folder = home / name
        try:
            with os.scandir(folder) as entries:
                out += [(folder / entry.name, what) for entry in entries if (what := _state_kind(entry)) is not None]
        except OSError:
            if os.path.isdir(folder):
                out.append((folder, UNLISTED))
    return sorted(out)


def _state_kind(entry: os.DirEntry) -> Optional[str]:
    try:
        link = entry.is_symlink()
        json_file = entry.name.endswith(".json")
        if not link and not json_file and (entry.is_file(follow_symlinks=False) or entry.is_dir(follow_symlinks=False)):
            return None
        info = entry.stat()
    except OSError:
        return None                       # a link to nothing: Hermes' open fails too
    what = _kind(info.st_mode)
    if what in ("a folder", "a socket") or link and os.path.realpath(entry.path) == os.devnull:
        return None                       # an open of a socket fails, /dev/null reads as empty: nothing waits
    if what is None and link and _virtual(Path(entry.path)):
        return VIRTUAL
    return TOO_MUCH if what is None and json_file and info.st_size > HOME_READ_BYTES else what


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
    return budget.named() + _unreadable(files, whole) or _beyond(files, whole, None, None)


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
    but the locks of :data:`HOME_FILES` (which it opens and never reads) and, under ``skills/``, all but
    :data:`SKILL_INDEX_FILES` and :data:`HUB_LOCK`. A contract test records the files Hermes opens and fails on one this does not name."""
    home, path = Path(home), Path(path)
    if path.parent == home and path.name in HOME_FILES:
        return False
    return path.name in SKILL_INDEX_FILES or path.parts[-2:] == HUB_LOCK or home / "skills" not in path.parents


def left_core_unreadable(home: Path) -> list[tuple[Path, str]]:
    """``(path, what it is)`` of each file of ``home`` Hermes' left-core reading opens (:func:`left_core_paths`) that
    is there but no regular file (a link is followed, as Hermes follows it), is larger than :data:`SMALL_FILE_LIMIT`
    (Hermes reads each whole); or the folder of saved logins when it holds more than :data:`HOME_ENTRIES` or cannot be
    listed (:data:`UNLISTED`). Hermes opens these files without such a check: a FIFO without a writer stalls its reading,
    and :func:`left_core_installs` with it (executed on 1.0.5 for .env, auth.json, config.yaml, gateway.json and
    cron/jobs.json), a device is read without end. Asked before :func:`left_core_installs`, so that a check never waits
    on the home."""
    budget = _Budget()
    try:
        paths = left_core_paths(home, budget)
    except HomeTooLarge as exc:
        return [(exc.path, exc.what)]
    return budget.named() + _unreadable(paths, lambda _path: True)


def _unreadable(paths: list[Path], whole: Any) -> list[tuple[Path, str]]:
    """``(path, what it is)`` of each of ``paths`` that is there and no regular file (a link followed), or for which
    ``whole(path)`` (Hermes reads it whole) and that is larger than :data:`SMALL_FILE_LIMIT` (but a :data:`HUB_LOCK` or the
    :data:`REVOKED` list, which :func:`_beyond` counts with the rest). One that cannot be looked
    at (a folder above it this process may not search, a loop of links) is passed over: Hermes' open fails there too,
    and nothing waits."""
    out: list[tuple[Path, str]] = []
    for path in paths:
        try:
            info = os.stat(path)
        except OSError:
            continue
        if not stat.S_ISREG(info.st_mode):
            out.append((path, _kind(info.st_mode)))
        elif info.st_size > SMALL_FILE_LIMIT and whole(path) and path.parts[-2:] not in (HUB_LOCK, REVOKED):
            out.append((path, TOO_LARGE))
        elif whole(path) and _virtual(path):
            out.append((path, VIRTUAL))
    return out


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
            home: Optional[Path] = None, content: Optional[bytes] = None) -> list[tuple[Path, str]]:
    """``[(path, what)]`` where the regular files of ``paths`` Hermes reads whole (``whole(path)``) hold more than
    :data:`HOME_READ_BYTES` together (:data:`TOO_MUCH`, the file where they pass it), else of the first YAML document
    among them beyond what the check lets Hermes parse (:func:`_yaml_shape`): ``config`` (``config.yaml``), the manifests
    of the folders of ``plugins``, the YAML files of ``home`` Hermes reads in a turn (:func:`_home_yaml`) and the
    frontmatter of each of :data:`SKILL_INDEX_FILES`, read as Hermes reads it
    (``agent/skill_utils.py:parse_frontmatter``); the YAML parsed together is bounded by :data:`HOME_YAML_BYTES`. Each
    document is read without blocking, made into the text Hermes' readers make of it (a file they read two ways is
    :data:`TWO_WAYS`), and parsed by both parsers Hermes' loader loads with, events only (:func:`_yaml_shape`): nothing is
    built, so neither deep nesting nor an alias costs more than the text, and what
    one parser reads where the other stops is counted as Hermes would load it. What they come to is counted together
    (:class:`_Spent`): many files each within a bound cost a turn as one beyond it does. With ``home`` also what its ``.env``
    and ``.op.env`` cost (:func:`_env_shape`), and the references of ``config`` with the longest value they can stand for.
    ``content``: read in the place of ``config``'s. ``[]`` when none is."""
    total = 0
    for path in paths:
        if content is not None and path == config:
            total += len(content)
            if total > HOME_READ_BYTES:
                return [(path, TOO_MUCH)]
        elif whole(path):
            try:
                info = os.stat(path)
            except OSError:
                continue
            if stat.S_ISREG(info.st_mode):
                total += info.st_size
                if total > HOME_READ_BYTES:
                    return [(path, TOO_MUCH)]
    parsed, spent, longest = 0, _Spent(), 0
    if home is not None:
        path, what, longest = _env_shape(home)
        if what is not None:
            return [(path, what)]
    for path in paths:
        if path == config or (plugins is not None and path.name in MANIFESTS and plugins in path.parents) \
                or (home is not None and _home_yaml_file(home, path)):
            front = False
        elif path.name in SKILL_INDEX_FILES:
            front = True
        else:
            continue
        try:
            raw = content if content is not None and path == config else read_small(path)
        except (OSError, ValueError):
            continue                     # not there, or named above
        if raw.startswith(_TWO_MARKS):
            return [(path, TWO_WAYS)]    # Hermes' readers read it two ways (:data:`_TWO_MARKS`)
        # the text Hermes' readers make of the file (bytes that are no UTF-8 replaced, as the readers of skills do, where
        # the others fail; line ends as text mode reads them, universal newlines, so the frontmatter's fence is found
        # where Hermes finds it: the second review of 4.2.4, a SKILL.md with only CR line ends hid it)
        text = _hermes_text(raw, errors="replace")
        if front:
            text = _frontmatter(text)
            if text is None:
                continue                 # no frontmatter: Hermes parses nothing
        parsed += len(text)
        if parsed > HOME_YAML_BYTES:
            return [(path, TOO_MUCH)]
        what = _yaml_shape(text, spent)
        if what is None and path == config and spent.refs * longest > HOME_TEXT:
            what = ENV_TEXT
        if what is not None:
            return [(path, what)]
    return []


def _env_shape(home: Path) -> tuple[Path, Optional[str], int]:
    """``(file, finding, the longest value)`` of what ``home``'s ``.env`` and ``.op.env`` set (read in that order, the second
    for what the first leaves unset): :data:`ENV_NAMES`, :data:`ENV_SPACES`, or :data:`ENV_TEXT` where the values come to
    more than :data:`HOME_TEXT` characters together, each ``${...}`` filled in from the lines before it or from the
    environment, as Hermes fills it in (``hermes_cli/dotenv_parser.py:resolve_dotenv_assignments``; each line may name the
    one before it twice: 30 short lines are gigabytes). Counted, never written out, over the values Hermes' own parser gives
    as they are written (:func:`_env_assignments`): what a quote, an escape or an odd line end makes of a file is Hermes' to
    say. That parser is asked once the file has no form it takes too long over."""
    sizes: dict[str, int] = {}
    names = lines = total = 0
    path = home / ".env"
    for path in (home / ".env", home / ".op.env"):
        try:
            text = _env_text(read_small(path))
        except (OSError, ValueError):
            continue                      # not there, or another finding's (``restricted.env_check``)
        lines += len(text.splitlines())
        if lines > HOME_ENV_LINES:
            return path, ENV_NAMES, 0
        if sum(len(run) ** 2 for run in _ENV_SPACES.findall(text)) > HOME_TEXT:
            return path, ENV_SPACES, 0
        for name, value in _env_assignments(path, text):
            names += 1
            if names > HOME_ENV_NAMES:
                return path, ENV_NAMES, 0
            if value is None:
                continue
            if value.count("${") * len(value) > HOME_TEXT:          # its pattern tries each to the end of the value
                return path, ENV_TEXT, 0
            size = len(value) + sum(max(sizes.get(other, 0), len(os.environ.get(other, "")))
                                    for other in _ENV_NAMED.findall(value))
            total += size
            sizes[name] = max(size, sizes.get(name, 0))
            if total > HOME_TEXT:
                return path, ENV_TEXT, 0
    return path, None, max(sizes.values(), default=0)


def _env_text(data: bytes) -> str:
    """``data`` of a ``.env`` as Hermes decodes it (``hermes_cli/dotenv_parser.py:decode_dotenv_bytes``; 0.23.2 knows no
    UTF-16 and keeps a NUL, which only makes its text have fewer runs of spaces)."""
    if data.startswith((codecs.BOM_UTF16_LE, codecs.BOM_UTF16_BE)):
        with contextlib.suppress(UnicodeDecodeError):
            return data.decode("utf-16").replace("\0", "")
    try:
        text = data.decode("utf-8-sig")
    except UnicodeDecodeError:
        text = data.removeprefix(codecs.BOM_UTF8).decode("latin-1")
    return text.replace("\0", "")


def _env_assignments(path: Path, text: str) -> list[tuple[str, Optional[str]]]:
    """``(name, value as written)`` of each line of the ``.env`` at ``path`` that sets one, by Hermes' own parser
    (:func:`dotenv_loaded_values` names it). Without Hermes (the plugin's unit tests) by one that reads a file as people
    write it, from ``text``. Nothing where that parser fails: Hermes reads nothing of the file either, and
    ``restricted.env_check`` names it."""
    try:
        from hermes_cli.env_loader import _parse_dotenv_file
    except ImportError:
        return _as_people_write(text)
    try:
        return list(_parse_dotenv_file(path))
    except Exception:
        return []


def _as_people_write(text: str) -> list[tuple[str, Optional[str]]]:
    return [(found[1], next(value for value in found.groups()[1:] if value is not None)) for found in _ENV_LINE.finditer(text)]


_ENV_LINE = re.compile(r"""^[ \t]*(?:export[ \t]+)?([^\s=#]+)[ \t]*=[ \t]*(?:"([^"]*)"|'([^']*)'|([^\r\n]*))""", re.MULTILINE)
_ENV_NAMED = re.compile(r"\$\{([^}:]*)(?::-[^}]*)?\}")          # as python-dotenv has it
_ENV_SPACES = re.compile(r"[^\S\r\n]{2,}")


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


class _Spent:
    """What the YAML documents of one home come to together (:func:`_beyond`): ``values`` and characters of ``text`` with the
    aliases written out, what the loader has ``warned`` about, and the most ``refs`` of one document."""
    __slots__ = ("values", "text", "warned", "refs")

    def __init__(self) -> None:
        self.values = self.text = self.warned = self.refs = 0

    def most_of(self, others: Iterable["_Spent"]) -> "_Spent":
        """This, holding the most of each that any of ``others`` came to."""
        for name in self.__slots__:
            setattr(self, name, max(getattr(other, name) for other in others))
        return self


def _yaml_shape(text: str, spent: Optional[_Spent] = None) -> Optional[str]:
    """:data:`TOO_NESTED` when a collection of the YAML ``text`` is nested deeper than :data:`HOME_YAML_DEPTH`,
    :data:`TOO_MANY_VALUES` when a document holds more than :data:`HOME_VALUES` values once what its aliases repeat is
    counted each time it stands (each mapping, list, key and item counts), or holds itself (an alias inside its own
    anchor), and one of :data:`COSTLY` when it holds what
    costs its readers more than time in proportion to its length (:data:`HOME_NUMBER` and those after it); as either
    parser Hermes' loader
    loads with reads it (:func:`_yaml_parsers`); else None, also for text
    neither parser reads (Hermes' load fails on it too, and other findings name that). Counted from each parser's events,
    in one pass: the size of an anchored node is known when it ends. A parser that stops at an error has its events up
    to there counted: Hermes' C loader builds the nesting it reads before the error ends its load. Comments are in no
    event, and directives are read before the first: the lines of both are counted in ``text``, before a parser gets it
    (:func:`_comment_lines`, :func:`_directive_lines`). ``spent``: what the documents before it came to, which is added to."""
    spent = spent if spent is not None else _Spent()
    if text.count("#") > HOME_COMMENTS and _comment_lines(text) > HOME_COMMENTS:
        return COMMENTS
    if text.count("%") > HOME_DIRECTIVES and _directive_lines(text) > HOME_DIRECTIVES:
        return DIRECTIVES
    read: list[_Spent] = []
    for name, parse in _yaml_parsers():
        # The pure reader refuses a whole text with one character YAML calls not printable before its first event (the
        # second review of 4.2.4): such characters are read as spaces for it, which changes no collection; the C parser
        # reads the text as Hermes hands it over.
        source = text if name == "C" else _NOT_PRINTABLE.sub(" ", text)
        mine = _Spent().most_of([spent])
        try:
            what = _shape_of(parse(source), mine, text)
        except Exception:
            continue
        read.append(mine)
        if what is not None:
            return what
    if read:
        spent.most_of(read)
        return None
    # No parser read the whole text: closed by the count of what can open a collection, which bounds the nesting (a
    # text neither parser reads holds no real profile's settings).
    opening = text.count("[") + text.count("{") + text.count("- ") + text.count("? ")
    return TOO_NESTED if opening > 10 * HOME_YAML_DEPTH else None


def _comment_lines(text: str) -> int:
    """The most lines of ``text`` with nothing but a comment that follow each other, empty ones between them or not (a line
    ``# ...`` of a block of text counts as one: which it is only a parse tells)."""
    most = run = 0
    for line in text.splitlines():                  # every line end YAML knows is one of these
        line = line.lstrip(" \t")
        if line.startswith("#"):
            run += 1
            most = max(most, run)
        elif line:
            run = 0
    return most


def _directive_lines(text: str) -> int:
    """The lines of ``text`` a parser can take for a directive: those that start with ``%`` (a line within a text in quotes
    counts as one: which it is only a parse tells)."""
    return sum(line.startswith("%") for line in text.splitlines())


def _with_places(events: Iterable[Any]) -> Iterator[tuple[Any, int, int]]:
    """``(event, where the one before it ends, where the next one starts)``, as places in the text; raises where ``events``
    does, once the event before that is given."""
    def place(event: Any, mark: str) -> int:
        return getattr(getattr(event, mark, None), "index", None) or 0
    events = iter(events)
    event, before = next(events, None), 0
    while event is not None:
        try:
            after = next(events, None)
        except Exception:
            yield event, before, place(event, "end_mark")
            raise
        yield event, before, place(event, "end_mark") if after is None else place(after, "start_mark")
        event, before = after, place(event, "end_mark")


_COMMENT = re.compile("#[^\n\r\x85\u2028\u2029]*")          # to the end of its line


def _shape_of(events: Iterable[Any], spent: Optional[_Spent] = None, text: str = "") -> Optional[str]:
    """:func:`_yaml_shape` of one parser's ``events``, added to ``spent``; raises where the parser does (what it counted until
    then was within the bounds). ``text``: the document, for the comments, which are in no event: one with a ``#`` in a text
    counts as one."""
    spent = spent if spent is not None else _Spent()
    anchors: dict[Any, _Node] = {}
    stack: list[_Node] = []
    document = _Node(None, "document")              # what holds the document's own node
    folded = 0                                      # lines of the document's folded texts; an alias is written as one
    names: set[Any] = set()                         # the document's anchor names
    comments: Optional[list[int]] = None            # where each comment starts, looked for once a block has an anchor
    for event, before, after in _with_places(events):
        kind = type(event).__name__
        above = stack[-1] if stack else document
        tag, anchor = _tag(event), getattr(event, "anchor", None)
        if anchor is not None and kind != "AliasEvent":
            spent.warned += anchor in names         # once where it stands, not for an alias of it
            if spent.warned > HOME_WARNED:
                return WARNED
            names.add(anchor)
        if kind in ("MappingStartEvent", "SequenceStartEvent"):
            if len(stack) >= HOME_YAML_DEPTH:
                return TOO_NESTED
            if tag in _VALUE_TAGS:
                return TAGGED_BLOCK           # a loader takes the value of its key ``=`` (YAML 1.1) for the block
            if kind == "SequenceStartEvent" and above.key_next():
                return LIST_AS_KEY            # a tuple to Python, whose hash is made of its items'
            stack.append(_Node(anchor, "mapping" if kind == "MappingStartEvent" else "list", text=len(tag or ""),
                               start=before, copies=above.copies or anchor is not None))
            continue
        if kind in ("MappingEndEvent", "SequenceEndEvent"):
            node = stack.pop()
            node.values += 1
            if node.copies:                   # it is in an anchored block, or is one
                if comments is None:
                    comments = [found.start() for found in _COMMENT.finditer(text)]
                held = bisect.bisect_left(comments, after) - bisect.bisect_left(comments, node.start)
                node.squares += node.nodes * (node.nodes + held) if node.kind == "list" else 0
                node.copied += node.values + node.squares + held if node.anchor is not None else 0
            above = stack[-1] if stack else document
        elif kind == "ScalarEvent":
            value = event.value
            plain = tag is None and bool(event.implicit[0])           # what it is, its form says
            if len(value) > HOME_NUMBER and (tag in _NUMBER_TAGS or plain and _NUMBER.fullmatch(value)):
                return LONG_NUMBER
            if event.style == ">":
                folded += event.end_mark.line - event.start_mark.line
                if folded > HOME_FOLDED:
                    return FOLDED
            if plain and _NO_DOT.fullmatch(value):
                spent.warned += 1
                if spent.warned > HOME_WARNED:
                    return WARNED
            what = "merge" if value == "<<" or tag == _MERGE_TAG else \
                "number" if plain and _NUMBER.fullmatch(value) else "value"         # one with a tag counts among those
            node = _Node(anchor, what, values=1, text=len(value) + len(tag or ""), refs=value.count("${"),
                         tagged=getattr(event, "tag", None) is not None or plain and value in _NOT_A_NUMBER)
        elif kind == "AliasEvent":
            if any(open_.anchor is not None and open_.anchor == anchor for open_ in stack):
                return TOO_MANY_VALUES       # an alias inside its own anchor: expands without end
            node = anchors.get(anchor) or _Node(None, "value", values=1)
            if node.kind == "list" and above.key_next():
                return LIST_AS_KEY
        else:
            if kind == "DocumentEndEvent":
                if document.copied > HOME_COPIED:       # asked last: blocks that expand too far are named as that
                    return COPIED
                spent.values += document.values
                spent.text += document.text
                spent.refs = max(spent.refs, document.refs)
                document, folded, names = _Node(None, "document"), 0, set()
            continue
        if kind != "AliasEvent" and node.anchor is not None:
            anchors[node.anchor] = node
        key, merged = above.key_next(), above.merging
        above.merging = key and node.kind == "merge"
        above.nodes += 1
        above.values += node.values
        above.text += node.text
        above.refs += node.refs
        above.tagged += node.tagged
        above.odd_keys += node.odd_keys + (key and node.kind == "number")
        above.merges += node.merges + above.merging + (node.nodes if merged and node.kind == "list" else 0)
        above.squares += node.squares
        above.copied += node.copied if kind != "AliasEvent" else 0          # the writer copies the block, not each alias
        for count, bound, what in ((spent.values + above.values, HOME_VALUES, TOO_MANY_VALUES),
                                   (spent.text + above.text, HOME_TEXT, TOO_MUCH_TEXT), (above.refs, HOME_REFS, REFS),
                                   (above.tagged, HOME_TAGGED, TAGGED), (above.odd_keys, HOME_NUMBER_KEYS, NUMBER_KEYS),
                                   (above.merges, HOME_MERGES, MERGES)):
            if count > bound:
                return what
    return None


class _Node:
    """A node of a YAML document while its events are counted (:func:`_shape_of`): what it is (``kind``: a ``mapping``, a
    ``list``, a plain ``number``, a ``merge`` key's ``<<``, any other ``value``), what it holds, aliases expanded
    (``values``, characters of ``text``, its tags' among them, ``refs``, ``tagged`` values, keys that are numbers,
    ``odd_keys``, and ``merges``), and how many ``nodes`` stand directly in it so far, the last a merge key (``merging``).
    Of a block that Hermes' writer ``copies``, since it or one around it has an anchor: where it starts, what its lists cost
    (``squares``) and what is ``copied`` for the anchored blocks in it (:data:`HOME_COPIED`)."""
    __slots__ = ("anchor", "kind", "values", "text", "refs", "tagged", "nodes", "odd_keys", "merges", "merging", "start",
                 "copies", "squares", "copied")

    def __init__(self, anchor: Any, kind: str, *, values: int = 0, text: int = 0, refs: int = 0, tagged: int = 0,
                 start: int = 0, copies: bool = False) -> None:
        self.anchor, self.kind, self.start, self.copies = anchor, kind, start, copies
        self.values, self.text, self.refs, self.tagged = values, text, refs, int(tagged)
        self.nodes = self.odd_keys = self.merges = self.squares = self.copied = 0
        self.merging = False

    def key_next(self) -> bool:
        """Whether the next node in it is a key (keys and values take turns)."""
        return self.kind == "mapping" and self.nodes % 2 == 0


def _tag(event: Any) -> Optional[str]:
    """The tag ``event``'s node is written with, None without one; ``!`` leaves a plain scalar to its form, as no tag."""
    tag = getattr(event, "tag", None)
    return None if tag is None or str(tag) == "!" else str(tag)


_YAML_TAG = "tag:yaml.org,2002:"
_MERGE_TAG = _YAML_TAG + "merge"
_NUMBER_TAGS = frozenset({_YAML_TAG + "int", _YAML_TAG + "float"})
_VALUE_TAGS = _NUMBER_TAGS | {_YAML_TAG + name for name in ("str", "bool", "null", "binary", "timestamp", "merge", "value")}
# The form of every number of YAML 1.1 and 1.2 in ruamel and PyYAML: whole numbers in each base, base 60 among them, and
# floats, each starting like one (what only this takes is text to them).
_NUMBER = re.compile(r"(?=[-+.0-9])[-+]?(?:0b[01_]+|0x[0-9a-fA-F_]+|0o[0-7_]+|[0-9_]+(?::[0-9_]+)*(?:\.[0-9_]*)?"
                     r"(?:[eE][-+]?[0-9]+)?|\.[0-9_]+(?:[eE][-+]?[0-9]+)?)")
_NOT_A_NUMBER = frozenset({".nan", ".NaN", ".NAN"})
_NO_DOT = re.compile(r"[-+]?[0-9][0-9_]*[eE][-+]?[0-9]+")          # a float whose loader warns that YAML 1.1 wants a dot in it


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


# Characters YAML 1.1 does not take as printable (ruamel's and PyYAML's ``Reader.NON_PRINTABLE``).
_NOT_PRINTABLE = re.compile("[^\x09\x0A\x0D\x20-\x7E\x85\xA0-\uD7FF\uE000-\uFFFD\U00010000-\U0010FFFF]")


def config_unreadable(home: Path) -> list[tuple[Path, str]]:
    """:func:`home_unreadable` for ``config.yaml`` of ``home`` alone (no regular file, too large, a link into
    :data:`_VIRTUAL_ROOTS`, YAML nested too deep or expanding too far): for a reader of only that file, such as the
    withdrawal's timer, before it has Hermes' reader parse it."""
    path = config_path(home)

    def whole(_path: Path) -> bool:
        return True
    return _unreadable([path], whole) or _beyond([path], whole, path, None)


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
    recover_left_core_in``). ``[]`` without Hermes. Raises :class:`LeftCoreBlocked`, before Hermes is asked, where a file of
    the home its reading opens is no regular file (:func:`left_core_unreadable`), and :class:`LeftCoreUnknown`, by cause,
    where Hermes cannot answer or its rows cannot be read (:func:`_left_core_rows`)."""
    table = _left_core_rows()
    if not table:
        return []
    try:
        from hermes_cli.left_core_migration import feature_in_use
    except Exception as exc:
        raise LeftCoreUnknown(True, exc) from exc
    unreadable = left_core_unreadable(Path(home))
    if unreadable:
        raise LeftCoreBlocked(unreadable)
    try:
        rows = [(row, str(row.plugin), str(getattr(row, "label", "") or row.plugin)) for row in table]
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


_WRITTEN_WHILE_READ = frozenset({"backups", "cache", "logs"})


def left_core_installs_as_written(home: Path, document: dict[str, Any]) -> list[tuple[str, str]]:
    """:func:`left_core_installs` of ``home`` as it will be once its ``config.yaml`` holds ``document``, nothing written
    there. Hermes says yes or no to a feature, never why, and a home can use one for two reasons (Spotify: the toolset in
    the Discord row an apply replaces, and a login in ``auth.json``), so what stays is asked of Hermes, not guessed: about
    a folder of the same name whose ``config.yaml`` is ``document`` and whose other entries are links to those of
    ``home`` (:func:`as_written_folder`), but for the folders Hermes writes while it reads a home
    (:data:`_WRITTEN_WHILE_READ`: its copy of the file it parsed is not to land among the profile's own). Hermes reads
    nothing but the files of the folder it is asked about (``feature_in_use`` with ``process_env=False``; 0.23.2, 1.0.6 to
    1.0.8 and main). Raises as :func:`left_core_installs`, and ``OSError`` where that folder cannot be made."""
    home = Path(os.path.abspath(home))
    with as_written_folder() as folder:
        stand_in = folder / home.name
        stand_in.mkdir()
        for name in os.listdir(home):
            if name != "config.yaml" and name not in _WRITTEN_WHILE_READ:
                os.symlink(home / name, stand_in / name)
        config_path(stand_in).write_bytes(_in_one_line(document))
        return left_core_installs(stand_in)


@dataclass(frozen=True)
class PluginProvider:
    """A model provider that left Hermes' core for a catalog plugin (:func:`left_core_providers`): the plugin, Hermes'
    label for it, the provider names it registers (ids and aliases, lower case), the .env names that are its own, and
    whether Hermes counts the home as using it."""
    plugin: str
    label: str
    names: frozenset[str]
    env: frozenset[str]
    used: bool


def left_core_providers(home: Path) -> list[PluginProvider]:
    """The model providers a plugin supplies since they left Hermes' core, by Hermes' own table
    (``hermes_cli.left_core_migration.LEFT_CORE``, the rows with ``providers``: Google and GitHub Copilot on main
    7945d567ccb), each with whether Hermes counts the profile whose home is ``home`` as using it (``feature_in_use``, the
    home's files only). Without its plugin such a name resolves to no provider (``provider_left_core``: no other source
    may stand in for it). ``[]`` where Hermes cannot answer (a finding of :func:`left_core_installs`, asked before)."""
    try:
        table = _left_core_rows()
        from hermes_cli.left_core_migration import feature_in_use
    except Exception:
        return []
    if left_core_unreadable(Path(home)):
        return []
    out = []
    try:
        for row in table:
            names = frozenset(str(n).strip().lower() for n in getattr(row, "providers", ()) or ())
            if names:
                env = frozenset(str(n) for key in ("secret_env", "private_env") for n in getattr(row, key, ()) or ())
                out.append(PluginProvider(str(row.plugin), str(getattr(row, "label", "") or row.plugin), names, env,
                                          bool(feature_in_use(row, Path(home), process_env=False))))
    except Exception:
        return []
    return out


def fallback_providers(config: dict[str, Any]) -> list[str]:
    """The provider of each usable entry (one with a provider and a model) of the fallback chain Hermes walks when the
    main provider of ``config`` does not resolve (``hermes_cli.fallback_config.get_fallback_chain``, as
    ``hermes_cli/runtime_provider.py:resolve_runtime_with_fallback`` takes them), lower case; ``[]`` where Hermes cannot
    say."""
    try:
        from hermes_cli.fallback_config import get_fallback_chain

        return [str(entry.get("provider")).strip().lower() for entry in get_fallback_chain(config)
                if str(entry.get("provider") or "").strip() and str(entry.get("model") or "").strip()]
    except Exception:
        return []


def names_own_endpoint(provider: str, config: dict[str, Any]) -> bool:
    """Whether ``provider`` names an endpoint of ``config``'s own ``providers:`` or ``custom_providers:``, which Hermes
    takes before any provider of that name (``hermes_cli.runtime_provider_custom.named_custom_provider_config_path``)."""
    try:
        from hermes_cli.runtime_provider_custom import named_custom_provider_config_path

        return named_custom_provider_config_path(provider, config) is not None
    except Exception:
        return False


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


def gateway_config_of(home: os.PathLike | str) -> Any:
    """:func:`effective_gateway_config` with what the ``.env`` of ``home`` sets, as the gateway that starts there has it, also
    where this command runs in another profile. The environment is what it was afterwards. For the CLI only, too."""
    from agent.secret_scope import build_profile_secret_scope

    before = dict(os.environ)
    try:
        os.environ.update(build_profile_secret_scope(Path(home)))
        return effective_gateway_config(home)
    finally:
        os.environ.clear()
        os.environ.update(before)


# ── the running gateway ──────────────────────────────────────────────────────────────────────────────

def live_gateway_pid(home: os.PathLike | str) -> Optional[int]:
    """PID of the gateway that serves ``home`` (Hermes' verified liveness reader). None is no proof that none runs: Hermes
    names none in another container either, or where a read fails (:func:`dsp.managed.running.unnamed`)."""
    try:
        from gateway.status import live_gateway_pid_for_home
    except ImportError as exc:
        raise HermesUnavailable(f"gateway.status.live_gateway_pid_for_home: {exc}") from exc
    try:
        pid = live_gateway_pid_for_home(Path(home))
    except Exception:
        return None
    return int(pid) if pid else None


def serves_no_bot(home: os.PathLike | str, pid: int) -> bool:
    """Whether the gateway ``pid`` of ``home`` is one without a bot, as Hermes starts it for the sessions of its dashboard and
    command line (``gateway run --sessions-only``): by its own command line, or by the one Hermes wrote down."""
    with contextlib.suppress(Exception):
        import psutil  # type: ignore

        if "--sessions-only" in psutil.Process(int(pid)).cmdline():
            return True
    try:
        from gateway.run_sessions_only import running_gateway_is_sessions_only

        return bool(running_gateway_is_sessions_only(Path(home), int(pid)))
    except Exception:  # noqa: BLE001 -- an older Hermes has none
        return False


def gateway_lock(home: os.PathLike | str) -> tuple[Optional[bool], Optional[int]]:
    """``home``'s ``gateway.lock``, which a gateway holds as long as it runs: whether a process does (``gateway.status``; a lock
    answers across containers, where a process id says nothing), None where that cannot be told; and the number of the file.
    That nobody holds the file that is there, or that there is none, does not say that none runs: the one it holds may have
    been taken away (:func:`last_state`)."""
    path = Path(home) / "gateway.lock"
    try:
        number = path.stat().st_ino
    except FileNotFoundError:
        return False, None
    except OSError:
        return None, None
    try:
        from gateway.status import is_gateway_runtime_lock_active

        return bool(is_gateway_runtime_lock_active(path)), number
    except Exception:
        return None, number


def own_gateway_lock(home: os.PathLike | str) -> Optional[int]:
    """In a gateway: the number of ``home``'s ``gateway.lock``, the file it holds, asked as another process would. None where the
    one that is there is another by now (someone put a copy in its place, which nobody holds), or where the system has no such
    lock (Windows)."""
    try:
        import fcntl

        with (Path(home) / "gateway.lock").open(encoding="utf-8") as file:
            try:
                fcntl.flock(file, fcntl.LOCK_SH | fcntl.LOCK_NB)          # given back as the file is closed
            except BlockingIOError:
                return os.fstat(file.fileno()).st_ino
    except (ImportError, OSError):
        pass
    return None


STATE_FILE = "gateway_state.json"
GATEWAY_FILES = ("gateway.lock", "gateway.pid", STATE_FILE)          # what a gateway leaves in its home


def last_state(home: os.PathLike | str) -> tuple[Optional[tuple[Any, Any]], Optional[bool]]:
    """Of the gateway that wrote ``home``'s :data:`STATE_FILE` last: the process it names (its number, and its start as Hermes
    writes it: :func:`process_mark`), None where none can be read; and whether it has ended, None where that cannot be told.

    It has where nobody wrote the file for longer than Hermes grants one that runs (``runtime_status_is_stale``): a gateway
    writes it with each round of its housekeeping, once a minute, and anew where it is gone. The time is the file's own, not the one written in it, which a copy put
    back keeps; for a file that is not there, that of its folder (:func:`_file_times`). It has at once where the file says
    "stopped", is as that gateway left it, and ``gateway.pid`` is gone, too. A process seen or not seen here says nothing: it
    can be one of another container."""
    path = Path(home) / STATE_FILE
    try:
        from gateway.status import runtime_status_is_stale

        changed = max(_file_times(path)) / 1e9
        ended = bool(runtime_status_is_stale({"updated_at": datetime.fromtimestamp(changed, timezone.utc).isoformat()}))
    except (ImportError, OSError, ValueError):
        return None, None
    try:
        said = json.loads(read_small(path).decode("utf-8-sig"))
        process = said["pid"], said.get("start_time")
        stopped = said.get("gateway_state") == "stopped" and \
            abs(datetime.fromisoformat(said["updated_at"]).timestamp() - changed) < MARGIN
    except (OSError, ValueError, KeyError, TypeError, AttributeError):
        return None, ended
    return process, ended or stopped and absent(Path(home) / "gateway.pid")


def ended_itself(home: os.PathLike | str) -> Optional[tuple[Any, Any]]:
    """The process that wrote into ``home``'s :data:`STATE_FILE` that it stopped (as :func:`last_state` names it), where the file is
    as it left it and ``gateway.pid`` is gone, too; None otherwise. That holds however long ago it was, and after the machine was
    started anew."""
    path = Path(home) / STATE_FILE
    try:
        said = json.loads(read_small(path).decode("utf-8-sig"))
        if said["gateway_state"] == "stopped" and absent(Path(home) / "gateway.pid") and \
                abs(datetime.fromisoformat(said["updated_at"]).timestamp() - max(_file_times(path)) / 1e9) < MARGIN:
            return said["pid"], said.get("start_time")
    except (OSError, ValueError, KeyError, TypeError, AttributeError):
        pass
    return None


def supplied(home: os.PathLike | str) -> dict[str, str]:
    """In a gateway: what a secret source gave it, which another process may not reach."""
    try:
        from hermes_cli.env_loader import get_secret_source_values
    except ImportError:
        return {}
    return {str(name): str(value) for name, value in get_secret_source_values(Path(home)).items()}


def absent(path: os.PathLike | str) -> bool:
    """Whether nothing is there; False also where that cannot be told, which ``Path.exists`` answers like a missing file."""
    try:
        os.lstat(path)
    except (FileNotFoundError, NotADirectoryError):
        return True
    except OSError:
        pass
    return False


def process_mark(pid: int) -> Any:
    """When process ``pid`` started, as Hermes writes it into a gateway's files; None where it does not say."""
    try:
        from gateway.status import get_process_start_time

        return get_process_start_time(int(pid))
    except Exception:
        return None


def system_start() -> Optional[str]:
    """Which system this is, since it was started last: the same in every container on it. None where that cannot be told."""
    if not CONTAINERS:
        return platform.node() or None
    try:
        return Path("/proc/sys/kernel/random/boot_id").read_text(encoding="ascii").strip() or None
    except OSError:
        return None


CONTAINERS = sys.platform.startswith("linux")        # a process id can be one of another container, which says nothing here


def process_runs(pid: int, started_at: Optional[float]) -> Optional[bool]:
    """Whether the process ``pid`` that started at ``started_at`` runs among those this process can see; None where that cannot be
    told, also where one of that number runs that started at another time (a clock set anew moves it)."""
    try:
        import psutil  # type: ignore
    except ImportError:
        return None
    try:
        process = psutil.Process(int(pid))
        if process.status() == psutil.STATUS_ZOMBIE:
            return False
        return True if started_at is not None and abs(process.create_time() - started_at) < MARGIN else None
    except psutil.NoSuchProcess:
        return False
    except Exception:
        return None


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
    """``keys`` from the environment process ``pid`` was started with (psutil), or None when it cannot be read. Without what
    a gateway before it had exported from config.yaml and handed on (:func:`exported_from_config`)."""
    try:
        import psutil  # type: ignore
    except ImportError:
        return None
    try:
        env = psutil.Process(int(pid)).environ()
    except Exception:
        return None
    return {k: str(env[k]) for k in keys if k in env and not exported_from_config(k, env)}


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


def hook_wait() -> Optional[float]:
    """The seconds a hook of this turn may wait: half of what Hermes gives it (``hermes_cli.plugins.
    _resolve_hook_callback_timeout``: ``plugins.hook_callback_timeout`` of the profile, not on the published API); None where
    Hermes sets no limit, 0 where it cannot be asked."""
    try:
        from hermes_cli.plugins import _resolve_hook_callback_timeout

        limit = float(_resolve_hook_callback_timeout())
    except Exception:
        return None if not hermes_available() else 0.0
    return limit / 2 if limit > 0 else None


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


_REGISTERED: Optional[frozenset[str]] = None


def registered_toolsets(names: Optional[Iterable[str]]) -> None:
    """Take ``names`` for the plugin toolsets :func:`toolset_names` counts, instead of asking this process: the checker's
    process answers for the one that asks it (the gateway, whose plugins a member's turn could get a toolset from), and
    loading every plugin of the default profile to learn the same would take longer than the check."""
    global _REGISTERED
    _REGISTERED = None if names is None else frozenset(str(name) for name in names)


def plugin_toolset_names() -> Optional[frozenset[str]]:
    """The toolsets of the plugins loaded in this process (:func:`toolset_names`); None where they cannot be asked for."""
    try:
        from hermes_cli.tools_config import _get_plugin_toolset_keys

        return frozenset(str(key) for key in _get_plugin_toolset_keys())
    except Exception:
        return None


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
        return frozenset(own | (_REGISTERED if _REGISTERED is not None else {str(k) for k in _get_plugin_toolset_keys()}))
    except Exception:
        return None


def effective_config(config: dict[str, Any], *, distinct: bool = True) -> Optional[dict[str, Any]]:
    """``config`` (a profile's ``config.yaml`` as plain data, as written) the way Hermes loads it for a routed turn:
    ``${VAR}`` references expanded, the administrator's managed overlay applied over every leaf, root model keys
    moved under ``model`` (``hermes_cli.config_effective._effective``, the pipeline of ``load_user_config_effective``
    that the gateway reads a routed profile with, ``gateway/run.py:_load_gateway_config``, applied to data in memory:
    without reading the file again, its last-good recovery or the backup it writes). Not on the published plugin
    API, and there is no public way to ask what Hermes makes of a profile's file; read-only. None without Hermes or
    when it fails (``distinct`` as for :func:`to_plain`). Values stay in memory: callers show paths only."""
    try:
        from hermes_cli.config_effective import _effective
    except ImportError:
        return None
    try:
        out = _effective(dict(config))
        return to_plain(out, distinct=distinct) if isinstance(out, dict) else None
    except Exception:
        return None


def as_loaded(document: Any) -> Any:
    """The bot profile's ``document`` as Hermes loads it (:func:`effective_config`): a user, a role or an allow-all that only
    a ``${VAR}`` or the administrator's managed overlay sets is not in the file as written, and Hermes lets people in by it.
    ``document`` itself where Hermes cannot say."""
    loaded = effective_config(to_plain(document or {}, distinct=False), distinct=False)
    return document if loaded is None else loaded


def managed_env_values() -> Optional[dict[str, str]]:
    """The administrator's managed ``.env`` (``hermes_cli.managed_scope.load_managed_env``: ``HERMES_MANAGED_DIR`` or
    ``/etc/hermes``), which Hermes lays over every profile's secret scope, the member profile's included
    (``agent.secret_scope.build_profile_secret_scope``). Not on the published plugin API; read-only. ``{}`` without
    Hermes or a managed scope; None when it cannot be read. Values stay in memory: callers show names only."""
    try:
        from hermes_cli.managed_scope import load_managed_env
    except ImportError:
        return None if hermes_available() else {}
    try:
        return {str(k): str(v) for k, v in (load_managed_env() or {}).items()}
    except Exception:
        return None


@once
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
    None when the folder cannot be listed or a file cannot be read or parsed (the caller fails closed)."""
    folder = bundles_dir(home)
    try:
        if not stat.S_ISDIR(os.stat(folder).st_mode):
            return frozenset()
        os.listdir(folder)                 # a glob over a folder that cannot be listed finds nothing and says nothing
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
            # reads two ways, or beyond what the check has its loader parse, cannot be listed
            text = _hermes_text(read_small(path))
            if text is None or _yaml_shape(text) is not None:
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


def visible_text(text: str) -> str:
    """``text``, which a model wrote, as Hermes sends it: without the thoughts and tool calls some models write into it
    (``agent.agent_runtime_helpers.strip_think_blocks``, read-only; not on the published plugin API). ``text`` itself where
    it cannot be asked."""
    try:
        from agent.agent_runtime_helpers import strip_think_blocks

        return str(strip_think_blocks(None, text)) if "<" in text else text
    except Exception:
        return text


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
    changed = sorted(k for k, v in values.items() if k not in node or not same(to_plain(node[k], distinct=False), v))
    if not changed:
        return []
    for key in changed:
        node[key] = values[key]
    write_config_raw(home, document)
    after = read_config_raw(home)
    stored = (((after.get("plugins") or {}).get("entries") or {}).get(PLUGIN) or {}).get("settings") or {}
    wrong = sorted(k for k in values if not same(to_plain(stored.get(k), distinct=False), values[k]))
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


@functools.lru_cache(maxsize=1)
def config_version() -> Optional[int]:
    """The version of ``config.yaml`` this Hermes writes (``hermes update`` rewrites the file of every profile that has an
    older one or none); None without Hermes."""
    found = (default_config() or {}).get("_config_version")
    return found if isinstance(found, int) else None


@functools.lru_cache(maxsize=1)                        # Hermes' code does not change under a running process
def proxy_mode() -> Optional[bool]:
    """Whether this Hermes can hand the turns of one profile to another server and read its address per profile
    (``gateway.proxy_url``, ``gateway/run_turn.py:_get_proxy_url``; documented under "Proxy Mode"). There is no way to ask
    but its source; None where that cannot be read."""
    import importlib.util

    spec = importlib.util.find_spec("gateway")
    for folder in (spec.submodule_search_locations or []) if spec else []:
        try:
            text = (Path(folder) / "run_turn.py").read_text(encoding="utf-8")
        except OSError:
            continue
        return 'get_secret("GATEWAY_PROXY_URL")' in text and "_run_agent_via_proxy(" in text
    return None if spec is None else False
