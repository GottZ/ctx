"""What a member profile's ``config.yaml`` may carry: an allowlist of key paths. Pure data and pure functions.

A member's turn runs with the routed profile's configuration (``gateway/run_turn.py:805-826``), so every key
in it either reaches that turn or does not. Each dotted key path is in one of four classes:

* **required**: the plugin writes the value when it prepares the profile (``desired.member_wish``) and the
  path must hold exactly that value; a list the plugin writes entry by entry (``agent.disabled_toolsets``: every
  toolset Hermes could give a member's Discord turn but the plugin's) must hold at least those entries; one that not
  every Hermes has (``Required.where_known``) may be missing where the running Hermes does not have it;
* **allowed**: may be there; some rules refuse particular values (``context.engine`` other than Hermes'
  compressor, a Codex app-server runtime, a provider command);
* **locked**: never allowed, not even by the operator (``member_profile_keys``): it runs host commands, sends
  members' text elsewhere, adds tools, or puts host content into members' turns;
* **not classified**: everything else, including every key a newer Hermes adds. Each one is a finding until
  someone classifies it here, or the operator allows it for their installation.

Paths are dotted, ``*`` stands for one key. A rule covers the node it names and everything below it; the most
specific rule wins (more segments, then fewer ``*``, then *locked* over *allowed*), so ``hooks`` can be locked
while ``hooks.output_spill.enabled`` is allowed. A list is one value, read whole by its rule. So is a mapping below
a locked rule, except where Hermes reads a block of settings there (``Rule.blocks``: ``hooks``, ``secrets`` and
``secrets.<manager>``, a platform block, ...): everywhere else Hermes reads one value, a switch, a text, a number or a
list, and a non-empty mapping is on for it (``is_truthy_value``, ``bool``) or its keys are what it reads (a
launcher's argv, a command's text, a skill variable's text).

An empty value (``null``, ``""``, ``[]``, ``{}``) is what Hermes does without the key only in part: Hermes lays a
profile's file over its defaults key by key (``hermes_cli/config.py:_deep_merge``, applied at
``hermes_cli/config_store.py:88``, main 7945d567ccb, the same on 0.23.2): ``null`` over a block of defaults is ignored
and ``{}`` changes nothing in it, any other value there that is no mapping takes the place of the whole block, and an
empty value at a key whose default is no block takes the place of that default. So

* at a key a rule reads, an empty value is no finding (each rule's reader was looked at: it reads one as the key's
  absence or as off), nor is ``false`` at a locked switch, except where a required value is missing and in
  ``approvals.tools``, whose rule reads empty values too (``Rule.refuse_empty``);
* a block the allowlist reads key by key (a node with rules below it and none of its own, ``agent``, ``stt``,
  ``plugins.entries.<plugin>``, or one with a ``Rule.block``, ``stt.openai``) passes only as a block of settings or as
  nothing (``null``, ``{}``), whatever the operator allows: any other value takes the place of all its defaults and
  escapes the reading key by key;
* at a deliberately unclassified key (:data:`UNCLASSIFIED_KNOWN`) an empty value is no finding only where it leaves
  Hermes' own default standing or Hermes has none (:func:`_as_absent`; at the keys of :data:`SET_WHEN_EMPTY` it is one);
* a mapping that holds a key is no empty value, also where the key holds nothing: at a key left to the operator whose
  default is no block it is a finding, and a rule that looks at values looks at it whole;
* at every other key no rule reads, a finding, as any value there.

The source references (``file:line``) are to Hermes main ``1c995639`` unless a rule's comment names a later
commit; the per-key reasoning is in the four classification reports of the 4.1.0 design.
``tests/contract/test_config_keys.py`` checks that every key of the tested Hermes' ``DEFAULT_CONFIG`` (and every
subkey of a mixed block) is classified here, and that every key and default value of it, at any depth, is one this
classification was checked against (``tests/contract/hermes_defaults.json`` names each Hermes, ``refs``: 0.23.2, 1.0.4 to
1.0.6, 1.0.8, 1.1.0 to 1.1.2 and main up to cfa7979e4503).
"""

from __future__ import annotations

import ast
import math
import re
from dataclasses import dataclass, field, replace
from types import MappingProxyType
from typing import Any, Callable, Collection, Iterable, Mapping, Optional, Union

from ..plain import NotText, plain_key
from .desired import MEMBER_TOOLSETS, PLUGIN

LOCKED = "locked"
REQUIRED = "required"
ALLOWED = "allowed"
UNCLASSIFIED = "unclassified"

Path_ = tuple[str, ...]


def split(path: str) -> Path_:
    return tuple(str(path).split("."))


def dotted(path: Iterable[str]) -> str:
    """``path`` as text, for a reader: a key that holds a dot stands in quotes (``approvals."a.b"``), so that it does not
    read as the nested path ``approvals.a.b`` (the review bot on PR #787). For a reader only: two paths can have the same
    text (a key ``a.b``, and the keys ``"a`` and ``b"`` one in the other), so what compares findings compares their keys
    (:attr:`Finding.keys`), never this text."""
    text = ".".join(f'"{_key_shown(key)}"' if "." in key else _key_shown(key) for key in path)
    return text if len(text) <= PATH_SHOWN else text[:PATH_SHOWN // 2] + " ... " + text[-PATH_SHOWN // 2:]


KEY_SHOWN, PATH_SHOWN = 80, 240     # characters of one key, and of a whole path, a text shows: every key Hermes knows is far
                                    # shorter, and a file of long keys has a finding for each key below them


def _key_shown(key: str) -> str:
    return key if len(key) <= KEY_SHOWN else key[:KEY_SHOWN - 3] + "..."


def expressible(path: Iterable[str]) -> bool:
    """Whether an entry of ``member_profile_keys`` can name ``path``: an entry is split at its dots
    (:func:`unlock_problem`), so a key that holds one, is empty or ``*``, or starts or ends with a space, has none; and
    one that starts with ``env:`` names a variable of the .env."""
    path = tuple(path)
    return not (path and path[0].startswith(ENV_PREFIX)) \
        and all(key and key == key.strip() and key != "*" and "." not in key for key in path)


# ── context a few rules need ─────────────────────────────────────────────────────────────────────────

@dataclass(frozen=True)
class Context:
    """What the rules need to know besides the file: the profile's working directory (``terminal.cwd``), the
    plugins that may be enabled (the plugin, Hermes' bundled platform adapters and the platform plugins Hermes
    installed into the profile by default), the other plugins Hermes' default installer put into the profile, which
    may stay in ``plugins.enabled`` only while the file's ``plugins.disabled`` names them (``defaults_off``:
    ``restricted.defaults_to_turn_off``; Hermes' disable wins), Hermes' platform names, the toolsets
    ``agent.disabled_toolsets`` must name (``restricted.toolsets_to_disable``: every toolset Hermes could give a
    member's Discord turn but the plugin's; empty without Hermes, None where Hermes cannot say), and Hermes' own
    speech providers (``stt_providers``, ``tts_providers``: None where Hermes cannot say, then the plugin's reviewed
    lists alone count), Hermes' ``DEFAULT_CONFIG`` (``defaults``, for what an empty value at a deliberately
    unclassified key leaves standing, :func:`_as_absent`, and for the settings not every Hermes has,
    ``Required.where_known``; empty without Hermes, None where Hermes cannot say), what
    says why the folder ``browser.user_data_dir`` names is refused (``browser_folder``: ``restricted.browser_folder_problem``
    for the profile's home; None: the folder is not looked at), and the platforms that left this Hermes' core
    (``left_core``, for :func:`left_core_toolset`; None where it is not known: then every ``hermes-<name>`` counts)."""
    workspace: Optional[str] = None
    platform_plugins: frozenset[str] = frozenset()
    platforms: frozenset[str] = frozenset()
    toolsets_off: Optional[frozenset[str]] = frozenset()
    defaults_off: frozenset[str] = frozenset()
    stt_providers: Optional[frozenset[str]] = None
    tts_providers: Optional[frozenset[str]] = None
    # the names in ``plugins.disabled`` of the configuration being checked (a YAML list; Hermes reads nothing else
    # as one): set by :func:`findings` from that configuration, so the file as written and as Hermes loads it are
    # each read with their own list
    plugins_disabled: frozenset[str] = frozenset()
    defaults: Optional[Mapping[str, Any]] = field(default_factory=dict, compare=False, repr=False)
    browser_folder: Optional[Callable[[Any], Optional[str]]] = field(default=None, compare=False, repr=False)
    left_core: Optional[frozenset[str]] = None


# ── value tests ──────────────────────────────────────────────────────────────────────────────────────

def empty(value: Any) -> bool:
    return value is None or value == "" or (isinstance(value, (list, tuple, dict)) and not value)


def off(value: Any) -> bool:
    """Empty, or ``false``: what a locked key does no harm with (it enables, names a command or a path)."""
    return empty(value) or value is False


def _text(value: Any) -> str:
    return str(value).strip().lower()


def _is_false(value: Any) -> bool:
    return value is None or value is False


CODEX_RUNTIME = "codex_app_server"
_PROVIDER_COMMAND_FIELDS = frozenset({"key_cmd"})
_PROVIDER_RUNTIME_FIELDS = frozenset({"api_mode", "transport", "openai_runtime"})


def _provider_entry(path: Path_, value: Any, _ctx: Context) -> Optional[str]:
    """A provider entry (``providers.<n>``, ``custom_providers[]``, ``fallback_providers[]``, ``fallback_model``):
    no command that mints its key, no Codex app-server runtime."""
    entries = value if isinstance(value, list) else [{path[-1]: value}] if len(path) > 1 else [value]
    for entry in entries:
        if not isinstance(entry, dict):
            continue
        for key, item in entry.items():
            if key in _PROVIDER_COMMAND_FIELDS and not empty(item):
                # agent/command_token_source.py:1-10, hermes_cli/runtime_provider_custom.py:283-285
                return f"has {key}: a command that runs on the host for every request of the member's turn"
            if key in _PROVIDER_RUNTIME_FIELDS and _text(item) == CODEX_RUNTIME:
                # agent/codex_runtime.py:631-695
                return (f"has {key}: {CODEX_RUNTIME}, which hands the member's turn to a codex app-server process "
                        "with tools of its own, past the profile's toolsets")
    return None


def _runtime(path: Path_, value: Any, _ctx: Context) -> Optional[str]:
    # agent/codex_runtime.py:631-695, hermes_cli/runtime_provider.py:340-350
    return ("hands the member's turn to a codex app-server process with tools of its own, past the profile's "
            "toolsets") if _text(value) == CODEX_RUNTIME else None


def _engine(path: Path_, value: Any, _ctx: Context) -> Optional[str]:
    # agent/agent_init.py:1735-1784
    return None if _text(value) in ("", "compressor") else \
        "a context engine other than Hermes' compressor runs plugin code in every turn and adds its own tools"


# A skin's name as Hermes looks it up (``hermes_cli/skin_engine.py:load_skin``: ``<home>/skins/<name>.yaml`` first, then
# its built-in skins): a plain name stays inside the home's ``skins/``, which the look at the home bounds.
_SKIN_NAME = re.compile(r"[A-Za-z0-9_-]{1,64}")


def _skin(path: Path_, value: Any, _ctx: Context) -> Optional[str]:
    # hermes_cli/skin_engine.py:configured_skin_name, load_skin (the fremd review of 4.2.5: ``../cache/x/b`` made Hermes
    # read and expand ``<home>/cache/x/b.yaml`` in members' turns; an absolute name reaches any YAML file of the host)
    if value is None or (isinstance(value, str) and not value.strip()):
        return None
    if not isinstance(value, (dict, list)) and _SKIN_NAME.fullmatch(_text(value)):
        return None
    return ("a skin that is no plain name names a YAML file outside the profile's skins/ folder, which Hermes reads and "
            "parses in members' turns beyond what the check looks at")


def _memory_provider(path: Path_, value: Any, _ctx: Context) -> Optional[str]:
    # agent/agent_init.py:1187-1214
    return None if empty(value) or _text(value) == "" else \
        "an external memory provider reaches members' turns and stores what they write"


_FORCING_CODING = frozenset({"on", "true", "yes", "1", "always"})


def _coding_context(path: Path_, value: Any, _ctx: Context) -> Optional[str]:
    # agent/coding_context.py:140-147,262-277
    return ("forces the coding posture on Discord: the system prompt gets a snapshot of the working directory"
            ) if _text(value) in _FORCING_CODING else None


def _phone_numbers(path: Path_, value: Any, _ctx: Context) -> Optional[str]:
    # agent/redact_phone_policy.py:20-45
    return None if value is None or value is True else \
        "phone numbers in answers to members would no longer be masked"


def _backend(path: Path_, value: Any, _ctx: Context) -> Optional[str]:
    # gateway/cwd_placeholder.py:15-37
    return None if value is None or _text(value) == "local" else \
        "the member profile's terminal backend must be local, so that its working directory is the one the " \
        "plugin prepared"


def _isolation(path: Path_, value: Any, _ctx: Context) -> Optional[str]:
    # hermes_cli/plugin_isolation.py:105-142
    return None if value is None or _text(value).replace("-", "_") in ("", "in_process") else \
        "runs the profile's plugins in a host process under a launcher the profile names"


def _enabled_plugins(path: Path_, value: Any, ctx: Context) -> Optional[str]:
    if not isinstance(value, list):
        return "is not a list"
    # A plugin Hermes' default installer put into the profile may stay listed while plugins.disabled names it too:
    # Hermes' disable wins over plugins.enabled for every loader (hermes_cli/plugins_discovery.py:gate_manifest,
    # providers/__init__.py:_plugin_disabled), so none of its code runs for the profile.
    allowed = {PLUGIN} | set(ctx.platform_plugins) | (set(ctx.defaults_off) & set(ctx.plugins_disabled))
    others = [str(p).strip() for p in value if str(p).strip() not in allowed]
    if not others:
        return None
    defaults = [p for p in others if p in ctx.defaults_off]
    rest = [p for p in others if p not in ctx.defaults_off]
    parts = []
    if rest:
        # hermes_cli/plugins.py:801-916 (the plugin manager reads the routed home's list)
        parts.append(f"has {', '.join(rest)}: another plugin's tools would reach members (disable it in this profile: "
                     f"hermes -p <profile> plugins disable {rest[0]})")
    if defaults:
        parts.append(f"{'also ' if rest else ''}has {', '.join(defaults)}, which Hermes installed by default, while "
                     "plugins.disabled does not name it: its code would run for members' turns; apply adds it to "
                     "plugins.disabled")
    return "; ".join(parts)


# Hermes' own speech providers, as reviewed here (``speech/transcription/settings.py:BUILTIN_STT_LABELS``,
# ``speech/command_provider.py:339-341``; ``tools/transcription_common.py``, ``tools/tts_tool.py`` on 0.23.2).
# ``local_command`` is a command and stays out. ``gemini`` for speech-to-text is Hermes' own since 1.0.3 (Hermes
# 0d0f1d66743, ``speech/transcription/cloud.py:_transcribe_gemini``: a REST call to Google with the profile's
# GEMINI_API_KEY or GOOGLE_API_KEY, no command, no tool). A name counts only where the running Hermes ships it as
# its own too (``Context.stt_providers``/``tts_providers``): on an older Hermes the same name is no built-in, and
# Hermes would look for a command or a plugin of that name (``speech/transcription/transcriber.py:
# _route_stt_provider``). A provider a newer Hermes adds is refused until it is reviewed and listed here (the
# contract suite reports it: ``tests/contract/test_config_keys.py``).
STT_PROVIDERS = frozenset({"local", "groq", "openai", "mistral", "xai", "elevenlabs", "deepinfra", "gemini"})
TTS_PROVIDERS = frozenset({"edge", "elevenlabs", "openai", "minimax", "xai", "mistral", "gemini", "neutts",
                           "kittentts", "piper", "deepinfra"})


def speech_providers(reviewed: frozenset[str], shipped: Optional[frozenset[str]]) -> frozenset[str]:
    """The provider names a member profile may choose: those reviewed here that the running Hermes ships as its own
    (``shipped``; None where Hermes cannot say: the reviewed ones)."""
    return reviewed if shipped is None else reviewed & shipped


def _speech_provider(names: frozenset[str], kind: str, *more: str) -> Callable[[Path_, Any, Context], Optional[str]]:
    def rule(path: Path_, value: Any, ctx: Context) -> Optional[str]:
        # speech/command_provider.py:284-316
        allowed = speech_providers(names, ctx.stt_providers if kind == "stt" else ctx.tts_providers)
        return None if empty(value) or _text(value) in allowed or _text(value) in more else \
            (f"names {str(value)[:40]!r}, which is not one of Hermes' own providers: a provider of the profile's own "
             "can be a command that runs on the host with the member's audio or text")
    return rule


# Features that left Hermes' core for a catalog plugin (``hermes_cli/left_core_migration``, on 0.23.2 one module): for a
# home that "uses" one, by its own reading of the home's config.yaml, .env and files (``feature_in_use``), Hermes
# installs and enables that plugin in the home by itself, at the next agent start there (also in a member's routed
# turn, ``agent/agent_init.py:_load_tools``) and for every served profile at gateway start
# (``gateway/run_startup.py:recover_left_core_in``). In a member profile that is code, tools and hooks no operator
# moved there. The keys of config.yaml Hermes reads as use, with the values that count, are refused here; the rest of
# the mechanism (a login in auth.json, a file of the home, a provider route) the check asks Hermes about
# (``restricted.left_core_problems``).
_INSTALLS = ("Hermes counts that as use of a feature that left its core and installs its plugin into the profile by "
             "itself at the next agent or gateway start (hermes_cli/left_core_migration), code and tools no operator "
             "moved there")
# Toolsets whose selection Hermes counts as use (``spotify_in_use``, ``homeassistant_in_use``, ``platform_in_use``'s
# ``toolsets``, main cfa7979e4503; 0.23.2 to 1.1.2 a subset): selected in a row of ``platform_toolsets`` or in
# the top-level ``toolsets`` list. Name -> the platform whose own row Hermes does not count ("" for none:
# ``_toolset_listed(own_platform=...)``). These count on every Hermes; the ``hermes-<platform>`` of any other platform counts
# where the running Hermes' own rows name the platform (``Context.left_core``, :func:`left_core_toolset`).
LEFT_CORE_TOOLSETS: dict[str, str] = {
    "spotify": "", "homeassistant": "homeassistant", "hermes-homeassistant": "homeassistant",
    "yuanbao": "yuanbao", "hermes-yuanbao": "yuanbao", "hermes-qqbot": "qqbot", "hermes-dingtalk": "dingtalk",
    "feishu_doc": "feishu", "feishu_drive": "feishu", "hermes-feishu": "feishu"}
# The platforms that left core whose ``hermes-<platform>`` Hermes does not count (``weixin_in_use``, ``wecom_in_use``,
# ``wecom_callback_in_use`` read no toolset).
LEFT_CORE_NOT_COUNTED = frozenset({"weixin", "wecom", "wecom_callback"})
_NAME_PART = re.compile(r"[A-Za-z0-9_.-]+")


def left_core_toolset(name: str, left_core: Optional[frozenset[str]]) -> Optional[str]:
    """The platform whose own row Hermes does not count ("" for none) where the toolset ``name`` is use of a feature that
    left its core, None where it is not: a name of :data:`LEFT_CORE_TOOLSETS`, or the ``hermes-<platform>`` of a platform
    in ``left_core`` (``Context.left_core``). Where Hermes' core ships the platform, that name is a toolset of its own and
    passes. Where ``left_core`` is not known (None), any ``hermes-<name>`` counts but ``hermes-cli``, the command line's."""
    if name in LEFT_CORE_TOOLSETS:
        return LEFT_CORE_TOOLSETS[name]
    platform = name.removeprefix("hermes-")
    if platform == name:
        return None
    left = platform != "cli" if left_core is None else platform in left_core - LEFT_CORE_NOT_COUNTED
    return platform if left else None


def _toolset_names(value: Any) -> Optional[list[str]]:
    """The names a saved toolset list holds as Hermes reads them, and more (fail closed): a YAML list as it is; text
    as Hermes reads a list older builds saved as its literal (``hermes_cli/toolset_validation.py:
    parse_platform_toolsets_value``, 1.0.4 to main: text starting with ``[``, read by ``ast.literal_eval`` with its
    escapes and adjacent literals joined, ``'["spot" "ify"]'`` is ``spotify``; 0.23.2 reads no text), together with
    every name-like part of the text, so that a reader that takes the text another way still finds a name. None for
    text starting with ``[`` that Hermes' parser fails on with anything but the ``ValueError`` or ``SyntaxError`` it
    turns into "no list" (a literal nested too deep): what Hermes makes of it cannot be known, and the value is
    refused as a whole."""
    if isinstance(value, (list, tuple)):
        return [str(v) for v in value]
    if not isinstance(value, str):
        return []
    names = _NAME_PART.findall(value)
    text = value.strip()
    if text.startswith("["):
        try:
            parsed = ast.literal_eval(text)
        except (ValueError, SyntaxError):
            parsed = None                       # Hermes reads no list there
        except Exception:                       # RecursionError, MemoryError, ...: Hermes' parser raises too
            return None
        if isinstance(parsed, list):
            names += [str(item) for item in parsed]
    return names


def _left_core_toolsets(path: Path_, value: Any, ctx: Context) -> Optional[str]:
    # hermes_cli/left_core_migration/homes.py:_toolset_listed; feature_use.py:spotify_in_use;
    # platform_use.py:homeassistant_in_use, platform_in_use
    row = path[1] if len(path) > 1 and path[0] == "platform_toolsets" else None
    names = _toolset_names(value)
    if names is None:
        return ("is text Hermes' toolset parser cannot take apart (a list literal it fails on): whether it names a "
                "toolset of a feature that left Hermes' core, whose plugin Hermes then installs into the profile by "
                "itself, cannot be known; write it as a YAML list")
    hit = sorted({n for n in (_text(v) for v in names) if left_core_toolset(n, ctx.left_core) not in (None, row)})
    return f"names {', '.join(hit)}: {_INSTALLS}" if hit else None


def _browser_provider(path: Path_, value: Any, _ctx: Context) -> Optional[str]:
    # hermes_cli/left_core_migration/feature_use.py:camofox_in_use (str(value).strip().lower() == "camofox"); Hermes
    # installs the camofox plugin for a home whose config has no stamp or one below 52, or that recorded core-era use
    return f"names camofox: {_INSTALLS}" if _text(value) == "camofox" else None


def _delegation(path: Path_, value: Any, _ctx: Context) -> Optional[str]:
    # agent/subagents/config.py: int() of an infinite number raises OverflowError, which _knob does not catch;
    # _get_max_spawn_depth (int(), 1 for what is no number)
    if isinstance(value, float) and math.isinf(value):
        return ("Hermes can fail on an infinite number in this block (on max_concurrent_children in each round of tool calls "
                "of a member's turn): write a finite one, or remove the key")
    if path[1:] != ("max_spawn_depth",):
        return None
    try:
        deeper = int(value) > 1
    except (TypeError, ValueError):
        return None
    return ("with more than 1, the subagent of a /review can start subagents of its own, as many as the block's other limits "
            "let it, though the profile turns the tool off: remove the key, or set it to 1") if deeper else None


def _browser_folder(path: Path_, value: Any, ctx: Context) -> Optional[str]:
    return ctx.browser_folder(value) if ctx.browser_folder is not None else None


# ── the rules ────────────────────────────────────────────────────────────────────────────────────────

Check = Callable[[Path_, Any, Context], Optional[str]]


@dataclass(frozen=True)
class Rule:
    pattern: Path_
    cls: str                                  # allowed | locked
    why: str
    where: str = ""
    refuse: Optional[Check] = None            # allowed: a value it refuses (then a locked finding), with why
    refuse_empty: bool = False                # allowed: refuse reads empty values too (Hermes reads one as no absence)
    ok: Callable[[Any], bool] = off           # locked: a value that does no harm (what Hermes does without it)
    exact: bool = False                       # the node itself only, not what is below it
    block: bool = False                       # exact: a block read key by key; only a mapping or null passes there
    # locked: the nodes at and below the rule's own where Hermes reads a block of settings, relative to the rule's
    # node (() the node itself, * any one key, ** as the last segment any depth). Everywhere else below a locked rule
    # Hermes reads one value, so a mapping there is read whole, like a list: off only while it is empty.
    blocks: tuple[Path_, ...] = ()

    def reads_block_at(self, path: Path_) -> bool:
        """Whether Hermes reads a block of settings at ``path``, a node at or below this rule's."""
        below = tuple(path[len(self.pattern):])
        return any(_matches(b[:-1], below, False) if b[-1:] == ("**",) else _matches(b, below, True)
                   for b in self.blocks)


# Where Hermes reads a platform block (gateway/config.py:PlatformConfig.from_dict, after
# gateway/config_loader.py:merge_platform_sections): the block, its ``extra``, ``channel_overrides`` (one block per
# channel) and ``home_channel``. Its ``enabled`` is a switch (``_gateway_bool``: ``bool`` of anything but text).
_PLATFORM_BLOCKS: tuple[Path_, ...] = ((), ("extra",), ("channel_overrides",), ("channel_overrides", "*"),
                                       ("home_channel",))


def _rules(cls: str, paths: str, why: str, where: str = "", **kw: Any) -> list[Rule]:
    return [Rule(split(p), cls, why, where, **kw) for p in paths.split()]


def _under(prefix: str, names: str) -> str:
    return " ".join(f"{prefix}.{n}" for n in names.split())


def _block(path: str, why: str, where: str = "") -> list[Rule]:
    """The node ``path`` itself, a block whose keys are read one by one (each needs a rule of its own)."""
    return [Rule(split(path), ALLOWED, why, where, exact=True, block=True)]


# Every name Hermes takes as a platform (``gateway.config.Platform``: its members, and through ``Platform._missing_``
# the bundled platform plugins under ``plugins/platforms/`` by directory and by manifest name, the keys of platforms that
# left core, ``hermes_cli.left_core_migration.retired_platform_keys``, and whatever a loaded plugin registers), on
# Hermes 0.23.2, 1.0.4 to 1.0.6 and main 6e1207a8890. The running Hermes' names are added at check time
# (``Context.platforms``, read from Hermes by ``restricted.context``); the contract suite checks this list is not
# behind them.
_PLATFORM_DIRS = ("a2a bluebubbles buzz dingtalk discord email feishu google_chat irc line matrix mattermost ntfy photon "
                  "qqbot raft signal simplex slack sms teams telegram wecom weixin whatsapp whatsapp_cloud yuanbao")
PLATFORMS = frozenset({
    "api_server", "bluebubbles", "dingtalk", "discord", "email", "feishu", "local", "matrix", "mattermost",
    "msgraph_webhook", "qqbot", "relay", "signal", "slack", "sms", "telegram", "webhook", "wecom", "wecom_callback",
    "weixin", "whatsapp", "whatsapp_cloud",
    # bundled platform plugins and platforms that left core (their catalog plugins register them)
    "a2a", "buzz", "google_chat", "homeassistant", "irc", "line", "ntfy", "photon", "raft", "simplex", "teams",
    "yuanbao",
    # the manifest names Hermes reads as the directory's platform (``a2a-platform`` -> ``a2a``)
    *(f"{name}-platform" for name in _PLATFORM_DIRS.split())})


def platform_key(name: str) -> str:
    """A platform map key as Hermes compares it (``Platform._missing_``: stripped, lower case)."""
    return str(name).strip().lower()

_N = "N"     # short marker in the reasons below: no effect on what a member's turn can reach

RULES: list[Rule] = []

# Written by Hermes itself into every profile: a profile Hermes creates must pass.
RULES += _rules(ALLOWED, "_config_version", "Hermes' schema stamp", "hermes_cli/config_version_stamp.py:1-15")
RULES += _rules(ALLOWED, "_default_plugins_installed", "Hermes' record of the catalog defaults it installed once",
                "hermes_cli/default_plugins.py:1-23,51")
RULES += _rules(ALLOWED, "onboarding", "hint flags Hermes writes itself", "gateway/run_turn_prepare.py:673-693")
RULES += _rules(ALLOWED, "telemetry.shared_metrics", "consent record Hermes writes itself; counters without prompts",
                "hermes_cli/observability/shared_metrics_consent.py:1-15,93-100")
RULES += _rules(ALLOWED, "known_plugin_toolsets known_builtin_toolsets",
                "Hermes' memory of offered toolsets; no toolset is turned on by it",
                "hermes_cli/tools_config.py:455-470,562-570")

# Blocks whose every key only shapes model choice, provider access, display, timing, cost or compaction, is not
# read in a routed turn, or works only with a tool the member's turn does not have.
# approvals: key by key since 4.2.6 (#765), as browser and voice since 4.2.3: Hermes main after 1.0.8 added two keys
# that decide approvals (below, with privacy.private_account_usage and webapp.isolate_listener), so a key Hermes adds
# here is a finding until it is read. The keys of the Hermes releases and commits tests/contract/hermes_defaults.json
# names keep their class.
RULES += _rules(ALLOWED, _under("approvals", "approvers approvers_only cron_mode denial_breaker_threshold deny "
                                             "destructive_slash_confirm discord_prompt_timeout mcp_reload_confirm mode "
                                             "single_query_mode smart_policy timeout unattended_mode"),
                f"{_N}: approvals arise only from command tools, admin slash commands and an approvals.tools rule that "
                "asks, which only narrows",
                "tools/approval_context.py:162-172,296-386; approval/tool_policy.py:274-302 (main 77ab3783930)")
RULES += _rules(ALLOWED, "attachments desktop bot_desktop bot_mode max_live_sessions",
                f"{_N}: TUI, desktop or dashboard only", "tui_gateway/prompt_attachments.py:108-140")
# dashboard: the web server that Hermes' dashboard, Desktop app and terminal client talk to, its login and what it shows. Hermes
# reads the block in that server, for those clients, in its command line, and as the gateway starts: for the login, which it
# takes only from the profile it was started with (hermes_cli/plugins_context.py:register_dashboard_auth_provider), and for
# when a session nobody looks at any more is closed (ws_orphan_reap_grace_s, startup_orphan_sweep;
# gateway/session_viewer_close.py). No reading of it in a member's turn was found.
# replay_coalesce_deltas (Hermes main 03c5a0cdb689, after 1.1.1) says whether the pieces of a text such a client missed while it
# was away are kept as one entry (Hermes' default, and what every value but false means) or each on its own; the memory for them
# has the same limits either way. The gateway takes it once, as it starts, from the profile it was started with; a member
# profile's own counts only for a server the operator starts in that profile. tests/contract/test_member_profile_reach.py pins
# that a turn asks for nothing of the block in what Hermes' loaders of the configuration give (one that opened config.yaml by
# itself would not be seen there); should it turn red, the block is to be read key by key.
RULES += _rules(ALLOWED, "dashboard", f"{_N}: only the server of the dashboard, the Desktop app and the terminal client",
                "hermes_cli/web_server_lifecycle.py:build_listener_server; hermes_cli/web_server.py:_build_uvicorn_server; "
                "tui_gateway/event_replay.py:configure (main 03c5a0cdb689)")
# auth: key by key where Hermes has auth.inherit_default_logins, which is a required value there (REQUIRED_VALUES), so a key
# nobody has read is a finding beside it; on a Hermes without that key the whole block passes (:func:`findings`).
RULES += _rules(ALLOWED, "auth", f"{_N}: provider access", "agent/credential_sources.py:30-47", exact=True)
RULES += _rules(ALLOWED, "auth.adopt_external_logins auth.codex_login_flow", f"{_N}: provider access",
                "agent/credential_sources.py:42-45; hermes_cli/auth_codex_browser.py:53-54")
RULES += _rules(ALLOWED, "auxiliary", f"{_N}: model and provider of side tasks", "agent/auxiliary_client.py:2420-2428")
RULES += _rules(ALLOWED, "bedrock vertex nous openrouter prompt_caching credential_pool_strategies model_catalog "
                         "model_overrides models_dev fallback",
                f"{_N}: provider access, model metadata, cost",
                "agent/bedrock_adapter.py:438; agent/models_dev.py:668-732")
# fallback.on_usage_window (main 0ff372f69): when a turn goes to a provider of fallback_providers, never to which
# (agent/turn_recovery.py:605-614,1937): those entries are looked at below, whatever sends a turn there.
RULES += _rules(ALLOWED, "code_execution command_allowlist computer_use file_read_max_chars lsp vault web x_search "
                         "checkpoints proxy",
                f"{_N}: only with a tool the member's turn does not have",
                "tools/code_execution_tool.py:703; tools/file_tools.py:63")
# delegation: the settings of subagents, whose cost is the operator's. Hermes acts on them where delegate_task runs
# (agent/subagents/spawn.py). A member's turn has no delegate_task, and Hermes refuses a call the model makes uninvited. What
# such a turn asks the block for starts no subagent: the name of the backend, noted when the agent is built
# (agent/delegation_backends.py:saved_backend); gateway_mode, by which the gateway words the tool; and
# max_concurrent_children, above which Hermes drops delegate_task calls from a round of tool calls
# (run_agent.py:_cap_delegate_task_calls; an infinite one fails there, so none passes). Its providers are read as an agent
# starts, to install the plugin of one that left Hermes' core (hermes_cli/left_core_migration/provider_use.py); the check
# refuses a profile that would have one installed (restricted.py:LEFT_CORE_HINTS). /review starts one subagent without the
# tool, for a member only where the operator's user_allowed_commands names it. With max_spawn_depth at 1, Hermes' default,
# that one starts no other; with more it gets delegate_task whatever toolsets the profile turns off
# (agent/subagents/toolsets.py), so more is refused. So no value that passes lets a member's conversation start more than
# without it, max_tasks_per_call and max_cost_usd_per_call (Hermes main ce69b19d5a11, after 1.1.0) included: absent, 0 or
# nothing Hermes can read, the first allows no longer list than max_concurrent_children, and the second is no ceiling.
# tests/contract/test_member_profile_reach.py pins what the turn has and asks for, and the subagent of /review; should it
# turn red, the block is to be read key by key.
RULES += _rules(ALLOWED, "delegation", f"{_N}: only with a tool the member's turn does not have (delegate_task), unless "
                "more than one level of subagents or an infinite number",
                "agent/subagents/config.py:_load_config; agent/subagents/spawn.py:_spawn; agent/subagents/toolsets.py; "
                "run_agent.py:_cap_delegate_task_calls (main ce69b19d5a11)", refuse=_delegation)
# browser: key by key since the review of 4.2.3 (lines at Hermes main 6e1207a8890). Hermes reads the block in its
# browser tools' sessions (browser/session_cloud.py:browser_section,browser_cfg; browser/session_cdp.py:108-126), the
# CLI's /browser connect, doctor and tools setup, and the dashboard; a member's turn has no browser tool. Two keys are
# read beside them: allow_private_urls by the gateway's private-address guard (locked below), and headed at the end of
# each turn, to leave a visible window open (there is none). So a key Hermes adds here is a finding until it is read.
# camofox is the block of a browser engine that left Hermes' core for a plugin.
# cdp_url, use_gateway and cloud_provider are also read when an agent or the gateway starts in the profile, to decide
# whether the home uses Camofox (hermes_cli/left_core_migration/feature_use.py:camofox_in_use): cdp_url (or
# BROWSER_CDP_URL) and a truthy use_gateway only say it does not, and stay allowed; cloud_provider: camofox says it
# does, and Hermes installs the camofox plugin into a home without a config stamp or one from before the split
# (migrate.py:_predates_split, _pending), so that value is refused (as CAMOFOX_URL in the profile's .env is locked).
# use_real_profile runs those browser tools on a copy of the profile of the browser on the host, with its logins;
# real_profile_pin and real_profile_browser (Hermes main ccf7a54a5d31, after 1.1.0) only say whose. All three are read by
# the browser tools, the CLI, the Desktop app and the dashboard. A member's turn has no browser tool, and nothing else in
# it reads them: tests/contract/test_member_profile_reach.py pins both; should it turn red, these three belong locked.
RULES += _rules(ALLOWED, "browser.cloud_provider", f"{_N} unless camofox: the provider of a browser tool the member's "
                "turn does not have", "browser/session_cloud.py:browser_cfg; "
                "hermes_cli/left_core_migration/feature_use.py:camofox_in_use", refuse=_browser_provider)
RULES += _rules(ALLOWED, _under("browser", "auto_local_for_private_urls camofox cdp_url chromium_args "
                                           "command_timeout dialog_policy dialog_timeout_s engine executable_path "
                                           "headed inactivity_timeout real_profile_autoclose real_profile_browser "
                                           "real_profile_pin use_gateway use_real_profile"),
                f"{_N}: only with a browser tool the member's turn does not have, or read by the CLI and dashboard",
                "browser/session_cloud.py:browser_cfg; tools/browser_url_policy.py:123-150; "
                "hermes_cli/browser_connect.py:575-585; hermes_cli/browser_connect.py:real_profile_choice_in "
                "(main ccf7a54a5d31)")
RULES += _rules(ALLOWED, "browser.user_data_dir", f"{_N} unless in a folder whose files reach members: the folder of the "
                "browser tools' browser and of the one on the profile's Bot Desktop",
                "browser/session_cloud.py:user_data_dir; browser/desktop_profile.py:profile_dir", refuse=_browser_folder)
RULES += _rules(ALLOWED, "compression tool_loop_guardrails tool_output database sessions session human_delay "
                         "streaming timezone context_file_max_chars context_file_read_timeout tools vision",
                f"{_N}: compaction, limits, timing, display",
                "agent/agent_init.py:1128-1133,1331-1429; tools/results.py:184-200")
# The top-level toolsets list (the CLI's): Hermes also reads it as use of a feature that left its core
# (hermes_cli/left_core_migration/homes.py:_toolset_listed).
RULES += _rules(ALLOWED, "toolsets", f"{_N}: the CLI's toolsets, unless one Hermes reads as use of a feature that left "
                "its core", "hermes_cli/left_core_migration/homes.py:_toolset_listed", refuse=_left_core_toolsets)
RULES += _rules(ALLOWED, "doctor goals hosted_rooms kanban logging loops max_concurrent_sessions mcp "
                         "mcp_discovery_timeout mcp_single_query_discovery_timeout monitoring network "
                         "paste_collapse_char_threshold paste_collapse_threshold paste_collapse_threshold_fallback "
                         "prefill_messages_file runtime updates wake_word worktrees",
                f"{_N}: read by the launch profile, CLI or a slash command, not in a routed member turn",
                "gateway/run_runtime_init.py:9-34; gateway/run_startup.py:964-969")
# privacy and webapp: key by key since 4.2.6 (#765), see approvals above. The Webapp is read from the home of the
# gateway that serves it (gateway/webapp_listener.py:webapp_settings, listener_plan), never for a routed member turn.
RULES += _rules(ALLOWED, "privacy.redact_pii",
                f"{_N}: true hashes user ids and strips phone numbers from the model's context, false (Hermes' "
                "default) does neither", "gateway/run_turn_prepare.py:901-903; gateway/run_busy.py:836-837 "
                "(main 77ab3783930)")
RULES += _rules(ALLOWED, _under("webapp", "enabled host port public_url"),
                f"{_N}: read by the launch profile, CLI or a slash command, not in a routed member turn",
                "gateway/webapp_listener.py:webapp_settings,listener_plan")


_NARROWING_TOOL_VERBS = frozenset({"ask", "deny"})


def _tool_rule(path: Path_, value: Any, _ctx: Context) -> Optional[str]:
    # approval/tool_policy.py:49-50,170-204 at main 77ab3783930 (a rule's verb, stripped and in lower case, one of
    # allow, ask and deny, its tool a text that is not blank, approvals.tools absent, null or a mapping; any other rule
    # or value makes Hermes refuse every call; only an absent or empty map is no policy), 206-213 and 290-302 (the
    # strictest matching rule decides, and allow runs the call as no rule does). Read for empty values too
    # (Rule.refuse_empty): an empty rule is one Hermes refuses every call for, and [] or "" at approvals.tools takes the
    # place of its default {} (hermes_cli/config.py:_deep_merge), which Hermes refuses every call for too.
    if len(path) == 2 and (value is None or value == {}):
        return None
    if len(path) == 3 and (isinstance(path[2], NotText) or not path[2].strip()):
        return ("is a tool rule whose name is blank or no text (true, 1, null): Hermes refuses every call for it, and "
                "a member profile's tool rules only ask or deny, each for a tool named in text")
    if len(path) == 3 and isinstance(value, str) and _text(value) in _NARROWING_TOOL_VERBS:
        return None
    if len(path) == 3 and isinstance(value, str) and _text(value) == "allow":
        return ("names allow: Hermes runs such a call as one no rule matches, and a member profile's tool rules only "
                "ask or deny")
    return ("a member profile's tool rules only ask or deny; Hermes refuses every call for a rule or value it does not "
            "read today, and a newer Hermes may read it")


_SWITCH_TEXTS = frozenset({"true", "yes", "on", "1", "false", "no", "off", "0"})


def _switch(path: Path_, value: Any, _ctx: Context) -> Optional[str]:
    # approval/context.py:448-453 (main f1b2c07f9c24): on is true or one of the texts true, yes, on and 1; a list, a mapping, a
    # number and any other text are off there
    if isinstance(value, bool) or (isinstance(value, str) and _text(value) in _SWITCH_TEXTS):
        return None
    return "only a switch passes there: write true or false, or take the line out"


# The four keys Hermes main added after 1.0.8 that decide approvals, account detail in chats and the Webapp's listener
# (#765; lines at main 77ab3783930, hermes_cli/config_defaults.py:975,1047,1628-1632). The rule of each is the decision
# for it, made here and nowhere else; the CHANGELOG of 4.2.6 names the more open alternative of each. Hermes' default
# passes for every one; a value that would let a member profile carry more than that default does not.
# - approvals.shared_chat_always (default true): only false changes anything: it withholds the Always answer from an
#   exec approval in a shared chat whose approvers are narrowed (approval/gate.py:612-620,1398). No value opens more
#   than the default.
RULES += _rules(ALLOWED, "approvals.shared_chat_always",
                f"{_N}: true (Hermes' default) offers what Hermes offered before the key; false only withholds Always",
                "approval/gate.py:612-620,1398")
# - approvals.tools (default {}): tool rule -> allow, ask or deny, checked at Hermes' tool dispatch on the final
#   arguments; the strictest matching rule decides, and allow runs a call as one no rule matches. deny and ask only
#   narrow (an ask puts an approval card before a call that would run without it) and pass. allow adds nothing today
#   and is refused, so a Hermes that gives allow a meaning of its own (waiving another guard) finds none in a member
#   profile; so is every other value (a verb Hermes does not read makes it refuse every call today, and a newer Hermes
#   may read it), an empty rule and a rule whose name is blank or no text (Hermes refuses every call for each), and
#   approvals.tools as anything but a mapping or null (null and {} are no rules, as Hermes' default {}).
RULES += _rules(ALLOWED, "approvals.tools",
                f"{_N} for deny and ask: they only narrow the member's tools; every other rule is refused",
                "approval/tool_policy.py:49-50,170-213,290-315", refuse=_tool_rule, refuse_empty=True)
# - approvals.ask_in_local_turns (Hermes main 63e85f945084, after 1.1.2; lines at f1b2c07f9c24): one switch for execute_code and
#   one for browser_exec, both off by default. On, a turn somebody typed into a local session (command line, terminal client,
#   Desktop app, editor) asks for the whole script, as a turn from a chat does whatever stands here. It is read only there
#   (approval/gate.py:1890-1899,1959): a turn from Discord has no launch policy of a local session (gateway/session_policy.py:
#   policy_for_source), and nobody submitted it as such a session's viewer. A member's turn has neither tool besides. So on only
#   narrows, and off, which is what Hermes does without the key, opens nothing: both pass, and a profile without the block does.
#   Nothing else does: the block is read key by key, so a tool Hermes adds to it is a finding until it is read, and a value that
#   is no switch is refused, so that one a newer Hermes gives a meaning finds none in a member profile (as approvals.tools).
#   tests/contract/test_member_profile_reach.py pins that a member's turn reads nothing of it; should it turn red, only what asks
#   may pass here.
RULES += _block("approvals.ask_in_local_turns", f"{_N}: read in a local session's own turns only",
                "approval/context.py:448-453; approval/gate.py:1890-1899,1959 (main f1b2c07f9c24)")
RULES += _rules(ALLOWED, _under("approvals.ask_in_local_turns", "execute_code browser_exec"),
                f"{_N} as a switch: whether a turn typed into a local session asks for the whole script, which only narrows",
                "approval/context.py:448-453; approval/gate.py:1890-1899,1959 (main f1b2c07f9c24)", refuse=_switch)
# - privacy.private_account_usage (default false): true, or any value that is no boolean, keeps account plan, spend
#   and resets out of /usage and /billing outside the owner's private chat (gateway/slash_commands_status.py:909-941).
#   Under the admin list the plugin writes, a member runs neither unless the operator's user_allowed_commands names it
#   (gateway/slash_access.py:23; an apply notes such a list). No value opens more than the default.
RULES += _rules(ALLOWED, "privacy.private_account_usage",
                f"{_N}: false (Hermes' default) shows what Hermes showed before the key; any other value withholds",
                "gateway/slash_commands_status.py:909-941")
# - webapp.isolate_listener (default false): true, for a gateway started in this profile with the Webapp on, moves the
#   Webapp's socket into an accept process of the gateway's own and makes `hermes update` stop rather than move Hermes'
#   checkout while that gateway does not confirm its pause (gateway/webapp_listener.py:134-139; gateway/run_api.py:
#   299-301,355-360; hermes_cli/update_cmd_posix_pause.py:494-514,628-633). Only Hermes' default passes.
RULES += _rules(LOCKED, "webapp.isolate_listener",
                "a gateway started in this profile would hold the Webapp's socket in an accept process of its own, and "
                "hermes update would stop instead of updating Hermes while that gateway does not confirm its pause",
                "gateway/webapp_listener.py:134-139; gateway/run_api.py:299-301,355-360; "
                "hermes_cli/update_cmd_posix_pause.py:494-514,628-633")
# voice: key by key since 4.2.3 (lines at Hermes main 6e1207a8890; the live engines since Hermes 1.0.3). A blanket
# rule covered the block before; Hermes 1.0.3 added a switch to it that puts a live voice model into Discord voice
# channels, so a key Hermes adds here is a finding until it is read. A Discord voice channel reads the profile a
# /voice join is routed to (gateway/run_adapters.py:1745-1751, gateway/run_voice.py:247-269,
# plugins/platforms/discord/adapter.py:3123-3137, gateway/voice_realtime/calls.py:80-84); the bot's own speech
# settings come from its own profile (gateway/run_voice.py:53-64,173-175).
RULES += _rules(ALLOWED, _under("voice", "auto_tts auto_tts_mode barge_in barge_in_grace_seconds "
                                         "barge_in_threshold_multiplier beep_enabled beep_volume client_direct "
                                         "endpoint_max_ms endpoint_ms greeting input_device max_recording_seconds "
                                         "output_device record_key silence_duration silence_threshold stop_phrases "
                                         "streaming_stt submit_mode thinking_sound voice_chat_mode"),
                f"{_N}: the voice of the profile's CLI, TUI and Desktop, or the bot's own profile's setting",
                "speech/voice/mode.py; hermes_cli/web_routers/audio.py:153-245; gateway/run_voice.py:53-64,173-175")
RULES += _rules(ALLOWED, _under("voice", "concise_responses instructions"),
                "the brief-reply guidance and the operator's text for a member's spoken turn",
                "agent/voice_turn_route.py:207-231; speech/voice/live_policy.py:149-161")
# The live engines of the Desktop's voice chat (hermes_cli/web_routers/audio.py:184-245, speech/voice/live_engines.py):
# model, voice, persona text, credential and, for GPT-Live, its address; no member's turn starts one.
for _engine_name in ("gpt_live", "grok_live", "gemini_live", "elevenlabs_live"):
    RULES += _block(f"voice.{_engine_name}", f"{_N}: a live voice engine of the profile's own",
                    "speech/voice/live_engines.py")
RULES += _rules(ALLOWED, _under("voice.gpt_live", "auth model voice instructions api_key base_url")
                + " " + _under("voice.gemini_live", "model voice instructions google_search turn_detection api_key")
                + " " + _under("voice.elevenlabs_live", "model voice instructions api_key"),
                f"{_N}: the Desktop's live voice of the profile, which no member's turn starts",
                "hermes_cli/web_routers/audio.py:184-245; speech/voice/live_engines.py:115-159")
# Grok Voice (Hermes 1.0.3): the engine's settings, and those a session in a Discord voice channel reads (the wake-name
# gate for hand-offs in a crowded channel, whether hand-off replies are also posted to the bound text channel; mic
# policy and idle pause are fixed there, gateway/voice_realtime/calls.py:51-59).
RULES += _rules(ALLOWED, _under("voice.grok_live", "auth model voice instructions api_key full_duplex "
                                                   "idle_pause_seconds require_wake_name wake_names "
                                                   "discord_text_mirror"),
                f"{_N}: settings of a Grok Voice session of the profile's own, which it cannot start in Discord",
                "speech/voice/grok_live.py:89-146; speech/voice/grok_live_client.py:91-122; "
                "gateway/voice_realtime/calls.py:51-59,171-184")
# true: a /voice join routed to this profile starts a Grok Voice session in the voice channel. The voice model hears
# the channel's speakers, sends their speech to xAI with the profile's xAI credential and answers them itself; only
# its hand-offs become Hermes turns (gateway/voice_realtime/calls.py:16-20,93-124; speech/voice/live_policy.py:30-100).
RULES += _rules(LOCKED, "voice.grok_live.discord",
                "a live voice model would answer members in a voice channel by itself, outside Hermes' turns and the "
                "plugin's checks of them, with their speech going to xAI",
                "gateway/voice_realtime/calls.py:51-59,93-124; plugins/platforms/discord/adapter.py:3123-3137")
# Hermes 1.0.4 (c757d2f35a7): the free disk space Hermes keeps before it creates a git worktree (CLI, TUI, Desktop,
# a subagent's worktree); a number, and a member's turn has no tool that creates a worktree.
RULES += _rules(ALLOWED, "worktree_min_free_gb", f"{_N}: a disk margin for worktrees, which no member's turn creates",
                "hermes_cli/worktree_space.py:_floor_bytes; agent/subagents/worktree.py")
RULES += _rules(ALLOWED, "personalities platform_hints", "the operator's text for the member's system prompt",
                "hermes_cli/personality.py:58-124; agent/agent_init.py:1270-1271")
RULES += _rules(ALLOWED, "profile_routes multiplex_profiles stt_enabled stt_echo_transcripts group_sessions_per_user "
                         "thread_sessions_per_user allow_all_users require_mention max_turns",
                f"{_N}: read from the launch profile's gateway configuration",
                "gateway/config_loader.py:95-114,440-470")
RULES += _rules(ALLOWED, "custom_providers fallback_providers fallback_model",
                f"{_N}: provider access", "gateway/run.py:2353; hermes_cli/config.py:1063-1064", refuse=_provider_entry)

# agent
RULES += _rules(ALLOWED, _under("agent", "agent_cache api_max_retries auto_recovery_cycles bot_mode_protocol "
                                         "budget_warning_ratio build_wait_timeout clarify_timeout "
                                         "codex_request_compression "
                                         "cron_drain_timeout daybreak empty_response_guard "
                                         "environment_probe execution_guidance fast_auto_seconds "
                                         "gateway_auto_continue_freshness gateway_notify_interval "
                                         "gateway_startup_restore_drain_timeout gateway_startup_warmup_timeout "
                                         "gateway_timeout gateway_timeout_warning gateway_turn_lease_timeout "
                                         "image_input_mode intent_ack_continuation local_stream_stale_timeout "
                                         "max_turns offline_wait_minutes "
                                         "max_verify_nudges parallel_tool_call_guidance reasoning_overrides "
                                         "reconnect_attention_after restart_after_turn_timeout restart_drain_timeout "
                                         "run_budget_seconds sanitizer_heal_escalation_threshold service_tier "
                                         "session_stall_timeout stall_guards stream_drain_timeout stream_max_lifetime "
                                         "task_completion_guidance text_verbosity tool_use_enforcement turn_liveness "
                                         "verify_guidance verify_on_stop prefill_messages_file"),
                f"{_N}: timing, retries, prompt guidance, cost",
                "agent/agent_init.py:1105-1284; gateway/run_turn.py:425-430")
# Hermes 1.0.4 (d569a99e186, agent/media_input.py, gateway/run_inbound_native_media.py): auto, native or text, as
# agent.image_input_mode for images. Either way only the attachments of the member's own message are concerned:
# native sends them to the model as media parts, text gives the model the cached file's path (a turn without tools
# can do nothing with it, and the plugin keeps paths out of members' answers). No path, address or tool is chosen.
RULES += _rules(ALLOWED, _under("agent", "audio_input_mode video_input_mode"),
                f"{_N}: whether the member's own audio and video attachments reach the model as media or as a note",
                "agent/media_input.py:decide_media_input_mode; gateway/run_inbound_native_media.py")
# Hermes main 208d79e96c (after 1.1.2): for a model of a ChatGPT login (provider openai-codex), whether an agent keeps one
# WebSocket for its requests or sends each over HTTP, as before the key. Only false turns it off (agent/codex_headers.py:
# codex_agent_flag); no value names an address, a file, a command or a tool. The socket goes to the address, and with the
# headers and the login, the HTTP request has, only where that address is OpenAI's own, and each agent has one of its own
# (agent/transports/codex_websocket.py:_handshake_key, CodexSocket); the text of a request is the same. So as
# agent.codex_request_compression above, beside it in Hermes' defaults.
RULES += _rules(ALLOWED, "agent.codex_websocket", f"{_N}: how requests to the provider of a ChatGPT login are carried",
                "agent/transports/codex_websocket.py:_socket_stream,_handshake_key; agent/codex_headers.py:codex_agent_flag "
                "(main be67ceb3adc1)")
RULES += _rules(ALLOWED, "agent.system_prompt", "the operator's text for the member's system prompt",
                "gateway/run_config_loaders.py:183-191,307-326")
RULES += _rules(ALLOWED, "agent.coding_context", f"{_N} for auto, focus and off: Discord is no coding surface",
                "agent/coding_context.py:30,140-147,262-277", refuse=_coding_context)

# context, memory
RULES += _rules(ALLOWED, "context.engine", "Hermes' own compressor", "agent/agent_init.py:1735-1784", refuse=_engine)
RULES += _rules(ALLOWED, "context.memory_trim", f"{_N}: memory housekeeping", "hermes_cli/mem_trim.py:40-60")
RULES += _rules(ALLOWED, "memory.provider", "no external memory provider", "agent/agent_init.py:1187-1214",
                refuse=_memory_provider)
RULES += _rules(ALLOWED, _under("memory", "nudge_interval write_approval prefetch_spill_enabled memory_char_limit "
                                          "user_char_limit"),
                f"{_N}: only with the memory tool or a provider, or sizes", "agent/turn_context.py:818-827")

# model and providers
RULES += [Rule(("model",), ALLOWED, "the model's name", "gateway/run.py:2844-2852", exact=True)]
RULES += _rules(ALLOWED, _under("model", "default model name provider base_url api_key key_env api_key_env api "
                                         "context_length extra_headers extra_body supports_vision ollama_num_ctx "
                                         "switch_context_confirm_tokens persist_switch_by_default"),
                f"{_N}: model and provider choice",
                "gateway/run_config_loaders.py:288-305; hermes_cli/runtime_provider.py:133-178")
RULES += _rules(ALLOWED, _under("model", "api_mode transport openai_runtime"), f"{_N} unless {CODEX_RUNTIME}",
                "hermes_cli/runtime_provider.py:340-350", refuse=_runtime)
RULES += _rules(LOCKED, "model.codex_bin", "names the binary a codex app-server turn runs",
                "hermes_cli/codex_runtime_switch.py:78-85; agent/codex_runtime.py:689-690")
RULES += _rules(ALLOWED, _under("providers.*", "name base_url api_key key_env api_key_env api models default_model "
                                               "default model context_length extra_headers extra_body provider "
                                               "provider_key enabled capabilities models_discovered "
                                               "session_affinity_header"),
                f"{_N}: provider access", "hermes_cli/config_providers.py:194-290")
RULES += _rules(ALLOWED, _under("providers.*", "api_mode transport openai_runtime"), f"{_N} unless {CODEX_RUNTIME}",
                "hermes_cli/runtime_provider.py:169-178,340-350", refuse=_runtime)
RULES += _rules(LOCKED, "providers.*.key_cmd", "runs a command on the host for every request of the member's turn",
                "agent/command_token_source.py:1-10,162-165; hermes_cli/runtime_provider_custom.py:283-285")

# gateway
RULES += _rules(ALLOWED, _under("gateway", "trust_recent_files_seconds message_timestamps quick_commands "
                                           "allow_all_users profile_routes multiplex_profiles auto_multiplex_migration "
                                           "standalone parked telemetry relay_url"),
                f"{_N}: zero while trust_recent_files is false, or read from the launch profile only",
                "gateway/platforms/base.py:835-842; gateway/config_loader.py:446-454; gateway/run.py:1810-1839")


def _ephemeral_port(value: Any) -> bool:
    """``gateway.api_port`` as Hermes reads "no pinned port" (``gateway/run_runtime_listener.py:
    private_listener_port``): absent, empty, ``"0"`` or the integer 0."""
    return value in (None, "", "0") or (type(value) is int and value == 0)


# Hermes 1.0.1 (b791b43724e): the port of the gateway's private loopback listener, read when a gateway starts in this
# profile (gateway/run_bootstrap.py, never in a routed member turn). It names a port, so only Hermes' default (0, an
# ephemeral port) passes.
RULES += _rules(LOCKED, "gateway.api_port", "pins the port of a gateway's private listener started in this profile",
                "gateway/run_runtime_listener.py:private_listener_port", ok=_ephemeral_port)
RULES += _rules(LOCKED, "gateway.media_delivery_allow_dirs",
                "answers could attach files from those folders", "gateway/media_policy.py:65-114,141-152")
RULES += _rules(LOCKED, "gateway.proxy_url",
                "sends the member's turn with its history to another Hermes server, where the toolsets do not apply",
                "gateway/run_turn.py:536-549")
RULES += _rules(LOCKED, "gateway.platforms platforms",
                "a platform block of the profile can start a bot of its own with this profile's command rules",
                "gateway/config_loader.py:148-181; gateway/run_adapters.py:1383-1411",
                blocks=((),) + tuple(("*",) + b for b in _PLATFORM_BLOCKS))

# hooks: one list per event and ``outbound`` (agent/shell_hooks.py:_parse_hooks, agent/outbound_webhooks.py:
# iter_configured_targets), and the block ``output_spill``
RULES += _rules(LOCKED, "hooks",
                "hooks of the profile run commands or post members' text to URLs in members' turns",
                "agent/shell_hooks.py:87-107,484-540; agent/outbound_webhooks.py:72-108",
                blocks=((), ("output_spill",)))
RULES += _rules(ALLOWED, _under("hooks.output_spill", "enabled max_chars preview_head preview_tail"),
                f"{_N}: size of a hook's context in the prompt", "tools/hook_output_spill.py:30-61")
RULES += _rules(LOCKED, "hooks_auto_accept", "accepts every hook of the profile without asking",
                "agent/shell_hooks.py:171,207,821-828", ok=_is_false)

# plugins
RULES += _rules(ALLOWED, "plugins.enabled", "the plugin, Hermes' bundled platform adapters and the platform plugins "
                "Hermes installed by default (restricted.default_platform_plugins) only",
                "hermes_cli/plugins.py:801-916", refuse=_enabled_plugins)
RULES += _rules(ALLOWED, "plugins.disabled", f"{_N}: only narrows", "hermes_cli/plugins_discovery.py:255-319")
RULES += _rules(ALLOWED, _under("plugins", "hook_callback_timeout load_timeout_seconds clone_timeout_seconds"),
                f"{_N}: timeouts", "hermes_cli/config_defaults.py (plugins)")
RULES += _rules(ALLOWED, "plugins.system_prompt_sections_max_chars",
                f"{_N}: size of what the profile's plugins may add to the system prompt",
                "hermes_cli/plugins_dispatch.py:160-170 (main a223631c1d15)")
RULES += _rules(ALLOWED, f"plugins.entries.{PLUGIN}.settings", "the plugin's own settings; it reads them from the "
                "default profile only", "dsp/config.py")
RULES += _rules(ALLOWED, "plugins.isolation", f"{_N} in process", "hermes_cli/plugin_isolation.py:105-115",
                refuse=_isolation)
RULES += _rules(LOCKED, "plugins.host", "an argv prefix the plugin host process runs under",
                "hermes_cli/plugin_isolation.py:118-142", blocks=((),))
# The deprecated allow_* switches are read with bool() (hermes_cli/plugin_capabilities.py:_legacy_gate_set);
# llm is the block of the allow_* switches for a plugin's model calls.
RULES += _rules(LOCKED, _under("plugins.entries.*", "allow_tool_override granted_capabilities fork_tools "
                                                    "mcp_allowlist allow_gateway_injection allow_platform_actions"),
                "widens what a loaded plugin may do", "hermes_cli/plugins.py:82; hermes_cli/plugins_injection.py:38")
RULES += _rules(LOCKED, "plugins.entries.*.llm", "widens what a loaded plugin may do",
                "hermes_cli/plugin_capabilities.py:_CAPABILITY_ROWS,_legacy_gate_set", blocks=((),))
# enabled, include and exclude per MCP server of the profile's plugins, laid over them in each served profile's MCP
# discovery. A member profile enables no plugin that brings a server; false (a server turned off) does no harm.
RULES += _rules(LOCKED, "plugins.mcp_tools",
                "switches the MCP servers of the profile's plugins on and chooses which of their tools Hermes registers",
                "hermes_cli/mcp_config.py:apply_portable_server_overrides; tools/mcp/transport.py:_portable_mcp_servers; "
                "gateway/run.py:_discover_gateway_mcp_tools", blocks=((), ("*",)))

# secrets: one block per secret manager, its ``enabled`` a switch read with bool() (agent/secret_sources/base.py:
# is_enabled); Bitwarden's ``encrypted_cache`` and 1Password's ``env`` (name -> reference) are blocks
RULES += _rules(LOCKED, "secrets", "runs a secret manager's command on the host when the profile is entered",
                "agent/runtime_scope.py:120-127; agent/secret_sources/onepassword.py:115-120,187",
                blocks=((), ("*",), ("*", "encrypted_cache"), ("*", "env")))

# security
RULES += _rules(ALLOWED, _under("security", "approval protected_instruction_files "
                                            "protected_instruction_extra_patterns acked_advisories "
                                            "allow_data_training_tiers_noninteractive"),
                f"{_N}: only with a tool, or startup notices", "hermes_cli/config_defaults.py:1721-1730")
# The blocklist itself narrows what @url: and the web tools fetch; its shared_files are read from host paths, and a
# refusal names the matching rule and its file (tools/website_policy.py:120-135): not classified.
RULES += _block("security.website_blocklist", f"{_N}: narrows what is fetched", "tools/website_policy.py")
RULES += _rules(ALLOWED, _under("security.website_blocklist", "enabled domains"), f"{_N}: narrows what is fetched",
                "tools/website_policy.py:120-135")
# Hermes 1.0.4 (c6f26285fdc): true refuses even a plain-http npm mirror for Hermes' package downloads; false is
# Hermes' default. Only narrows, and no download runs for a member's turn.
RULES += _rules(ALLOWED, "security.require_https_downloads", f"{_N}: only narrows Hermes' package downloads",
                "pm/downloader.py:_https_required")
RULES += _rules(ALLOWED, "security.allow_lazy_installs",
                f"{_N}: true is Hermes' default; it installs only packages Hermes names for a feature",
                "pm/install.py:185-214")
RULES += _rules(ALLOWED, "security.redact_phone_numbers", "phone numbers stay masked",
                "agent/redact_phone_policy.py:20-45", refuse=_phone_numbers)
RULES += _rules(LOCKED, "security.allow_private_urls security.fake_ip_ranges",
                "lets the gateway fetch private addresses for the profile", "utils/url_safety.py:128-164")
# The legacy spelling: Hermes' guard reads the profile's own security and browser keys and opts out of blocking
# private addresses when either is on (utils/url_safety.py:159-181, main 6e1207a8890; tools/url_safety.py on 0.23.2).
# The rest of browser acts only with a browser tool.
RULES += _rules(LOCKED, "browser.allow_private_urls", "lets the gateway fetch private addresses for the profile",
                "utils/url_safety.py:_resolve_allow_private_urls")

# skills
RULES += _rules(ALLOWED, _under("skills", "inline_shell_timeout auto_load index_desc_limit guard_agent_created "
                                          "write_approval ledger ledger_max_bytes tier1_advisory template_vars "
                                          "disabled platform_disabled"),
                f"{_N}: only with a skills tool, or only narrows", "agent/skill_utils.py:279-293")
RULES += _rules(ALLOWED, "skills.project_discovery",
                f"{_N}: the working directory is the plugin's empty folder, and trusting a project is locked",
                "agent/skill_utils.py:597-612")
RULES += _rules(LOCKED, "skills.inline_shell", "runs the shell lines of a skill a member loads with /<skill>",
                "agent/skill_preprocessing.py:47-75,145-159", ok=_is_false)
RULES += _rules(LOCKED, _under("skills", "external_dirs create_dir trusted_project_dirs"),
                "more skill sources, or host paths and values put into a member's turn",
                "agent/skill_utils.py:402-428,513-591,828-840; agent/skill_commands.py:218-233")
# skills.config holds the skills' variables by dotted name (agent/skill_utils.py:_resolve_dotpath): a skill reads its
# variable at whatever depth it names, and a mapping there is the variable's value, put into the skill's message as text
# with its keys (agent/skill_commands.py:227-241). Only the block itself is read key by key.
RULES += _rules(LOCKED, "skills.config", "more skill sources, or host paths and values put into a member's turn",
                "agent/skill_utils.py:759-803; agent/skill_commands.py:218-241", blocks=((),))

# speech: key by key at every provider's block since 4.2.7 (#672; lines at Hermes main 7945d567ccb, the same keys on
# 0.23.2 under tools/transcription_*.py and tools/tts_*.py). A rule per provider allowed each block whole before, and
# with it keys Hermes reads there and does not list in its DEFAULT_CONFIG, so no drift test names them: addresses that
# take the place of the provider's (the member's audio, or the text of an answer, and the profile's key go there), and
# files and folders of the host. Those are left to the operator (UNCLASSIFIED_KNOWN below), as is the text that can stand
# in place of such a file (``tts.gemini.style``, Hermes main 822cddc67528); the keys that choose model, voice, language and
# quality, and the profile's own key for the provider, are allowed here. A key Hermes adds is a finding until it is read.
RULES += _rules(ALLOWED, _under("stt", "enabled echo_transcripts language streaming cloud_trim_silence "
                                       "cloud_trim_threshold_db cloud_trim_keep_ms"),
                f"{_N}: settings of Hermes' own speech-to-text providers", "speech/transcription/transcriber.py:86-98")
# provider -> the keys Hermes reads in its block that choose how it transcribes or speaks. ``language`` of a
# speech-to-text provider: transcriber.py:_resolve_stt_language; ``max_text_length`` of a text-to-speech one:
# synthesis/delivery.py:_resolve_max_text_length. A model, or a Piper voice, may be a local model's path: Hermes loads
# weights from it, and no text of it reaches a turn.
_STT_KEYS = {
    "local": "model language initial_prompt vad vad_min_silence_ms no_speech_prob_threshold logprob_threshold "
             "unload_after_idle_seconds device compute_type",       # transcription/local.py, transcriber.py:389
    "groq": "model language", "mistral": "model language", "deepinfra": "model language",
    "openai": "model streaming_model language timeout max_retries api_key",   # cloud.py:56,505-528, streaming.py:505
    "xai": "model language format diarize",                                       # cloud.py:306-330
    "elevenlabs": "model_id language language_code tag_audio_events diarize",       # cloud.py:369-380
    "gemini": "model language mode"}                                              # cloud.py:439-444 (Hermes 1.0.3)
_TTS_KEYS = {
    "edge": "voice speed",                                                          # synthesis/providers.py:199
    "elevenlabs": "voice_id model_id streaming_model_id",                           # providers.py:222, streaming.py:252
    "openai": "model voice instructions consent_attestation pcm_sample_rate speed language api_key",
    "gemini": "model voice audio_tags",                                             # providers.py:495-573
    "xai": "voice_id language speed auto_speech_tags speech_tags optimize_streaming_latency sample_rate bit_rate "
           "text_normalization",                                                    # providers.py:301-317
    "mistral": "model voice_id",                                                    # providers.py:455-464
    "minimax": "model voice_id region group_id speed vol pitch emotion sample_rate bitrate",    # providers.py:368-421
    "kittentts": "model voice speed clean_text",                                    # synthesis/local.py:175-191
    "neutts": "model device",                                                       # synthesis/local.py:62-71
    "piper": "voice use_cuda speaker_id length_scale noise_scale noise_w_scale volume normalize_audio",
    "deepinfra": "model voice speed"}                                               # openai_compatible.py:232-246
for _name, _keys in _STT_KEYS.items():
    RULES += _block(f"stt.{_name}", f"{_N}: settings of Hermes' own {_name} speech-to-text", "speech/transcription/")
    RULES += _rules(ALLOWED, _under(f"stt.{_name}", _keys),
                    f"{_N}: how Hermes' own {_name} speech-to-text transcribes, and the profile's key for it",
                    "speech/transcription/cloud.py, local.py, streaming.py")
for _name, _keys in _TTS_KEYS.items():
    RULES += _block(f"tts.{_name}", f"{_N}: settings of Hermes' own {_name} text-to-speech", "speech/synthesis/")
    RULES += _rules(ALLOWED, _under(f"tts.{_name}", _keys + " max_text_length"),
                    f"{_N}: how Hermes' own {_name} text-to-speech speaks, and the profile's key for it",
                    "speech/synthesis/providers.py, openai_compatible.py, local.py, streaming.py")
RULES += _rules(ALLOWED, "stt.provider", "one of Hermes' own providers", "speech/transcription/settings.py:65-66",
                refuse=_speech_provider(STT_PROVIDERS, "stt"))
RULES += _rules(ALLOWED, "tts.keep_warm_seconds", f"{_N}: how long a local voice model stays loaded",
                "speech/synthesis/lifecycle.py:_keep_warm_seconds")
RULES += _block("tts.streaming", f"{_N}: how an answer is cut for speech", "speech/synthesis/streaming.py")
RULES += _rules(ALLOWED, "tts.streaming.min_len", f"{_N}: how an answer is cut for speech",
                "speech/synthesis/streaming.py:SentenceChunker.from_config")
# auto: the first usable of Hermes' own streamers; any other name pins one, a plugin's provider among them
RULES += _rules(ALLOWED, "tts.streaming.provider", "auto, or one of Hermes' own providers",
                "speech/synthesis/streaming.py:resolve_streaming_provider",
                refuse=_speech_provider(TTS_PROVIDERS, "tts", "auto"))
RULES += _rules(ALLOWED, "tts.provider", "one of Hermes' own providers", "speech/command_provider.py:339-341",
                refuse=_speech_provider(TTS_PROVIDERS, "tts"))
RULES += _rules(LOCKED, "stt.providers tts.providers",
                "a provider of the profile's own can be a command run on the host with the member's audio or text",
                "speech/command_provider.py:284-316,336-386", blocks=((), ("*",)))

# terminal
RULES += _rules(ALLOWED, "terminal.backend", "local", "gateway/cwd_placeholder.py:15-37", refuse=_backend)
# The legacy name of terminal.backend: Hermes reads it as the backend when terminal.backend is absent (main
# 6e1207a8890: hermes_cli/terminal_env.py:81-88, applied to a served profile through
# terminal_backends/terminal_scope.py:158). Without a rule an operator's entry for it, or for the terminal block, let
# another backend through. Held to local like terminal.backend, also beside it (where Hermes takes terminal.backend).
RULES += _rules(ALLOWED, "terminal.env_type", "local (the legacy name of terminal.backend)",
                "hermes_cli/terminal_env.py:81-88", refuse=_backend)
RULES += _rules(ALLOWED, _under("terminal", "auto_source_bashrc client_env_passthrough container_cpu container_disk "
                                            "container_memory container_persistent daemon_term_grace_seconds "
                                            "daytona_image degraded_mode docker_env docker_extra_args "
                                            "docker_forward_env docker_image docker_mount_cwd_to_workspace "
                                            "docker_network docker_run_as_host_user docker_shared_container_key "
                                            "docker_shm_size docker_snap_compat docker_volumes env_passthrough "
                                            "font_family home_mode modal_image modal_mode "
                                            "oneshot_completion_wait_seconds persistent_shell "
                                            "process_wait_auto_notify shell_init_files sync_back_max_bytes temp_dir "
                                            "timeout vercel_image vercel_runtime"),
                f"{_N}: only with the terminal, process or code tools", "tools/terminal_scope.py:169-271")
# Hermes main (9b57a85c8ff, NousResearch/hermes-agent#172209; lines at main 6e1207a8890): whether an SSH terminal
# uploads the profile's skills, credential files and caches to the SSH host and copies changes back
# (terminal_backends/ssh.py:174-180), and whether it forwards the variables a skill or terminal.env_passthrough
# names to that host (terminal_backends/ssh.py:381-390). Both default to true, which is what Hermes did before the
# keys existed, and false only narrows. Hermes acts on them only when it builds an SSH terminal
# (terminal_backends/backends.py:57-60,82-84,212-220; terminal_backends/lifecycle.py:39-44;
# tools/code_execution_tool.py:450-453; the prompt's backend probe only for a remote TERMINAL_ENV,
# agent/prompt_builder.py:1034-1036), and a member profile's backend must be local (terminal.backend above,
# TERMINAL_ENV in its .env). Neither names a host; a named machine sets both off itself
# (tools/user_device/machines.py:85-96).
RULES += _rules(ALLOWED, _under("terminal", "ssh_sync_files ssh_passthrough_env"),
                f"{_N}: only for an SSH terminal, which a member profile's local backend never builds",
                "terminal_backends/backends.py:57-60,82-84,212-220; terminal_backends/ssh.py:174-180,381-390")

# display
RULES += _rules(ALLOWED, _under("display", "background_process_notifications battery bell_on_complete bell_on_prompt "
                                           "busy_input_mode busy_steer_ack_enabled cli_layout cli_multiline_shortcuts "
                                           "cli_rebuild_scrollback_on_redraw cli_refresh_interval compact "
                                           "ephemeral_system_ttl file_mutation_verifier "
                                           "final_response_markdown focus_saved_tool_progress focus_view "
                                           "friendly_tool_labels inline_diffs inline_images interface "
                                           "interim_assistant_messages language memory_notifications persist_prompts "
                                           "persistent_output persistent_output_max_lines personality pet platforms "
                                           "program_resume program_status reasoning_full reasoning_style "
                                           "resume_display resume_exchanges resume_last_session "
                                           "resume_max_assistant_chars resume_max_assistant_lines "
                                           "resume_max_user_chars resume_skip_tool_only show_commentary show_cost "
                                           "show_reasoning spinner_token_flow status_bar status_phrases streaming "
                                           "suppress_warning_notifications timestamp_format timestamps "
                                           "tool_preview_length tool_progress tool_progress_command "
                                           "tool_progress_grouping tui_agents_nudge tui_auto_resume_recent tui_native "
                                           "tui_status_indicator turn_completion_explainer turn_summary "
                                           "user_message_preview vim_mode"),
                f"{_N}: display only, no file or host access", "gateway/display_config.py:3-38,100-120")
# The status phrases of every turn may come from files the section names (``path``, ``paths``: YAML files or folders
# of them under the profile's home, which Hermes reads and parses in each routed turn); the look at the home bounds the
# conventional ones only (the YAML at the top of the home and in its phrase folders), so naming others is locked (the
# fremd review of 4.2.5: aliases there held every turn 97 s). The phrases themselves stay allowed.
RULES += _rules(LOCKED, " ".join(f"{section}.{key}.{field}" for section in ("display", "display.platforms.*")
                                 for key in ("status_phrases", "generic_status_phrases") for field in ("path", "paths")),
                "names YAML files of the profile's home that Hermes reads and parses in every routed turn, beyond "
                "what the check looks at", "gateway/status_phrases.py:_merge_phrase_config,_iter_phrase_files")
RULES += _rules(ALLOWED, "display.skin", f"{_N}: display only; a plain name (the home's skins/ is looked at)",
                "hermes_cli/skin_engine.py:load_skin", refuse=_skin)
# Hermes 1.0.2 (855147e50bc) and main (78d70a1a1ff): how the CLI wraps answer rows; the next-prompt ghost text of the
# CLI, TUI and Desktop composers (one text-only request on the session's model, only for those surfaces: a Discord
# turn has no composer).
RULES += _rules(ALLOWED, "display.answer_wrap", f"{_N}: how the CLI wraps answer rows",
                "hermes_cli/cli_modern_layout.py:answer_wrap_from_config")
RULES += _rules(ALLOWED, "display.prompt_suggestions", f"{_N}: next-prompt suggestions for the CLI, TUI and Desktop "
                "composers, not for Discord", "agent/prompt_suggestion.py:_COMPOSER_PLATFORMS,_worth_predicting")

# platform_toolsets of other platforms: only with that platform's own adapter, whose enabling is locked; a toolset
# Hermes reads there as use of a feature that left its core is refused (_left_core_toolsets)
RULES += _rules(ALLOWED, "platform_toolsets.*", f"{_N}: only for a platform adapter of the profile's own",
                "hermes_cli/tools_config.py:611-618; hermes_cli/left_core_migration/homes.py:_toolset_listed",
                refuse=_left_core_toolsets)

# Top-level platform blocks: settings of an adapter of the profile's own; enabling one, or a token, is locked.
_DISCORD_KEYS = ("allow_any_attachment allowed_channels approval_mentions auto_thread bots_require_inline_mention "
                 "channel_prompts dm_role_auth_guild free_response_auto_thread free_response_channels history_backfill "
                 "history_backfill_limit max_attachment_bytes missed_message_backfill reactions require_mention "
                 "server_actions thread_require_mention voice_channel_inactivity_timeout_seconds voice_fx "
                 "voice_playback_timeout_seconds websocket_event_max_silence_seconds "
                 "websocket_heartbeat_ack_max_age_seconds websocket_liveness_failure_threshold "
                 "websocket_liveness_interval_seconds websocket_max_latency_seconds")
RULES += _rules(ALLOWED, _under("discord", _DISCORD_KEYS),
                f"{_N}: settings of the Discord adapter, which for routed members is the default profile's",
                "gateway/run.py:1808-1849; plugins/platforms/discord/adapter.py:4669-4672")
RULES += _rules(ALLOWED, _under("slack", "allowed_channels channel_prompts free_response_channels "
                                         "ignore_other_user_mentions require_mention require_mention_channels "
                                         "thread_require_mention")
                + " " + _under("telegram", "allowed_chats channel_prompts extra reactions")
                + " " + _under("matrix", "allowed_rooms free_response_rooms require_mention")
                + " " + _under("mattermost", "allowed_channels channel_prompts free_response_channels require_mention"),
                f"{_N} for Discord turns: settings of another platform's adapter", "gateway/config_loader.py:193-205")


_PLATFORM_BLOCK_WHY = ("a platform block of the profile can start a bot of its own, with this profile's command rules: "
                       "Hermes enables a platform plugin whose adapter finds its credentials in the block "
                       "(is_connected), also without enabled or a token")
_PLATFORM_BLOCK_WHERE = ("gateway/config_loader.py:merge_platform_sections,_bridged_keys; "
                         "gateway/config_env.py:_enable_plugin_platform")


def _platform_rules(names: Iterable[str]) -> list[Rule]:
    """The rules of each platform name: its top-level block (``<name>:``, read as the platform's
    ``PlatformConfig``, its other keys bridged into ``extra``) and ``gateway.<name>`` are locked as a whole, every key
    a reviewed rule does not allow (``discord.require_mention``, ``slack.allowed_channels``, ...); ``enabled`` is
    locked unless off, a token always, ``channel_overrides`` allowed."""
    out: list[Rule] = []
    for name in sorted(set(names)):
        out += [Rule((name,), LOCKED, _PLATFORM_BLOCK_WHY, _PLATFORM_BLOCK_WHERE, blocks=_PLATFORM_BLOCKS),
                Rule((name, "enabled"), LOCKED, f"{'Discord' if name == 'discord' else name} is enabled in this "
                     "profile: a bot of its own would follow this profile's command rules, which have no admin list",
                     "gateway/config_loader.py:362-389; gateway/run_adapters.py:1383-1411", ok=_is_false),
                Rule((name, "token"), LOCKED, "a bot token of the profile's own", "gateway/config.py:576"),
                Rule((name, "channel_overrides"), ALLOWED, f"{_N}: model, provider and the operator's prompt per "
                     "channel", "gateway/run_config_loaders.py:42-71,224-232"),
                Rule(("gateway", name), LOCKED, _PLATFORM_BLOCK_WHY, "gateway/config_loader.py:148-181",
                     blocks=_PLATFORM_BLOCKS)]
    return out


# The keys Hermes reads below ``gateway`` as gateway settings of its own (``gateway/config_loader.py:_TOPLEVEL_BRIDGE``,
# 0.23.2 to main 6e1207a8890; ``stt`` and ``streaming`` are blocks): no platform block, whatever their value
# (``Rules.may_be_a_platform_block``). Their class is what it was; the contract suite checks this list is not behind.
GATEWAY_SETTINGS = frozenset((
    "always_log_local filter_silence_narration group_sessions_per_user loop_watchdog loop_watchdog_max_strikes "
    "loop_watchdog_probe_interval_s loop_watchdog_probe_timeout_s max_concurrent_sessions multiplex_profiles "
    "profile_routes quick_commands reset_triggers room_link_url session_store_max_age_days streaming stt "
    "stt_echo_transcripts systemd_watchdog_seconds thread_sessions_per_user unauthorized_dm_behavior "
    "unauthorized_dm_decline_message write_sessions_json").split())

# A top-level key no rule knows may be the block of a platform a plugin registers that the check does not know (the
# set of platform names is not fully known when the check runs: a plugin loaded by other means than a profile's
# plugins folder can register any name): its switch, token and api_key are locked as a platform's are, whatever the
# operator allows. Hermes reads such a block only for a registered name, exactly as written (``platform_section``).
_UNKNOWN_HEAD_RULES = (
    Rule(("*", "enabled"), LOCKED, "may switch on the platform of a plugin the check does not know: a bot of the "
         "profile's own would follow this profile's command rules", "gateway/config_loader.py:platform_section; "
         "gateway/config.py:Platform._missing_", ok=_is_false),
    Rule(("*", "token"), LOCKED, "may be the bot token of a platform a plugin registers", "gateway/config.py:576"),
    Rule(("*", "api_key"), LOCKED, "may be the credential of a platform a plugin registers",
         "gateway/config.py:PlatformConfig._TYPED_KEYS"))


# ── required values ──────────────────────────────────────────────────────────────────────────────────

@dataclass(frozen=True)
class Required:
    value: Any
    why: str
    where: str = ""
    as_set: bool = False
    # A YAML list that holds at least these names: the plugin writes its entries one by one (``member_wish``), and
    # an entry the operator adds only narrows further. Not among :func:`required_values` (single values).
    at_least: bool = False
    # Not every Hermes has the setting: it is written, and has to be there, only where the running Hermes' own defaults
    # name it, or where Hermes cannot say them (:func:`asked_for`); a line an earlier apply wrote stays on every Hermes
    # (:func:`required_values`). What the file holds there has to be the value everywhere, but for :data:`INHERITS`.
    where_known: bool = False


WORKSPACE = object()       # the profile's workspace path (Context.workspace)
TOOLSETS_OFF = object()    # every toolset Hermes could give a member's Discord turn but the plugin's (Context)

INHERITS: Path_ = ("auth", "inherit_default_logins")

REQUIRED_VALUES: dict[Path_, Required] = {
    ("platform_toolsets", "discord"): Required(
        list(MEMBER_TOOLSETS), "members' turns get the plugin's tools and no MCP server of the profile",
        "hermes_cli/tools_config.py:611-618,660-692", as_set=True),
    ("gateway", "strict"): Required(True, "answers attach files only from Hermes' trusted folders",
                                    "gateway/media_policy.py:65-114"),
    ("gateway", "trust_recent_files"): Required(False, "recently written files do not count as trusted",
                                                "gateway/platforms/base.py:824-842"),
    ("terminal", "cwd"): Required(
        WORKSPACE, "@file:, @folder:, @diff and @git: in a member's message and the context files of the system "
        "prompt resolve in the profile's own empty folder instead of the gateway's home",
        "gateway/session_context_refs.py:34-44; agent/prompt_builder.py:1622-1631"),
    ("memory", "memory_enabled"): Required(False, "the profile's MEMORY.md stays out of members' system prompt",
                                           "agent/agent_init.py:1162-1185; tools/memory_tool.py:306-309"),
    ("memory", "user_profile_enabled"): Required(False, "the profile's USER.md stays out of members' system prompt",
                                                 "agent/agent_init.py:1162-1185; tools/memory_tool.py:306-309"),
    ("display", "credits_notices"): Required(
        False, "notices about the provider account of the profile (with a Nous provider: credits used, the cap, a "
        "spent grant, depletion) stay out of members' chats",
        "agent/rate_limit_credits.py:_credits_notices_enabled; gateway/run_turn_runner.py:_notice_callback_sync"),
    ("agent", "disabled_toolsets"): Required(
        TOOLSETS_OFF, "members' turns get no toolset but the plugin's: Hermes reads the Discord list as complete only "
        "while it names a toolset registered in the process, and turns toolsets on beside it by itself (x_search "
        "with xAI credentials, plugin toolsets, newly shipped ones); it takes this list off last, on every path",
        "hermes_cli/tools_config.py:_get_platform_tools; gateway/run_turn.py:_resolve_turn_toolsets; "
        "model_tools.py:_select_tool_names", as_set=True, at_least=True),
    # Hermes 1.0.4 (3250cf5eae1, lines at main 6e1207a8890): without the key Hermes applies every update its daily
    # check finds, per served profile (gateway/run.py:4209-4212), and loads the new code into the running gateway.
    ("plugins", "auto_apply"): Required(
        False, "Hermes does not update the member profile's plugins by itself: with the key absent, Hermes 1.0.4 and "
        "newer apply each update the gateway's daily check finds for the profile (the plugin's own copy, the other "
        "plugins installed there) and load the new code into the running gateway, so members' turns would run code "
        "no operator moved there, outside the order the upgrade notes give",
        "hermes_cli/plugins_cadence.py:122-130,385-390; hermes_cli/plugins_auto_update.py:95-114"),
    # Hermes main 08aa349033 (after 1.1.2; lines at be67ceb3adc1). Hermes reads the setting in the file of the profile that
    # searches and in that of the profile it names, before it opens the other one's sessions, and takes its absence as true
    # (tools/session_search_tool.py:_allows_cross_profile, _resolve_profile_db). A member's turn has no session_search
    # (agent.disabled_toolsets above; tests/contract/test_member_profile_reach.py pins it), and in the gateway Hermes keeps a
    # search that runs for a profile but the default one to that profile's sessions (_cross_profile_reads_confined). So nothing
    # of a member's turn hangs on it: it is asked for all the same, so that a member profile says itself that its sessions and
    # those of the other profiles stay apart, whatever starts in it and whoever names it. Text is no answer, "false" neither:
    # the plugin writes the value. A ${...} reference is none either.
    ("session_search", "allow_cross_profile"): Required(
        False, "Hermes' session search reads no other profile's sessions from the member profile, and none of the member "
        "profile's from another",
        "tools/session_search_tool.py:_allows_cross_profile,_resolve_profile_db", where_known=True),
    # The value and nothing more: the check does not say whether the profile has a login.
    INHERITS: Required(
        False, "a member profile has to carry this value; the check does not say whether the profile has a login, or whose",
        "hermes_cli/login_inheritance.py:inherits_default_logins", where_known=True),
}


def asked_for(path: Path_, spec: Required, defaults: Optional[Mapping[str, Any]]) -> bool:
    """Whether the value has to be in a member profile of the running Hermes, whose own defaults are ``defaults`` (None: it
    cannot say them): each one but a setting this Hermes does not have (``Required.where_known``)."""
    node: Any = defaults
    if not spec.where_known or node is None:
        return True
    for key in path:
        if not isinstance(node, Mapping) or key not in node:
            return False
        node = node[key]
    return True


def required_values(workspace: str, defaults: Optional[Mapping[str, Any]] = MappingProxyType({}),
                    written: Collection[str] = ()) -> dict[str, Any]:
    """The single values :data:`REQUIRED_VALUES` asks for, as dotted key -> value (what ``member_wish`` writes as
    values; a list it writes entry by entry, ``at_least``, is not among them), on the Hermes whose own defaults are
    ``defaults`` (:func:`asked_for`), and those the plugin has ``written`` into the profile before: a Hermes without the
    setting does not read the line, and the next one that has it finds the profile as it was."""
    return {dotted(path): (workspace if spec.value is WORKSPACE else _copy(spec.value))
            for path, spec in REQUIRED_VALUES.items()
            if not spec.at_least and (asked_for(path, spec, defaults) or dotted(path) in written)}


def _set_by(path: Path_, spec: Required, defaults: Optional[Mapping[str, Any]]) -> str:
    """For the finding at a setting not every Hermes has: what an apply does about it on the running one, and the command."""
    if not spec.where_known:
        return ""
    by_hand = f"`hermes -p <profile> config set {dotted(path)} {str(spec.value).lower()}`"
    if asked_for(path, spec, defaults):
        return f"; an apply writes it, and so does {by_hand}"
    return ("; the running Hermes does not have this setting, so an apply leaves it as it is, unless an earlier one wrote it: take "
            f"the line out, or set it with {by_hand}")


def _in_the_way(config: Mapping[str, Any], path: Path_) -> str:
    """What the finding for the missing ``path`` adds where a key above it holds something else than a block of settings: an
    apply does not replace that (``docpath.set_``)."""
    node: Any = config
    for size, key in enumerate(path[:-1], 1):
        node = node.get(key)
        if node is None:
            break
        if not isinstance(node, Mapping):
            return (f" (not while {dotted(path[:size])} is no block of settings: an apply does not replace it, so take it out "
                    "first)")
    return ""


def _copy(value: Any) -> Any:
    return list(value) if isinstance(value, list) else value


# ── known, deliberately not classified (the operator may allow them) ───────────────────────────────

_AUDIO_ADDRESS = ("an address in place of the provider's: the audio members send and the profile's key for the provider go "
                  "there")
_ANSWER_ADDRESS = ("an address in place of the provider's: the text of answers that are spoken and the profile's key for "
                   "the provider go there")

UNCLASSIFIED_KNOWN: dict[str, str] = {
    **{f"stt.{name}.base_url": _AUDIO_ADDRESS for name in ("openai", "xai", "elevenlabs", "deepinfra", "gemini")},
    **{f"tts.{name}": _ANSWER_ADDRESS
       for name in ("openai.base_url", "xai.base_url", "xai.streaming_url", "elevenlabs.base_url", "elevenlabs.wss_url",
                    "gemini.base_url", "mistral.base_url", "minimax.base_url", "deepinfra.base_url")},
    # speech/synthesis/providers.py:_read_gemini_persona_prompt, _rewrite_gemini_tts_audio_tags
    "tts.gemini.persona_prompt_file": "a file of the host, read whole for each spoken answer: its text goes to Google's "
                                      "speech model (and, with audio_tags, to the auxiliary model that rewrites what is "
                                      "spoken)",
    # speech/synthesis/providers.py:_generate_gemini_tts (main d59eeca537cb)
    "tts.gemini.style": "a text on how spoken answers sound, in place of the one in persona_prompt_file",
    # speech/synthesis/local.py:62-71, neutts_synth.py:40-64
    "tts.neutts.ref_audio": "a file of the host: the recording whose voice spoken answers imitate",
    "tts.neutts.ref_text": "a file of the host, read whole for each spoken answer: the words of the reference recording",
    "tts.piper.voices_dir": "a folder of the host where Hermes looks for voice models and downloads them to "
                            "(speech/synthesis/local.py:120-124)",
    "cron": "jobs in the profile's cron/jobs.json run as the profile; what a cron agent of a member profile can do "
            "was not examined",
    "curator": "a background fork over the profile's skills; runs per served profile, not per turn",
    "moa": "with a mixture-of-agents model, save_traces writes the full prompts to a folder of the profile's choice",
    "local_runtime": "can start Hermes' local model server",
    "mcp_servers": "no MCP tool reaches a member's turn (no_mcp), but serving the profile starts stdio servers",
    "quick_commands": "read from the launch profile; not examined for the member profile",
    # browser/launcher.py:chromium_sandbox_required (main 733cb93ef362). No tool of a member's turn starts that browser.
    "browser.chromium_sandbox": "whether the browser of Hermes' browser tools and Bot Desktop may start without its sandbox",
    "display.runtime_footer": "the footer field cwd shows a host path in members' answers",
    "agent.environment_hint": "the operator's text in the system prompt; HERMES_ENVIRONMENT_HINT wins over it",
    "agent.coding_instructions": "the operator's text; takes effect only with coding_context on, which is refused",
    "agent.reasoning_echo": "where Hermes reads it was not traced",
    "security.redact_secrets": "false stops redaction in the profile's own logs and state; answers to Discord "
                               "stay redacted",
    "security.website_blocklist.shared_files": "rule files read from host paths; a refused fetch names the matching "
                                               "rule and its file (tools/website_policy.py:120-135)",
    "plugins.auto_update_check_hours": "how often the gateway checks the profile's plugins for updates (a network "
                                       "fetch and a receipt); with plugins.auto_apply false, which the plugin "
                                       "writes, it applies none",
    **{f"gateway.{name}": "process and adapter settings, read from the launch profile; not examined one by one"
       for name in ("bot_loop_guard delivery_ledger loop_watchdog loop_watchdog_max_strikes "
                    "loop_watchdog_probe_interval_s loop_watchdog_probe_timeout_s max_inbound_media_bytes "
                    "platform_connect_timeout respawn_storm restart_loop_guard scale_to_zero service_install_choice "
                    "sessiondb_loop_guard signal_interrupt_grace_timeout startup_watchdog "
                    "startup_watchdog_timeout_seconds trust_env unmanaged_idle_exit_seconds write_sessions_json"
                    ).split()},
    **{name: "a gateway setting read from the launch profile; not examined one by one"
       for name in ("reset_triggers always_log_local write_sessions_json filter_silence_narration room_link_url "
                    "unauthorized_dm_behavior unauthorized_dm_decline_message systemd_watchdog_seconds "
                    "on_all_adapters_down sessions_dir session_store_max_age_days").split()},
    "honcho": "no reader found",
    "session_reset": "no reader found",
}
# Those of them where an empty value is a finding on every Hermes: one without the key does not read the line, and one that
# has it puts the value in place of its default.
SET_WHEN_EMPTY = frozenset({("browser", "chromium_sandbox")})


# ── matching ─────────────────────────────────────────────────────────────────────────────────────────

def _matches(pattern: Path_, path: Path_, exact: bool) -> bool:
    if len(path) < len(pattern) or (exact and len(path) != len(pattern)):
        return False
    return all(p == "*" or p == s for p, s in zip(pattern, path))


def _rank(rule: Rule) -> tuple[int, int, int]:
    return (len(rule.pattern), -sum(1 for p in rule.pattern if p == "*"), 1 if rule.cls == LOCKED else 0)


class Rules:
    """The rules for one set of platform names, indexed by first segment."""

    def __init__(self, platforms: Iterable[str] = ()) -> None:
        self.platforms = frozenset(PLATFORMS) | frozenset(platform_key(p) for p in platforms)
        self.by_head: dict[str, list[Rule]] = {}
        for rule in RULES + _platform_rules(self.platforms):
            self.by_head.setdefault(rule.pattern[0], []).append(rule)
        self.known_heads = frozenset(self.by_head) | {split(k)[0] for k in UNCLASSIFIED_KNOWN} \
            | {p[0] for p in REQUIRED_VALUES}
        # every node above one the allowlist names
        self._above: dict[int, set[Path_]] = {}
        for pattern in [r.pattern for rules in self.by_head.values() for r in rules] \
                + [split(k) for k in UNCLASSIFIED_KNOWN] + list(REQUIRED_VALUES):
            for size in range(1, len(pattern)):
                self._above.setdefault(size, set()).add(pattern[:size])

    def read_key_by_key(self, path: Path_, rule: Optional[Rule]) -> bool:
        """Whether the allowlist reads the node ``path`` (``rule``: its rule) as a block, one key at a time: a rule says
        so (``Rule.block``), or none reads the node itself while it names keys below it."""
        if rule is not None:
            return rule.block
        return _known(path) is None and any(_matches(node, path, True) for node in self._above.get(len(path), ()))

    def best(self, path: Path_) -> Optional[Rule]:
        if not path:
            return None
        # gateway.<key> names a platform as Hermes compares keys (``merge_platform_sections`` takes it when
        # ``Platform(key)`` resolves: stripped, lower case, a manifest name for its directory's platform).
        if len(path) > 1 and path[0] == "gateway" and path[1] != platform_key(path[1]) \
                and platform_key(path[1]) in self.platforms:
            path = ("gateway", platform_key(path[1])) + tuple(path[2:])
        found = [r for r in self.by_head.get(path[0], ()) if _matches(r.pattern, path, r.exact)]
        if not found and path[0] not in self.known_heads:
            found = [r for r in _UNKNOWN_HEAD_RULES if _matches(r.pattern, path, r.exact)]
        return max(found, key=_rank) if found else None

    def may_be_a_platform_block(self, path: Path_, value: Any) -> bool:
        """``gateway.<key>`` holding settings where no rule knows ``key``: Hermes reads it as the block of the
        platform ``key`` names whenever one is registered by that name (``merge_platform_sections``), also one the
        check does not know, so it is locked as a platform's block (fail closed). Hermes' own gateway settings
        (:data:`GATEWAY_SETTINGS`, and those not classified on purpose, :data:`UNCLASSIFIED_KNOWN`) stay what they
        are."""
        return len(path) == 2 and path[0] == "gateway" and isinstance(value, dict) and bool(value) \
            and path[1] not in GATEWAY_SETTINGS and self.best(path) is None and _known(path) is None


_RULES_CACHE: dict[frozenset[str], Rules] = {}


def rules_for(platforms: Iterable[str] = ()) -> Rules:
    key = frozenset(PLATFORMS) | frozenset(platform_key(p) for p in platforms)
    if key not in _RULES_CACHE:
        _RULES_CACHE[key] = Rules(key)
    return _RULES_CACHE[key]


_KNOWN_DEPTH = max(len(split(key)) for key in UNCLASSIFIED_KNOWN)


def _known_key(path: Path_) -> Optional[Path_]:
    """The key of :data:`UNCLASSIFIED_KNOWN` at or above ``path``."""
    for size in range(min(len(path), _KNOWN_DEPTH), 0, -1):
        if dotted(path[:size]) in UNCLASSIFIED_KNOWN:
            return path[:size]
    return None


def _known(path: Path_) -> Optional[str]:
    key = _known_key(path)
    return UNCLASSIFIED_KNOWN[dotted(key)] if key is not None else None


def classify(path: str, *, platforms: Iterable[str] = ()) -> str:
    """``locked`` | ``required`` | ``allowed`` | ``unclassified`` for a dotted key path, whatever its value. A
    path whose rule refuses certain values (``context.engine``) is ``allowed``: the operator cannot allow those
    values, and the path itself needs nothing from them."""
    parts = split(path)
    if parts in REQUIRED_VALUES:
        return REQUIRED
    rule = rules_for(platforms).best(parts)
    return rule.cls if rule is not None else UNCLASSIFIED


def is_known_unclassified(path: str) -> bool:
    """Whether ``path`` is deliberately not classified (:data:`UNCLASSIFIED_KNOWN`, or below such a path)."""
    return _known(split(path)) is not None


def unlock_problem(entry: str, *, platforms: Iterable[str] = ()) -> Optional[str]:
    """Why an entry of the operator's ``member_profile_keys`` allows nothing, or None when it allows the paths
    at and below it that are not classified (never a locked or required path, nor a refused value).
    ``env:<NAME>`` allows that one name in the profile's .env (a name Hermes files under ``messaging`` stays
    locked: that is decided where Hermes' classification is at hand, :func:`env_finding`)."""
    text = str(entry or "").strip()
    if text.startswith(ENV_PREFIX):
        name = text[len(ENV_PREFIX):]
        if not env_name_valid(name):
            return f"{text!r} is not an environment variable name"
        if name in ENV_LOCKED:
            return f"{name} is locked: {ENV_LOCKED[name]}"
        if name in PLATFORM_ENV:
            return f"{name} is locked: a platform adapter's setting or credential (a bot of the profile's own)"
        return None
    parts = split(text)
    if not text or not expressible(parts):
        return f"{text!r} is not a dotted key path"
    cls = classify(text, platforms=platforms)
    if cls == LOCKED:
        return f"{text} is locked: {rules_for(platforms).best(parts).why}"
    if cls == REQUIRED:
        return f"{text} is set by the plugin"
    return None


# ── the profile's .env ───────────────────────────────────────────────────────────────────────────────

# A served profile's .env is its secret scope (``agent/runtime_scope.py:120-127``): every name in it is what Hermes'
# readers (``get_secret``, ``get_env_value``) find in that profile's turns. Hermes classifies the names it knows
# (``hermes_cli.config.OPTIONAL_ENV_VARS``, each with a ``category``) and maps ``TERMINAL_*`` onto ``terminal:``
# keys (``TERMINAL_CONFIG_ENV_MAP``, projected into the profile's terminal policy below config.yaml:
# ``tools/terminal_scope.py:169-247``). ``EnvContext`` carries both from the running Hermes.
ENV_PREFIX = "env:"
ENV_PROVIDER = "provider"          # model providers' credentials and endpoints: allowed
ENV_MESSAGING = "messaging"        # platform adapters' credentials and settings: locked

ENV_LOCKED: dict[str, str] = {
    "GATEWAY_PROXY_URL": "Hermes would send members' turns with their history to another Hermes server, where the "
                         "profile's toolsets do not apply (gateway/run_turn.py:536-549)",
    "GATEWAY_PROXY_KEY": "the key for sending members' turns to another Hermes server (gateway/run_turn.py:536-549)",
    "DISCORD_BOT_TOKEN": "Hermes would run a bot of its own for it, with this profile's command rules",
    "HERMES_ACCEPT_HOOKS": "accepts every shell hook without asking (agent/shell_hooks.py:821-828)",
    "HERMES_ENABLE_PROJECT_PLUGINS": "loads plugins from the working directory's .hermes/plugins "
                                     "(hermes_cli/plugins_discovery.py:199-204)",
    # Hermes reads it as use of its Camofox backend, which left its core, when config.yaml selects no browser
    # provider, and installs the camofox plugin into the profile by itself
    # (hermes_cli/left_core_migration/feature_use.py:camofox_in_use; the browser.cloud_provider rule above)
    "CAMOFOX_URL": "Hermes reads it as use of its Camofox backend, which left its core, and installs the camofox "
                   "plugin into the profile by itself (hermes_cli/left_core_migration/feature_use.py:camofox_in_use)",
    # The environment spellings of locked and required keys (main 6e1207a8890). Hermes reads these from the process
    # environment only, which a routed member's turn does not take from the member profile's .env (it binds that
    # file as the turn's secret scope, agent/secret_scope.py); a run of Hermes in this profile alone loads its .env
    # into the process environment (hermes_cli/env_loader.py:load_hermes_dotenv), as HERMES_ACCEPT_HOOKS above.
    "HERMES_ALLOW_PRIVATE_URLS": "lets the gateway fetch private addresses, as security.allow_private_urls "
                                 "(utils/url_safety.py:_resolve_allow_private_urls)",
    "HERMES_MEDIA_DELIVERY_STRICT": "answers could attach files from outside Hermes' trusted folders, as "
                                    "gateway.strict (gateway/media_policy.py:media_delivery_strict)",
    "HERMES_MEDIA_TRUST_RECENT_FILES": "recently written files would count as trusted, as gateway.trust_recent_files "
                                       "(gateway/media_policy.py:media_delivery_trust_recent)",
    "HERMES_MEDIA_ALLOW_DIRS": "answers could attach files from those folders, as gateway.media_delivery_allow_dirs "
                               "(gateway/media_policy.py:media_delivery_allow_dirs)",
    "HERMES_LOCAL_STT_COMMAND": "a command run on the host with the member's audio, as a speech provider of the "
                                "profile's own (speech/transcription/local.py:64)",
    "HERMES_IGNORE_USER_CONFIG": "Hermes would ignore the profile's config.yaml and every value the plugin writes "
                                 "there (hermes_cli/config_backend.py:185)",
}

# .env names that are a platform adapter's setting or credential where Hermes' own list does not file them under
# messaging (main 6e1207a8890: the platforms that left core list none, ``RAFT_PROFILE`` is a ``setting``): each
# switches its platform on for the profile, a bot of its own (``env_enablement_fn``, ``is_connected``,
# ``hermes_cli/left_core_migration/platform_use.py``, which installs the platform's plugin for them). The running
# Hermes' names are added at check time (``EnvContext.categories``, ``restricted.env_categories``).
PLATFORM_ENV = frozenset(
    "RAFT_PROFILE HASS_TOKEN HASS_URL "
    "DINGTALK_ALLOWED_USERS DINGTALK_CLIENT_ID DINGTALK_CLIENT_SECRET DINGTALK_HOME_CHANNEL DINGTALK_HOME_CHANNEL_NAME "
    "DINGTALK_WEBHOOK_URL FEISHU_ALLOWED_USERS FEISHU_ALLOW_ALL_USERS FEISHU_APP_ID FEISHU_APP_SECRET FEISHU_DOMAIN "
    "FEISHU_ENCRYPT_KEY FEISHU_HOME_CHANNEL FEISHU_HOME_CHANNEL_NAME FEISHU_VERIFICATION_TOKEN QQBOT_HOME_CHANNEL "
    "QQBOT_HOME_CHANNEL_NAME QQBOT_HOME_CHANNEL_THREAD_ID QQ_ALLOWED_USERS QQ_ALLOW_ALL_USERS QQ_APP_ID QQ_CLIENT_SECRET "
    "QQ_GROUP_ALLOWED_USERS QQ_MARKDOWN_SUPPORT QQ_PORTAL_HOST QQ_SANDBOX QQ_STT_BASE_URL QQ_STT_MODEL "
    "WECOM_ALLOWED_USERS WECOM_BOT_ID WECOM_HOME_CHANNEL WECOM_SECRET WECOM_WEBSOCKET_URL WECOM_CALLBACK_AGENT_ID "
    "WECOM_CALLBACK_CORP_ID WECOM_CALLBACK_CORP_SECRET WECOM_CALLBACK_ENCODING_AES_KEY WECOM_CALLBACK_TOKEN "
    "WEIXIN_ACCOUNT_ID WEIXIN_ALLOWED_USERS WEIXIN_ALLOW_ALL_USERS WEIXIN_BASE_URL WEIXIN_CDN_BASE_URL WEIXIN_DM_POLICY "
    "WEIXIN_GROUP_ALLOWED_USERS WEIXIN_GROUP_POLICY WEIXIN_HOME_CHANNEL WEIXIN_HOME_CHANNEL_NAME "
    "WEIXIN_SPLIT_MULTILINE_MESSAGES WEIXIN_TOKEN YUANBAO_ALLOWED_USERS YUANBAO_ALLOW_ALL_USERS YUANBAO_API_DOMAIN "
    "YUANBAO_APP_ID YUANBAO_APP_KEY YUANBAO_APP_SECRET YUANBAO_BOT_ID YUANBAO_DM_ALLOW_FROM YUANBAO_DM_POLICY "
    "YUANBAO_GROUP_ALLOW_FROM YUANBAO_GROUP_POLICY YUANBAO_HOME_CHANNEL YUANBAO_HOME_CHANNEL_NAME YUANBAO_ROUTE_ENV "
    "YUANBAO_WS_URL "
    # Microsoft Graph webhook (gateway/config_env.py:_msgraph_webhook, read through the profile's secret scope): the
    # switch turns the platform on for a served profile, which then gets a listener of its own on the shared one
    "MSGRAPH_WEBHOOK_ENABLED MSGRAPH_WEBHOOK_PORT MSGRAPH_WEBHOOK_CLIENT_STATE MSGRAPH_WEBHOOK_ACCEPTED_RESOURCES "
    "MSGRAPH_WEBHOOK_ALLOWED_SOURCE_CIDRS".split())


@dataclass(frozen=True)
class EnvContext:
    """Hermes' own classification of .env names: ``categories`` (name -> category, ``OPTIONAL_ENV_VARS``) and
    ``terminal`` (``TERMINAL_*`` name -> ``terminal:`` key, ``TERMINAL_CONFIG_ENV_MAP``). Empty without Hermes."""
    categories: Mapping[str, str] = field(default_factory=dict)
    terminal: Mapping[str, str] = field(default_factory=dict)


def env_name_valid(name: str) -> bool:
    return bool(name) and (name[0].isalpha() or name[0] == "_") and all(c.isalnum() or c == "_" for c in name)


def env_finding(name: str, value: str, context: EnvContext, unlocked: Iterable[str] = ()) -> Optional[Finding]:
    """The finding for one name the profile's .env sets to a non-empty ``value`` (never shown), or None.

    Locked: :data:`ENV_LOCKED`, every name Hermes files under ``messaging`` and every name of :data:`PLATFORM_ENV` (a
    platform adapter's credentials and settings: a bot of the profile's own), and ``TERMINAL_ENV`` other than
    ``local`` (``terminal.backend``).
    Allowed: what Hermes files under ``provider`` (model providers' credentials and endpoints), and the other
    ``TERMINAL_*`` names as their ``terminal:`` key is classified (``TERMINAL_CWD``: config.yaml's value, which the
    plugin writes, wins). Everything else is not classified; ``env:<NAME>`` in ``unlocked`` allows it."""
    path = ENV_PREFIX + name
    if name in ENV_LOCKED:
        return Finding(path, LOCKED, f"its .env sets {name}: {ENV_LOCKED[name]}")
    category = str(context.categories.get(name) or "")
    if category == ENV_MESSAGING or name in PLATFORM_ENV:
        return Finding(path, LOCKED, f"its .env sets {name}, a platform adapter's setting or credential: a bot of "
                                     "the profile's own would follow this profile's command rules")
    key = context.terminal.get(name)
    if key == "backend" or name == "TERMINAL_ENV":
        return None if _text(value) == "local" else Finding(
            path, LOCKED, f"its .env sets {name} to another backend than local: the member profile's terminal "
                          "backend must be local (gateway/cwd_placeholder.py:15-37)")
    if key == "cwd":
        return None                    # config.yaml's terminal.cwd wins (tools/terminal_scope.py:205-212)
    if key and classify(f"terminal.{key}") == ALLOWED:
        return None
    if category == ENV_PROVIDER:
        return None
    if any(str(e).strip() == path for e in unlocked):
        return None
    return Finding(path, UNCLASSIFIED, f"its .env sets {name}, which is not on the list of names a member "
                                       f"profile's .env may carry; you may allow it (member_profile_keys: {path})")


def env_findings(values: Mapping[str, str], *, context: EnvContext = EnvContext(),
                 unlocked: Iterable[str] = ()) -> list[Finding]:
    """Every finding for the names a profile's .env sets to a non-empty value (``values``: name -> value)."""
    entries = [e for e in unlocked if str(e).startswith(ENV_PREFIX)]
    found = [env_finding(name, value, context, entries) for name, value in values.items()
             if str(value or "").strip()]
    return sorted(f for f in found if f is not None)


# ── ${VAR} references in values ──────────────────────────────────────────────────────────────────────

# Hermes replaces ``${VAR}`` and ``${env:VAR}`` in every string value of config.yaml when it loads the file, from the
# profile's .env in a routed turn (``hermes_cli/config.py:_expand_env_vars``, ``_env_ref_lookup``). A value the check
# reads as written is then not the value Hermes uses: a refused setting can hide behind one, and free text (a system
# prompt, a personality) can carry a credential of the .env to the model, which may repeat it to a member.
ENV_REF = re.compile(r"\$\{[^}]+\}")
# Where a reference is what operators write and its value never reaches a turn's text: the whole value of a
# provider's key or address, and any header sent to a provider, in the entry of a provider or of a route to one. By the
# place, not by the name alone: a key ``api_key`` in a mapping at any other key is part of that key's value, and one in
# ``extra_headers`` is a header. A header is an entry of that mapping: an item of a list there has no name and is none.
ENV_REF_FIELDS = frozenset({"api_key", "base_url"})
ENV_REF_HEADERS = "extra_headers"
# The entries: Hermes' own two lists (``hermes_cli/config_secret_refs.py:_credential_blocks``,
# ``gateway/session_policy_credentials.py:_route_owner``, main d59eeca537cb, the first one the same on 0.23.2), an entry of
# ``custom_providers`` and of the fallbacks also as the one mapping there, the blocks of its own speech providers and live
# engines, and ``image_gen.<provider>``. ``*`` is a name in a mapping, :data:`ITEM` an item of a list, and neither is the
# other: the lists are the four Hermes reads entries from (``fallback_config.py:_fallback_candidates``,
# ``config_providers.py:get_compatible_custom_providers``, ``agent/auxiliary_client.py:_try_configured_fallback_chain``).
ITEM = "[]"
PROVIDER_ENTRIES: tuple[Path_, ...] = tuple(split(path) for path in (
    "model model.aliases.* model_aliases.* providers.* custom_providers custom_providers.[] fallback_providers "
    "fallback_providers.[] fallback_model fallback_model.[] delegation auxiliary.* auxiliary.*.fallback_chain.[] image_gen.* "
    "video_gen.* voice.gpt_live voice.grok_live voice.gemini_live voice.elevenlabs_live "
    + _under("stt", " ".join(sorted(STT_PROVIDERS))) + " " + _under("tts", " ".join(sorted(TTS_PROVIDERS)))).split())
# What stands beside the entries in each section that maps names to them: the keys Hermes reads as one value or a list
# there, so no entry, nor is anything below them (main d59eeca537cb, the same on 1.1.2, 1.0.5 and 0.23.2; ``image_gen`` and
# ``video_gen`` have no defaults: ``tools/tool_backend_helpers.py:selection_config_keys``,
# ``tools/image_generation_tool.py:_read_image_gen_key``, ``agent/tool_executor.py:_image_generate_parallel_limit``). One a
# newer Hermes adds is known by its default, where it has one.
BESIDE_THE_ENTRIES: Mapping[Path_, frozenset[str]] = {split(section): frozenset(keys.split()) for section, keys in {
    "auxiliary": "free_only openrouter_model stream_only_base_urls transient_retries",
    "image_gen": "backend cloud_provider max_parallel_requests model provider use_gateway",
    "video_gen": "backend cloud_provider model provider use_gateway",
    "providers": "", "model.aliases": "", "model_aliases": "",      # each name there is an entry's
}.items()}
Steps = tuple[Union[str, int], ...]       # a path that knows a key of a mapping (text) from an item of a list (its index)


def _provider_entry_at(path: Steps, defaults: Optional[Mapping[str, Any]]) -> bool:
    """Whether Hermes reads the node ``path`` as the entry of a provider, or of a route to one (:data:`PROVIDER_ENTRIES`).
    Not, where a name in it is that of a key that holds one value or a list: one of :data:`BESIDE_THE_ENTRIES`, whatever
    ``defaults`` say, or one that does by them."""
    def is_step(entry: Path_, place: int) -> bool:
        part, step = entry[place], path[place]
        if part == ITEM or isinstance(step, int):
            return part == ITEM and isinstance(step, int)
        return part == step or (part == "*" and step not in BESIDE_THE_ENTRIES[entry[:place]])

    if not any(len(entry) == len(path) and all(is_step(entry, place) for place in range(len(entry)))
               for entry in PROVIDER_ENTRIES):
        return False
    node: Any = defaults
    for place, step in enumerate(path):
        node = node.get(step) if isinstance(node, Mapping) else None
        # a whole section may have another default (``model``: a text), and so may what the entry stands in (a list of them)
        if place and node is not None and not isinstance(node, Mapping):
            return place == len(path) - 2
    return True


def env_ref_findings(config: Any, defaults: Optional[Mapping[str, Any]] = None) -> list[Finding]:
    """A finding for every string value of ``config`` that holds a ``${...}`` reference anywhere but in the entry of a
    provider (:data:`PROVIDER_ENTRIES`): there the whole value of its ``api_key`` or ``base_url`` may be one, and its
    ``extra_headers`` may hold one, as one text or in a header of a mapping of names to values. ``defaults``: the running
    Hermes' own. Never shows the value."""
    out: list[Finding] = []

    def may_hold_one(path: Steps, value: str) -> bool:
        if not path or isinstance(path[-1], int):         # an item of a list is no key, address or header
            return False
        # the headers first, all of them as one value or one by its name: a header may be called ``api_key``, ``base_url`` or
        # ``extra_headers`` too, and is not that field of the entry then
        if any(path[-size:][:1] == (ENV_REF_HEADERS,) and _provider_entry_at(path[:-size], defaults) for size in (1, 2)):
            return True
        whole = path[-1] in ENV_REF_FIELDS and bool(ENV_REF.fullmatch(value.strip()))
        return whole and _provider_entry_at(path[:-1], defaults)

    def walk(path: Steps, value: Any) -> None:
        if isinstance(value, dict):
            for key, item in value.items():
                walk(path + (str(key),), item)
        elif isinstance(value, list):
            for index, item in enumerate(value):
                walk(path + (index,), item)
        elif isinstance(value, str) and ENV_REF.search(value) and not may_hold_one(path, value):
            keys = tuple(map(str, path))
            out.append(Finding(dotted(keys), LOCKED,
                               f"{dotted(keys)} holds a ${{...}} reference: Hermes replaces it with a value of the "
                               "profile's .env or environment when it loads the file, so the check cannot see the "
                               "value it uses, and text that reaches a member's turn could carry a credential (only "
                               "a provider's api_key or base_url, in that provider's entry, may be one reference as "
                               "a whole, and its extra_headers may hold one, as one text or in a header of a mapping "
                               "of names to values)", keys))

    walk((), config)
    return out


def why(path: str, kind: str, *, keys: Path_ = (), platforms: Iterable[str] = ()) -> str:
    """The reason for a finding at ``path`` (``keys``: its keys, :attr:`Finding.keys`) from the rules alone, without its
    value: for a view whose values must not be shown (the configuration as Hermes loads it, ``${...}`` expanded)."""
    parts = tuple(keys) or split(path)
    if parts in REQUIRED_VALUES:
        return f"{path} does not hold the value the plugin writes: {REQUIRED_VALUES[parts].why}"
    if kind == UNCLASSIFIED:
        return f"{path} is not on the list of settings a member profile may carry"
    rule = rules_for(platforms).best(parts)
    return f"{path} is set to a value the check refuses: {rule.why}" if rule is not None \
        else f"{path} holds a value the check refuses"


# ── findings ─────────────────────────────────────────────────────────────────────────────────────────

@dataclass(frozen=True, order=True)
class Finding:
    path: str
    kind: str              # locked | required | unclassified
    text: str = field(compare=False)
    keys: Path_ = field(default=(), compare=False)     # the path's keys, of every finding in config.yaml

    @property
    def unlockable(self) -> bool:
        """Whether an entry of ``member_profile_keys`` can be offered that opens it: a path that is not classified, that an
        entry can name (:func:`expressible`) and that is shown whole (:func:`dotted`), or a name of the .env (no keys)."""
        return self.kind == UNCLASSIFIED and expressible(self.keys) \
            and (not self.keys or self.path == ".".join(self.keys))


def _shown(value: Any) -> str:
    """A value in a finding: short scalars and lists of names as they are; anything else only by its kind (a
    provider entry can hold a key)."""
    if isinstance(value, list) and all(isinstance(v, (str, int, bool)) for v in value) and len(str(value)) <= 120:
        return "[" + ", ".join(map(str, value)) + "]"
    if isinstance(value, (bool, int, float)) or value is None:
        return repr(value)
    if isinstance(value, str):
        return repr(value) if len(value) <= 120 else repr(value[:117] + "...")
    return f"a {type(value).__name__}"


def _unlocked(path: Path_, entries: list[Path_]) -> bool:
    return any(path[:len(e)] == e for e in entries)


def _as_absent(path: Path_, value: Any, defaults: Optional[Mapping[str, Any]]) -> bool:
    """Whether the empty ``value`` at ``path``, a deliberately unclassified key, is what Hermes does without the key, by
    its own merge of a profile's file over ``defaults`` (its ``DEFAULT_CONFIG``; ``hermes_cli/config.py:_deep_merge``):
    null or ``{}`` over a block of defaults leaves the block standing, and where Hermes has no default, or an empty one,
    nothing is set either way. Any other empty value takes the place of the default (``security.redact_secrets: ""``
    is falsy where the default is true). Not, where Hermes cannot say its defaults (None), nor at :data:`SET_WHEN_EMPTY`.

    ``path`` can lead below the key the operator has (into a mapping the file holds there). That is looked at key by key
    only where the default is a block of settings: at a key with another default, or with none, the mapping is itself the
    value, set and not empty whatever its keys hold."""
    node: Any = defaults
    if node is None or path in SET_WHEN_EMPTY:
        return False
    itself = path == _known_key(path)
    for size, key in enumerate(path, 1):
        if not isinstance(node, Mapping):
            return itself
        if key not in node:
            return itself or (size == len(path) and bool(node))
        node = node[key]
    if isinstance(node, Mapping) and node:
        return value is None or value == {}
    return empty(node)


def _names(names: list[str]) -> str:
    return ", ".join(names[:5]) + (f" and {len(names) - 5} more" if len(names) > 5 else "")


def _at_least(path: Path_, value: Any, spec: Required, context: Context, present: bool) -> Optional[Finding]:
    """The finding for a list that must hold at least the names ``context`` gives (``agent.disabled_toolsets``),
    or None. A YAML list only: the plugin adds its entries to nothing else and does not rewrite a text (Hermes reads
    a text as a single name, or as a list when it holds a list literal, ``agent/skill_utils.py:
    parse_config_string_list``; ``hermes config set`` stores a list that way)."""
    name = dotted(path)
    wanted = context.toolsets_off if spec.value is TOOLSETS_OFF else spec.value
    if wanted is None:
        return Finding(name, REQUIRED, f"{name} cannot be checked: which toolsets Hermes could give a member's "
                                       "Discord turn cannot be known", path)
    if present and value is not None and not isinstance(value, list):
        return Finding(name, REQUIRED, f"{name} is {_shown(value)}, not a YAML list: the plugin adds its entries to a "
                                       "YAML list only; write it as a list in config.yaml, then apply", path)
    have = {str(v).strip() for v in value} if isinstance(value, list) else set()
    missing = sorted(set(wanted) - have)
    if not missing:
        return None
    state = "lacks" if present else "is not set; it needs"
    return Finding(name, REQUIRED, f"{name} {state} {_names(missing)}: {spec.why}; apply adds "
                                   f"{'it' if len(missing) == 1 else 'them'}", path)


def _same(value: Any, wanted: Any, as_set: bool) -> bool:
    if as_set:
        return isinstance(value, list) and sorted(str(v) for v in value) == sorted(str(v) for v in wanted) \
            and len(set(map(str, value))) == len(value)
    if isinstance(wanted, bool) or isinstance(value, bool):
        return value is wanted
    return value == wanted


def disabled_plugins(config: Any) -> frozenset[str]:
    """The names ``config``'s ``plugins.disabled`` holds, as Hermes compares them: a YAML list only, its text entries
    exactly as written (``hermes_cli/plugins_discovery.py:_get_disabled_plugins``, ``hermes_cli/plugin_identity.py:
    plugin_listed``; ``"google "`` disables no plugin named ``google``)."""
    section = config.get("plugins") if isinstance(config, Mapping) else None
    value = section.get("disabled") if isinstance(section, Mapping) else None
    return frozenset(v for v in value if isinstance(v, str)) if isinstance(value, list) else frozenset()


def findings(config: Mapping[str, Any], *, context: Context = Context(),
             unlocked: Iterable[str] = ()) -> list[Finding]:
    """Every way ``config`` (plain data) is not a member profile's configuration, sorted by path.

    ``unlocked``: the operator's additional paths (``member_profile_keys``); each lets the paths at and below it
    that are not classified through, never a locked or required one, nor a value a rule refuses. A ``${...}``
    reference outside a provider's key or address is a finding too (:func:`env_ref_findings`)."""
    if isinstance(config, Mapping):
        context = replace(context, plugins_disabled=disabled_plugins(config))
    rules = rules_for(context.platforms)
    entries = [split(e) for e in unlocked
               if not str(e).startswith(ENV_PREFIX) and unlock_problem(e, platforms=context.platforms) is None]
    out: list[Finding] = []
    seen_required: set[Path_] = set()

    def look_at(rule: Rule, path: Path_, value: Any) -> None:
        why = rule.refuse(path, value, context) if rule.refuse is not None else None
        if why:
            text = f"{dotted(path)} {why}" if why.startswith(("is ", "has ", "names ")) \
                else f"{dotted(path)} is {_shown(value)}: {why}"
            out.append(Finding(dotted(path), LOCKED, text, path))

    def visit(path: Path_, value: Any) -> None:
        if path == INHERITS[:1] and not asked_for(INHERITS, REQUIRED_VALUES[INHERITS], context.defaults):
            return                      # a Hermes without that setting: the block passes whole
        if path in REQUIRED_VALUES:
            seen_required.add(path)
            spec = REQUIRED_VALUES[path]
            if spec.at_least:
                found = _at_least(path, value, spec, context, True)
                if found is not None:
                    out.append(found)
                return
            wanted = context.workspace if spec.value is WORKSPACE else spec.value
            if wanted is None or not _same(value, wanted, spec.as_set):
                out.append(Finding(dotted(path), REQUIRED,
                                   f"{dotted(path)} is {_shown(value)}, not {_shown(wanted)}: {spec.why}"
                                   + _set_by(path, spec, context.defaults), path))
            return
        rule = rules.best(path)
        if rule is None and rules.may_be_a_platform_block(path, value):
            out.append(Finding(dotted(path), LOCKED, f"{dotted(path)} holds settings: Hermes reads gateway.<name> as "
                               "the block of the platform of that name for any platform a plugin registers, also one "
                               f"the check does not know, and {_PLATFORM_BLOCK_WHY}", path))
            return
        # A mapping is a block of settings, read key by key, except below a locked rule where Hermes reads one value
        # (a switch, a text, a number, a list): there it is that value, read whole like a list (``Rule.blocks``).
        if isinstance(value, dict) and value and (rule is None or rule.cls != LOCKED or rule.reads_block_at(path)):
            before = len(out)
            for key, item in value.items():
                visit(path + (plain_key(key),), item)          # a key that is no text stays marked (NotText)
            if len(out) == before and rule is not None and rule.refuse is not None and not rule.refuse_empty:
                look_at(rule, path, value)      # nothing in it is a finding, but the mapping can be the value there
            return
        if rules.read_key_by_key(path, rule):
            if value is not None and value != {}:
                out.append(Finding(dotted(path), LOCKED,
                                   f"{dotted(path)} is {_shown(value)}, no block of settings: Hermes puts any "
                                   "value but a block or null there in place of all of the block's defaults "
                                   "(hermes_cli/config.py:_deep_merge); only a block of settings or null passes, "
                                   "whatever the operator allows", path))
            return
        if rule is None:
            if _unlocked(path, entries) or (empty(value) and _known(path) is not None
                                            and _as_absent(path, value, context.defaults)):
                return
            reason = _known(path)
            out.append(Finding(dotted(path), UNCLASSIFIED,
                               f"{dotted(path)} is not on the list of settings a member profile may carry"
                               + (f": {reason}" if reason else "")
                               + (" (set to an empty value, which Hermes can put in place of the key's default)"
                                  if empty(value) else "")
                               + ("; no entry of member_profile_keys names it (a key in it holds a dot, is empty or *, "
                                  "starts or ends with a space, or reads as a variable of the .env): remove it"
                                  if not expressible(path) else "; you may allow it (member_profile_keys)" if reason
                                  else ""), path))
            return
        if rule.cls == LOCKED:
            if not rule.ok(value):
                how = (" to a mapping, which Hermes reads as one value there, not as a block of settings"
                       if isinstance(value, dict) else "")
                out.append(Finding(dotted(path), LOCKED, f"{dotted(path)} is set{how}: {rule.why}", path))
            return
        if rule.refuse is not None and (rule.refuse_empty or not empty(value)):
            look_at(rule, path, value)

    if not isinstance(config, Mapping):
        return [Finding("", REQUIRED, "the configuration is not a mapping")]
    for key, item in config.items():
        visit((str(key),), item)
    # A ${...} reference is locked; where the path is not classified as well, the locked reason is the one that
    # counts (an entry for the path would not open it), so that is the finding. One key of the file is one path of keys:
    # the text of another can be the same (:func:`dotted`).
    refs = env_ref_findings(config, context.defaults)
    referenced = {f.keys for f in refs}
    out = [f for f in out if not (f.kind == UNCLASSIFIED and f.keys in referenced)]
    seen = {f.keys for f in out}
    out += [f for f in refs if f.keys not in seen]
    for path, spec in REQUIRED_VALUES.items():
        if path not in seen_required and spec.at_least:
            found = _at_least(path, None, spec, context, False)
            if found is not None:
                out.append(replace(found, text=found.text + _in_the_way(config, path)))
        elif path not in seen_required and asked_for(path, spec, context.defaults):
            wanted = context.workspace if spec.value is WORKSPACE else spec.value
            out.append(Finding(dotted(path), REQUIRED,
                               f"{dotted(path)} is not set (the plugin sets it to {_shown(wanted)}): {spec.why}"
                               + _set_by(path, spec, context.defaults) + _in_the_way(config, path), path))
    return sorted(out)
