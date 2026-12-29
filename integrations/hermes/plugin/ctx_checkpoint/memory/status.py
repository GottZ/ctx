"""Connection test, outcome of the latest checkpoint and the MCP status of ctx_checkpoint.

Shared by the provider (``hermes memory status``, the setup forms, the outcome of every
checkpoint, the checkpoint head its system prompt block names) and the CLI (``hermes
ctx_checkpoint status``), so both surfaces print the same report. Stdlib only at import
time — ``cli.py`` imports it during argparse setup; Hermes' own modules are imported where
they are used.
"""

from __future__ import annotations

import ipaddress
import json
import logging
import os
import re
import tempfile
import threading
import time
from collections.abc import Callable, Iterable, Iterator, Mapping
from contextlib import contextmanager
from dataclasses import dataclass
from datetime import datetime, timezone
from pathlib import Path
from typing import Any
from urllib.parse import unquote, urlsplit

try:
    import fcntl
except ImportError:  # Windows: writers are serialized within one process only
    fcntl = None  # type: ignore[assignment]

from .config import (
    FACT_STATE_DIR,
    _as_bool,
    ctx_config_path,
    load_ctx_config,
    overlay_from_umbrella,
    shorten,
    umbrella_section,
)
from .mcp_client import CALLED_TOOLS, colliding_servers, collision_text, mcp_tool_name, server_name_error

logger = logging.getLogger(__name__)

# The outcome of the latest checkpoint of a profile, in ``$HERMES_HOME/ctx_state/``. Not a
# ``*.json`` name on purpose: ``digest.prune_state_dir`` removes ``*.json`` files untouched for
# ``state_retention_days``, and the status must still name the last checkpoint of a profile
# that compacted nothing for longer than that.
STATUS_FILE = "checkpoint-status.state"
# The checkpoint head of each root session and binding (``heads``), so the system prompt block names it in
# every process of the profile (gateway messages, a restart, a resumed session), and the head the prompt
# Hermes built last for a root named (``prompt_heads``). A file of its own beside the outcome file: it is
# written under the lock only, so no write built from an earlier read puts older heads back. Up to 0.21.0
# both stood in the outcome file, one head per root; a process of such a version may run on beside this one
# (a gateway that has not restarted since the update), so what stands there is carried on for it as it is and
# read together with this file (:func:`read_state`). Bounded to the ones recorded last: a session older than
# that shows the pointer again after its next successful checkpoint.
HEADS_FILE = "checkpoint-heads.state"
KNOWN_HEADS_MAX = 512
# Writers of one profile (gateway sessions, a CLI session, threads of one process) take an
# exclusive lock on this file around reading ``last_failure`` and replacing the outcome file,
# so a success does not put back a failure older than one saved in between. A writer waits at
# most STATE_LOCK_WAIT_S and then writes its outcome unserialized (the checkpoint must not hang on it)
# and leaves the heads as they are.
STATE_LOCK_FILE = "checkpoint-status.lock"
STATE_LOCK_WAIT_S = 2.0
_PROCESS_STATE_LOCK = threading.Lock()
_BLOCK_ID_RE = re.compile(r"[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[1-8][0-9a-fA-F]{3}-[89abAB][0-9a-fA-F]{3}-[0-9a-fA-F]{12}")
# Error texts in the outcome file, the status and the user warning are cut to this length
# (after redaction): long enough for the ctx error text, short enough for one notice.
ERROR_MAX_CHARS = 300
# Connect timeout of one connection test. A form save or `hermes memory status` waits for it, so
# it is shorter than Hermes' own `hermes mcp test` (the entry's connect_timeout, 30 s by
# default); an entry that sets a longer connect_timeout keeps its own. Hermes adds 10 s for the
# tool listing.
CONNECTION_TEST_TIMEOUT_S = 15.0
# MCP tools of the ctx server that every checkpoint calls (head lookup, head read, store).
CHECKPOINT_TOOLS = ("search", "get", "store")
# What to do about an entry whose name the plugin does not use (``mcp_client.server_name_error``). Setup and the forms
# do not change the name; it is set in config.yaml.
RENAME_ENTRY = "rename the entry in mcp_servers and set memory.ctx_checkpoint.mcp_server to its new name"
# Plain http is fine on this computer and in the local network, not across the internet.
_LOCAL_NETWORKS = tuple(
    ipaddress.ip_network(net)
    for net in (
        "127.0.0.0/8",
        "10.0.0.0/8",
        "172.16.0.0/12",
        "192.168.0.0/16",
        "169.254.0.0/16",
        "::1/128",
        "fc00::/7",
        "fe80::/10",
    )
)
_LOCAL_NAME_SUFFIXES = (".localhost", ".local", ".internal", ".lan", ".home.arpa")
# Setup stores the ctx key in Hermes' .env under this name and references it from the MCP server
# entry; the REST transport signs in with the key under REST_API_KEY_ENV.
SETUP_API_KEY_ENV = "CTX_API_KEY"
REST_API_KEY_ENV = "CTX_KEY"
# The headers ctx reads a key from (docs/mcp.md), and the ``${VAR}`` / ``${env:VAR}`` references
# Hermes expands in config.yaml values (``hermes_cli.config``); other sources stay unresolved.
_KEY_HEADERS = ("authorization", "x-context-key")
_ENV_REFERENCE_RE = re.compile(r"\$\{\s*(?:env:\s*)?([A-Za-z_][A-Za-z0-9_]*)\s*\}")
_AUTH_SCHEME_PREFIX_RE = re.compile(r"^(?:bearer|basic|token)\s+", re.IGNORECASE)


# -- The ctx keys of a profile (redaction only) ------------------------------------------


def env_value(name: str) -> str:
    """Scope-aware environment or .env value (the host's own lookup), ``""`` if unset."""
    try:
        from hermes_cli.config import get_env_value

        return get_env_value(name) or ""
    except Exception:
        return ""


def _expand_references(raw: str) -> str | None:
    """``raw`` with every ``${VAR}`` / ``${env:VAR}`` resolved; ``None`` when one does not resolve
    or another source (``${vault:…}``) remains."""
    missing: list[str] = []

    def expand(match: re.Match) -> str:
        value = env_value(match.group(1))
        if not value:
            missing.append(match.group(1))
        return value

    value = _ENV_REFERENCE_RE.sub(expand, raw)
    return None if missing or "${" in value else value


def entry_keys(entry: Any) -> list[str]:
    """The key values an MCP server entry signs in with: its ``Authorization`` / ``X-Context-Key``
    headers, references resolved through the host's own lookup (``.env`` included), the auth
    scheme dropped. A header with a reference that does not resolve is skipped; an entry that signs
    in with ``auth`` (OAuth) or runs a command has no key here."""
    headers = entry.get("headers") if isinstance(entry, dict) else None
    keys: list[str] = []
    for header, raw in headers.items() if isinstance(headers, dict) else ():
        if str(header).strip().lower() not in _KEY_HEADERS or not isinstance(raw, str):
            continue
        value = _expand_references(raw)
        if value is None:
            continue
        value = _AUTH_SCHEME_PREFIX_RE.sub("", value.strip()).strip()
        if value:
            keys.append(value)
    return keys


def _server_entry(config: Any, name: str) -> Any:
    servers = config.get("mcp_servers") if isinstance(config, dict) else None
    return servers.get(name) if isinstance(servers, dict) else None


def _user_config() -> Any:
    from hermes_cli.config import read_user_config_raw

    return read_user_config_raw()


def _loaded_config() -> Any:
    from hermes_cli.config import load_config

    return load_config()


def profile_ctx_keys(name: str) -> tuple[str, ...]:
    """The ctx keys of this profile, for redaction only — the one resolution the provider binds and
    status, connection test and CLI redact with (#308): the keys of ``mcp_servers.<name>`` — as
    written (references resolved here, ``.env`` included) and as Hermes loads it (expanded, with a
    managed overlay) — and the :data:`SETUP_API_KEY_ENV` setup stores. The REST transport adds its
    own :data:`REST_API_KEY_ENV`. Reads config.yaml and .env, never the network; never raises."""
    keys: list[str] = []
    for read in (_user_config, _loaded_config):
        try:
            keys.extend(entry_keys(_server_entry(read(), name)))
        except Exception:
            logger.debug("ctx_checkpoint: the key of mcp_servers.%s was not resolved for redaction", name)
    from .checkpoint import bound_secret_values

    return bound_secret_values([*keys, env_value(SETUP_API_KEY_ENV)])


# -- Connection test ---------------------------------------------------------------------


def host_probe(name: str, entry: dict[str, Any], timeout: float) -> list[str]:
    """Hermes' own MCP connection test, the one behind ``hermes mcp test`` and the MCP page of
    Desktop and dashboard: connect to the server entry, list its tools, disconnect.

    ``entry`` may carry ``${VAR}`` templates (Hermes resolves them from the profile's ``.env``).
    Returns the tool names; raises on any failure, ``ImportError`` on a Hermes without it or with
    a different signature (the function is not a public plugin API).
    """
    import inspect

    from hermes_cli.mcp_config import _probe_single_server

    try:
        parameters = inspect.signature(_probe_single_server).parameters
    except (TypeError, ValueError) as exc:
        raise ImportError(f"_probe_single_server is not inspectable: {exc}") from exc
    if "connect_timeout" not in parameters:
        raise ImportError("_probe_single_server takes no connect_timeout on this Hermes")
    return [str(tool) for tool, _description in _probe_single_server(name, dict(entry), connect_timeout=timeout)]


# The function the plugin tests a connection with (test seam: replaced by a fake in the suites).
probe_server: Callable[[str, dict[str, Any], float], list[str]] = host_probe


@dataclass(frozen=True)
class ConnectionTest:
    """``ok`` is ``None`` when this Hermes cannot run the test; ``detail`` holds no secret."""

    ok: bool | None
    detail: str
    tools: int = 0


def _leaf_error(exc: BaseException) -> BaseException:
    # anyio task groups wrap the transport error; the leaf says what went wrong.
    while isinstance(exc, BaseExceptionGroup) and exc.exceptions:
        exc = exc.exceptions[0]
    return exc


def redact_error(error: Any, secrets: Iterable[str] = ()) -> str:
    """One line of error text without secrets: the given secrets, then the checkpoint redaction
    (Hermes' ``redact_sensitive_text`` plus the key/value, auth-header and bearer rules), cut to
    :data:`ERROR_MAX_CHARS`. Never raises; on a redaction failure the text is withheld."""
    if isinstance(error, BaseException):
        leaf = _leaf_error(error)
        text = str(leaf) or type(leaf).__name__
    else:
        text = str(error or "")
    try:
        secrets = tuple(secrets)
        for secret in secrets:
            if secret and len(secret) >= 4:
                text = text.replace(secret, "***")
        from .checkpoint import redact_error_text

        text = redact_error_text(text, secrets)
    except Exception:
        return "(details withheld: redaction failed)"
    return shorten(text, ERROR_MAX_CHARS)


def display_url(url: Any) -> str:
    """The URL without user info, query and fragment (they can carry credentials): scheme, host,
    port and path. A URL that starts with a ``${VAR}`` template keeps the template and loses its
    query, its fragment and any user info after ``://``. Never the text of a URL it cannot take
    apart — no ``scheme://host`` (``user:pass@host/mcp``, ``host:8443/mcp``), an unreadable port or
    host, an ``@`` after the host (``https://user/x:pass@host``, ``https://user:12#pass@host``: a
    ``/``, ``?`` or ``#`` in the user info ends the host early, so where the user info ends is
    unclear) — those are :data:`UNREADABLE_URL` (#311)."""
    raw = str(url or "").strip()
    if not raw:
        return ""
    if raw.startswith("${"):
        head = raw.split("?", 1)[0].split("#", 1)[0]
        return UNREADABLE_URL if "@" in raw[len(head) :] else _display_template_url(head)
    try:
        parts = urlsplit(raw)
        host = parts.hostname or ""
        port = parts.port
    except ValueError:
        return UNREADABLE_URL
    if not (parts.scheme and parts.netloc and host) or "@" in f"{parts.path}{parts.query}{parts.fragment}":
        return UNREADABLE_URL
    if ":" in host:
        host = f"[{host}]"
    return f"{parts.scheme}://{host}{f':{port}' if port else ''}{parts.path}"


# What :func:`display_url` shows for a URL it cannot take apart.
UNREADABLE_URL = "(unreadable URL)"
# The connection test's error detail for such a URL with an ``@`` in it (see run_connection_test).
URL_DETAILS_WITHHELD = (
    "details withheld: the URL cannot be taken apart (write it as https://host/mcp; user info, if any, before the host)"
)


def _display_template_url(head: str) -> str:
    """:func:`display_url` of a URL that starts with a template, query and fragment already cut."""
    if "@" not in head:
        return head
    scheme, separator, rest = head.partition("://")
    authority, slash, path = rest.partition("/")
    if not separator or "@" in path:
        return UNREADABLE_URL
    return f"{scheme}://{authority.rsplit('@', 1)[1]}{slash}{path}"


def url_secret_parts(url: Any) -> tuple[str, ...]:
    """The parts of a configured URL that can carry a credential — user info (whole, user name and
    password, as written and percent-decoded), query and fragment — longest first, for masking where
    a text repeats them outside the URL (``nonnumeric port: '<password>@host'``). ``()`` for a URL
    without them or one that cannot be taken apart."""
    raw = str(url or "").strip()
    try:
        parts = urlsplit(raw)
        userinfo = parts.netloc.rpartition("@")[0]
        values = [userinfo, parts.username or "", parts.password or "", parts.query, parts.fragment]
    except ValueError:
        return ()
    values += [unquote(value) for value in values]
    return tuple(sorted({value for value in values if value}, key=lambda value: (-len(value), value)))


def _test_timeout(entry: dict[str, Any]) -> float:
    """:data:`CONNECTION_TEST_TIMEOUT_S`, or the entry's own longer ``connect_timeout``."""
    try:
        own = float(entry.get("connect_timeout") or 0)
    except (TypeError, ValueError):
        own = 0.0
    return max(CONNECTION_TEST_TIMEOUT_S, own)


def run_connection_test(
    name: str, entry: dict[str, Any], *, secrets: Iterable[str] = (), servers: dict[str, Any] | None = None
) -> ConnectionTest:
    """Test one ctx MCP server entry; never raises. ``servers``: the ``mcp_servers`` entries of the
    profile, for the check that no other entry gets the same tool names. A probe error is redacted
    with ``secrets`` and the keys of ``entry`` itself (:func:`entry_keys`), so the key of the entry
    under test is masked whatever the caller passed (#308)."""
    url = entry.get("url")
    # A probe error can repeat the URL or parts of it (Hermes quotes a URL it refuses): its user info,
    # query and fragment are masked like a key (#311).
    secrets = (*secrets, *entry_keys(entry), *url_secret_parts(url))
    timeout = _test_timeout(entry)
    where = f"mcp_servers.{name}"
    others = colliding_servers(name, servers)
    if others:
        return ConnectionTest(False, f"connection test of {where}: {collision_text(name, others)}")
    if url:
        where += f" ({display_url(url)})"
    try:
        tools = probe_server(name, entry, timeout)
    except ImportError:
        return ConnectionTest(None, f"{where}: this Hermes has no MCP connection test; try `hermes mcp test {name}`")
    except Exception as exc:
        if url and "@" in str(url) and display_url(url) == UNREADABLE_URL:
            # Where its user info ends is unclear, so no part of the error text is known to be free of it.
            return ConnectionTest(False, f"connection test of {where} failed: {URL_DETAILS_WITHHELD}")
        return ConnectionTest(False, f"connection test of {where} failed: {redact_error(exc, secrets)}")
    missing = [tool for tool in CHECKPOINT_TOOLS if tool not in tools]
    if missing:
        return ConnectionTest(
            False,
            f"connection test of {where}: the server answered without the ctx tools {', '.join(missing)}; "
            "the URL must be the /mcp endpoint of a ctx server",
            len(tools),
        )
    detail = f"{where} answered with {len(tools)} tools"
    names = [mcp_tool_name(name, tool) for tool in CHECKPOINT_TOOLS]
    if names != [f"mcp__{name}__{tool}" for tool in CHECKPOINT_TOOLS]:
        detail += f"; Hermes names them {', '.join(names)}"  # the entry name is rewritten (#297)
    return ConnectionTest(True, detail, len(tools))


def insecure_http(url: Any) -> bool:
    """``http://`` to a host outside this computer and the local network."""
    try:
        parts = urlsplit(str(url or "").strip())
        host = (parts.hostname or "").lower()
    except ValueError:
        return False
    if parts.scheme.lower() != "http" or not host:
        return False
    if host == "localhost" or host.endswith(_LOCAL_NAME_SUFFIXES) or ("." not in host and ":" not in host):
        return False  # a name of this machine or the local network (a single label: docker, LAN)
    try:
        address = ipaddress.ip_address(host)
    except ValueError:
        return True  # a public DNS name
    return not any(address in network for network in _LOCAL_NETWORKS)


def http_warning(url: Any) -> str:
    return (
        f"{display_url(url)} uses http:// to a host outside this computer and your local network: the ctx key "
        "and your conversations travel unencrypted. Use https://."
    )


# -- Operating mode ----------------------------------------------------------------------


def checkpoint_required(config: Any) -> bool:
    """``compression.checkpoint_required`` of a loaded Hermes config (Hermes' default: off)."""
    compression = config.get("compression") if isinstance(config, dict) else None
    return isinstance(compression, dict) and _as_bool(compression.get("checkpoint_required"), False)


def mode_text(required: bool) -> str:
    if required:
        return (
            "required — Hermes compacts only after ctx confirmed the checkpoint; while ctx cannot be reached "
            "nothing is compacted (compression.checkpoint_required: true)"
        )
    return (
        "best effort — a failed checkpoint is reported and Hermes compacts anyway; gateway hygiene, /compress "
        "in a chat channel, sub-agents and the curator compact without a checkpoint "
        "(compression.checkpoint_required: false; Settings → Memory → ctx_checkpoint or "
        "`hermes memory setup ctx_checkpoint` turns it on)"
    )


def checkpoint_mode_warning(
    engine_config: dict[str, Any], section: dict[str, Any], hermes_home: str, required: bool
) -> str:
    """The warning for ``checkpoint_mode: off`` (it turns the provider to checkpoint API v1), or ``""``."""
    if str(engine_config.get("checkpoint_mode") or "") != "off":
        return ""
    source = (
        "memory.ctx_checkpoint in config.yaml" if "checkpoint_mode" in section else str(ctx_config_path(hermes_home))
    )
    text = (
        f"ctx_checkpoint: checkpoint_mode: off (from {source}) switches the checkpoint off: the provider reports "
        "checkpoint API v1 and saves no conversation before compaction."
    )
    if required:
        return text + (
            " compression.checkpoint_required is on, so Hermes refuses every compaction; remove checkpoint_mode "
            "or set it to best_effort."
        )
    return text + " Remove checkpoint_mode or set it to best_effort to save checkpoints again."


def checkpoint_chain_warning(
    engine_config: dict[str, Any], section: dict[str, Any], hermes_home: str, required: bool
) -> str:
    """The warning for ``checkpoint_chain: false`` (no transcript chain is written), or ``""``."""
    if engine_config.get("checkpoint_chain", True) is not False:
        return ""
    source = (
        "memory.ctx_checkpoint in config.yaml" if "checkpoint_chain" in section else str(ctx_config_path(hermes_home))
    )
    text = (
        f"ctx_checkpoint: checkpoint_chain: false (from {source}) writes no transcript chain: no compaction saves "
        "the conversation's wording to ctx (facts of the memory features are not a transcript checkpoint)."
    )
    if required:
        return text + (
            " compression.checkpoint_required is on, so Hermes refuses every compaction; remove checkpoint_chain "
            "or set it to true."
        )
    return text + " Remove checkpoint_chain or set it to true to save checkpoints again."


def setting_warnings(
    engine_config: dict[str, Any], section: dict[str, Any], hermes_home: str, required: bool
) -> list[str]:
    """The warnings for settings that switch the checkpoint off (session start and status)."""
    texts = (
        checkpoint_mode_warning(engine_config, section, hermes_home, required),
        checkpoint_chain_warning(engine_config, section, hermes_home, required),
    )
    return [text for text in texts if text]


# -- Outcome of the latest checkpoint ----------------------------------------------------


def status_path(hermes_home: str) -> Path:
    return Path(hermes_home) / FACT_STATE_DIR / STATUS_FILE


def heads_path(hermes_home: str) -> Path:
    return Path(hermes_home) / FACT_STATE_DIR / HEADS_FILE


def _read_object(path: Path) -> dict[str, Any]:
    try:
        raw = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return {}
    return raw if isinstance(raw, dict) else {}


def read_state(hermes_home: str) -> dict[str, Any]:
    """``last_checkpoint`` and ``last_failure`` of the outcome file, ``heads`` (:func:`_head_key`) and
    ``prompt_heads`` of :data:`HEADS_FILE` together with those an older version keeps in the outcome file:
    of two for the same root and binding the one ctx took later, of two prompts of a root the one built
    later. A head whose scope is known stays: an older version records none, so its head may be the one of a
    scope the key had before or has since (one that is the same block is the same head anyway)."""
    state, own = _read_object(status_path(hermes_home)), _read_object(heads_path(hermes_home))
    heads, prompts = _entries(own.get("heads")), _entries(own.get("prompt_heads"))
    for root, entry in _entries(state.get("heads")).items():
        slot = _head_key(root, str(entry.get("binding") or ""))
        if slot not in heads or (not heads[slot].get("scope") and _published_before(entry, heads[slot])):
            heads[slot] = entry
    for root, entry in _entries(state.get("prompt_heads")).items():
        if root not in prompts or prompts[root]["at"] < entry["at"]:
            prompts[root] = entry
    return {**state, "heads": heads, "prompt_heads": prompts}


def _entries(raw: Any) -> dict[str, dict[str, Any]]:
    """The entries of ``heads`` or ``prompt_heads`` that say when they were recorded (``at``)."""
    return {
        key: value
        for key, value in (raw.items() if isinstance(raw, dict) else ())
        if isinstance(value, dict) and isinstance(value.get("at"), (int, float))
    }


def checkpoint_outcome(
    *,
    required: bool,
    receipt: Any = None,
    error: Any = None,
    skipped: str = "",
    secrets: Iterable[str] = (),
    context: str = "",
) -> dict[str, Any]:
    """Time, mode, head id, part count and the redacted error of one checkpoint attempt;
    ``context`` names the session kind (``<platform>/<agent context>``)."""
    outcome: dict[str, Any] = {
        "at": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
        "mode": "required" if required else "best_effort",
        "context": context,
        "ok": False,
        "head_id": "",
        "parts": 0,
        "error": "",
        "skipped": "",
    }
    if error is not None:
        outcome["error"] = redact_error(error, secrets)
    elif receipt is not None:
        outcome.update(ok=True, head_id=str(receipt.head_id or ""), parts=len(receipt.part_ids or []))
    else:
        outcome["skipped"] = skipped
    return outcome


@contextmanager
def _state_lock(directory: Path, lock_file: str = STATE_LOCK_FILE) -> Iterator[bool]:
    """Exclusive lock of the outcome file's writers (see :data:`STATE_LOCK_FILE`; ``lock_file``: the
    lock of another set of files in *directory*, the access-group status files); never raises. Yields
    False when another writer held it past :data:`STATE_LOCK_WAIT_S`, True otherwise (also where the file
    system offers no lock: no writer can have it there)."""
    if fcntl is None:
        held = _PROCESS_STATE_LOCK.acquire(timeout=STATE_LOCK_WAIT_S)
        try:
            yield held
        finally:
            if held:
                _PROCESS_STATE_LOCK.release()
        return
    fd = -1
    busy = False
    try:
        directory.mkdir(parents=True, exist_ok=True)
        fd = os.open(str(directory / lock_file), os.O_RDWR | os.O_CREAT, 0o600)
        deadline = time.monotonic() + STATE_LOCK_WAIT_S
        while True:
            try:
                fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
                break
            except BlockingIOError:
                if time.monotonic() >= deadline:
                    logger.debug("ctx_checkpoint: outcome file lock busy; writing unserialized")
                    busy = True
                    break
                time.sleep(0.01)
    except OSError:
        logger.debug("ctx_checkpoint: outcome file lock unavailable", exc_info=True)
    try:
        yield not busy
    finally:
        if fd >= 0:
            os.close(fd)  # releases the lock


def record_checkpoint(
    hermes_home: str,
    outcome: dict[str, Any],
    *,
    root: str = "",
    head_id: str = "",
    binding: str = "",
    scope: str = "",
    published_from: float | None = None,
    published_at: float | None = None,
) -> None:
    """Replace the outcome file atomically (mode 0600): ``last_checkpoint`` is this outcome,
    ``last_failure`` the latest outcome with an error (kept when this one succeeded, so a session
    that keeps failing stays visible next to others that succeed). When the attempt wrote a chain, keep its
    head in :data:`HEADS_FILE`: ``head_id`` under ``root`` and ``binding``, with the ``scope`` it was written
    into (``""``: not known) and when ctx took it, between ``published_from`` and ``published_at`` (a head
    published before the one held for the same root and binding is not taken, :func:`_published_before`).
    Reading the previous state and the replacements run under :func:`_state_lock`; while another writer
    keeps the lock, the outcome is written and this head is not (the next checkpoint of the root records
    its own). Never raises: the checkpoint path must not depend on a writable state directory."""
    if not hermes_home:
        return
    path = status_path(hermes_home)
    record = {"head_id": head_id, "binding": binding, "scope": scope}
    record.update({"published_from": published_from, "published_at": published_at})
    try:
        with _state_lock(path.parent) as serialized:
            if head_id and not serialized:
                logger.info("ctx_checkpoint: head %s not recorded: another writer holds the outcome file", head_id)
            _replace_state(hermes_home, path, outcome, root=root, record=record if serialized else None)
    except Exception:
        logger.debug("ctx_checkpoint: outcome file not written: %s", path, exc_info=True)


def _head_key(root: str, binding: str) -> str:
    """Where ``heads`` keeps the head of ``root`` written through ``binding``."""
    return f"{binding}:{root}" if binding else root


def _published_before(held: Mapping[str, Any], record: Mapping[str, Any]) -> bool:
    """Whether ``record``'s head was published before the ``held`` one of the same root and binding.

    ctx took a head between the call that sent it (``published_from``) and its answer
    (``published_at``): two such spans that do not overlap give the order. Where they overlap, the
    answers may have come back in the other order than ctx wrote the heads; two different ids then mean
    that ctx made the later head block after the earlier one was gone, and its ids (UUIDv7) grow with
    the time a block was made. Without a time on either side (written before 0.20.0) nothing is known
    to be older."""
    at, held_at = record.get("published_at"), held.get("published_at")
    if not isinstance(at, (int, float)) or not isinstance(held_at, (int, float)):
        return False
    sent, held_sent = record.get("published_from") or at, held.get("published_from") or held_at
    one, other = str(record.get("head_id") or "").lower(), str(held.get("head_id") or "").lower()
    overlap = sent <= held_at and held_sent <= at
    if overlap and one != other and all(_BLOCK_ID_RE.fullmatch(head) and head[14] == "7" for head in (one, other)):
        return one < other
    return at < held_at


def _known_heads(heads: Mapping[str, Any], root: str, record: Mapping[str, Any]) -> dict[str, Any]:
    """``heads`` with the head of ``record`` kept for ``root`` and its binding when it names one, unless a
    later one is held for them; the :data:`KNOWN_HEADS_MAX` recorded last."""
    out = dict(heads)
    binding = str(record.get("binding") or "")
    slot = _head_key(root, binding)
    if root and record.get("head_id") and not (slot in out and _published_before(out[slot], record)):
        out[slot] = {
            "head_id": record["head_id"],
            "binding": binding,
            "at": time.time(),
            **{key: record[key] for key in ("scope", "published_from", "published_at") if record.get(key)},
        }
    return _latest(out)


def _latest(entries: dict[str, Any]) -> dict[str, Any]:
    """The :data:`KNOWN_HEADS_MAX` of ``entries`` recorded last."""
    if len(entries) <= KNOWN_HEADS_MAX:
        return entries
    keep = sorted(entries, key=lambda key: entries[key]["at"], reverse=True)[:KNOWN_HEADS_MAX]
    return {key: entries[key] for key in keep}


def known_head(hermes_home: str, root: str, *, binding: str = "", scope: str = "", placed: bool = False) -> str:
    """The checkpoint head id recorded for ``root`` through ``binding``; ``""`` when none, when it is not a
    block id, or when it was written into another scope than ``scope`` (both known): the profile's key was
    moved to another scope or tenant since, where that id does not resolve. ``placed``: also when the record
    names no scope (0.21.0 or older; :func:`unplaced_head`)."""
    if not (hermes_home and root):
        return ""
    entry = read_state(hermes_home)["heads"].get(_head_key(root, binding))
    if entry is None or (scope and (entry.get("scope") or ("" if placed else scope)) != scope):
        return ""
    head = str(entry.get("head_id") or "")
    return head if _BLOCK_ID_RE.fullmatch(head) else ""


def unplaced_head(hermes_home: str, root: str, *, binding: str = "") -> str:
    """The head id recorded for ``root`` through ``binding`` whose record names no scope; ``""``: none."""
    if not (hermes_home and root):
        return ""
    entry = read_state(hermes_home)["heads"].get(_head_key(root, binding)) or {}
    head = str(entry.get("head_id") or "")
    return head if not entry.get("scope") and _BLOCK_ID_RE.fullmatch(head) else ""


def place_head(hermes_home: str, root: str, head_id: str, scope: str, *, binding: str = "") -> None:
    """Add the ``scope`` ctx named for the head ``head_id`` to its record (:func:`unplaced_head`), unless the
    record changed meanwhile or another writer keeps the lock. Never raises."""
    path = heads_path(hermes_home)
    try:
        with _state_lock(path.parent) as serialized:
            if not serialized or unplaced_head(hermes_home, root, binding=binding) != head_id:
                return
            state = read_state(hermes_home)
            slot = _head_key(root, binding)
            heads = {**state["heads"], slot: {**state["heads"][slot], "scope": scope}}
            _write_state(path, {"heads": heads, "prompt_heads": state["prompt_heads"]})
    except Exception:
        logger.debug("ctx_checkpoint: scope of head %s not written: %s", head_id, path, exc_info=True)


def record_prompt_head(hermes_home: str, root: str, head_id: str, *, binding: str = "") -> None:
    """Keep which head the system prompt block Hermes built last for ``root`` named (``""``: none), with
    the ``binding`` it was built through (``prompt_heads``, as many roots as ``heads``). Hermes stores the
    prompts it builds with the session and seeds an agent built later for the session with them, so this is
    what such a seeded prompt names. Written only when it changes, and not while another writer keeps the
    lock (a checkpoint then keeps its receipt); never raises."""
    if not (hermes_home and root):
        return
    entry = {"head_id": head_id if _BLOCK_ID_RE.fullmatch(head_id or "") else "", "binding": binding}
    path = heads_path(hermes_home)
    try:
        if _same_prompt_head(read_state(hermes_home)["prompt_heads"].get(root), entry):
            return
        with _state_lock(path.parent) as serialized:
            if not serialized:
                return
            state = read_state(hermes_home)
            prompts = _latest({**state["prompt_heads"], root: {**entry, "at": time.time()}})
            _write_state(path, {"heads": state["heads"], "prompt_heads": prompts})
    except Exception:
        logger.debug("ctx_checkpoint: prompt head not written: %s", path, exc_info=True)


def _same_prompt_head(held: Any, entry: dict[str, str]) -> bool:
    return (
        isinstance(held, dict)
        and str(held.get("head_id") or "") == entry["head_id"]
        and str(held.get("binding") or "") == entry["binding"]
    )


def prompt_head(hermes_home: str, root: str, *, binding: str = "") -> str:
    """The head the system prompt block built last for ``root`` through ``binding`` named; ``""`` when it
    named none, was built through another binding, or nothing is recorded."""
    if not (hermes_home and root):
        return ""
    entry = read_state(hermes_home)["prompt_heads"].get(root)
    if entry is None or str(entry.get("binding") or "") != binding:
        return ""
    head = str(entry.get("head_id") or "")
    return head if _BLOCK_ID_RE.fullmatch(head) else ""


def _replace_state(
    hermes_home: str,
    path: Path,
    outcome: dict[str, Any],
    *,
    root: str,
    record: Mapping[str, Any] | None,
) -> None:
    """The outcome file, and with ``record`` (the writer has the lock) the heads. What an older version
    keeps in the outcome file besides stays as it is."""
    previous = _read_object(path)
    state: dict[str, Any] = {"last_checkpoint": outcome}
    failure = outcome if outcome.get("error") else previous.get("last_failure")
    if isinstance(failure, dict):
        state["last_failure"] = failure
    state.update({key: previous[key] for key in ("heads", "prompt_heads") if key in previous})
    if record is not None and record.get("head_id"):
        known = read_state(hermes_home)
        heads = {"heads": _known_heads(known["heads"], root, record), "prompt_heads": known["prompt_heads"]}
        _write_state(heads_path(hermes_home), heads)
    state["updated"] = time.time()
    _write_state(path, state)


def _write_state(path: Path, state: dict[str, Any]) -> None:
    """Replace the outcome or the heads file with ``state`` atomically (mode 0600)."""
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, tmp = tempfile.mkstemp(prefix=".status-", dir=str(path.parent))
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            json.dump(state, fh)
        os.chmod(tmp, 0o600)
        os.replace(tmp, path)
    except Exception:
        try:
            os.unlink(tmp)
        except OSError:
            pass
        raise


def outcome_line(outcome: Any) -> str:
    if not isinstance(outcome, dict) or not outcome.get("at"):
        return "none recorded yet (the next compaction writes one)"
    at = str(outcome["at"]).replace("T", " ").rstrip("Z")[:16]
    mode = "required" if outcome.get("mode") == "required" else "best effort"
    prefix = f"{at} UTC · {mode}"
    if outcome.get("context"):
        prefix += f" · {outcome['context']}"
    if outcome.get("error"):
        return f"{prefix} · FAILED: {outcome['error']}"
    if outcome.get("skipped"):
        return f"{prefix} · not written: {outcome['skipped']}"
    head = str(outcome.get("head_id") or "")
    if not head:
        return f"{prefix} · nothing to archive (no user/assistant text)"
    parts = int(outcome.get("parts") or 0)
    return f"{prefix} · saved · head {head} · {parts} part{'' if parts == 1 else 's'}"


def failure_warning(outcome: dict[str, Any], server: str) -> str:
    """The notice a user gets when a checkpoint failed (Hermes' warning callback)."""
    cause = str(outcome.get("error") or "")
    if outcome.get("mode") == "required":
        head = "ctx checkpoint failed, so Hermes has not compacted this conversation (nothing is lost)."
    else:
        head = "ctx checkpoint failed; Hermes compacted the conversation without saving its wording to ctx."
    return f"{head} Cause: {cause}. {_failure_hint(cause, server)}"


def skip_warning(outcome: dict[str, Any]) -> str:
    """The notice a user gets when a compaction ran without a checkpoint and without an error."""
    return (
        f"ctx checkpoint not written ({outcome.get('skipped') or 'no reason recorded'}); Hermes compacted the "
        "conversation without saving its wording to ctx. `hermes ctx_checkpoint status` shows the settings "
        "and tests the connection."
    )


def _failure_hint(cause: str, server: str) -> str:
    # The tools the plugin calls, by their whole names: the start of a shortened one can be another entry's.
    if any(f"Unknown tool: {mcp_tool_name(server, tool)}" in cause for tool in CALLED_TOOLS):
        return (
            f"The ctx MCP server '{server}' is not connected in this Hermes: check it with "
            f"`hermes mcp test {server}`; a new session connects again."
        )
    if "Hermes waits" in cause and "for a compaction to make progress" in cause:
        return (
            "The checkpoint needs more time than Hermes waits for a compaction (compression."
            "context_timeout_seconds); the parts already saved are kept, and the next attempt continues from them."
        )
    if "budget" in cause and "exceeded" in cause:
        return (
            "ctx did not finish within budget_s (Settings → Plugins → ctx_checkpoint); a retry of the same "
            "conversation reuses the parts already saved. `hermes ctx_checkpoint status` tests the connection."
        )
    if "rate-limited" in cause:
        return (
            "ctx limits writes per key (100 per minute by default) and other writers on the key kept that "
            "window full; the next compaction tries again, and a retry of the same conversation reuses the "
            "parts already saved."
        )
    if "confirm_writes" in cause:
        return "The ctx key stages its writes for confirmation (confirm_writes); use a key without it."
    return "`hermes ctx_checkpoint status` tests the connection."


# -- Status on the MCP transport ---------------------------------------------------------


def mcp_status(
    *,
    name: str,
    entry: dict[str, Any],
    required: bool,
    engine_config: dict[str, Any],
    section: dict[str, Any],
    hermes_home: str,
    secrets: Iterable[str] = (),
    servers: dict[str, Any] | None = None,
) -> dict[str, Any]:
    """The report of ``hermes memory status`` and ``hermes ctx_checkpoint status`` (one line
    per key). Runs the connection test (``servers``: the profile's ``mcp_servers``, see
    :func:`run_connection_test`); never raises."""
    status: dict[str, Any] = {"summary": "", "ok": False, "transport": "mcp", "mcp_server": f"mcp_servers.{name}"}
    url = entry.get("url") if entry else None
    if url:
        status["url"] = display_url(url)
    unusable = server_name_error(name)
    if unusable:
        status["summary"] = f"✗ {unusable}: {RENAME_ENTRY}"
    elif not entry:
        status["summary"] = (
            f"✗ no MCP server entry mcp_servers.{name} — run `hermes memory setup ctx_checkpoint` "
            "or fill in Settings → Memory → ctx_checkpoint"
        )
    elif entry.get("enabled") is False:
        status["summary"] = f"✗ mcp_servers.{name} is disabled — `hermes memory setup ctx_checkpoint` turns it on again"
    else:
        test = run_connection_test(name, entry, secrets=secrets, servers=servers)
        status["ok"] = test.ok
        status["summary"] = (
            f"✓ connected: {test.detail}" if test.ok else f"{'?' if test.ok is None else '✗'} {test.detail}"
        )
    status["mode"] = mode_text(required)
    state = read_state(hermes_home)
    status["last_checkpoint"] = outcome_line(state.get("last_checkpoint"))
    failure = state.get("last_failure")
    if isinstance(failure, dict) and failure != state.get("last_checkpoint"):
        status["last_failure"] = outcome_line(failure)
    warnings = []
    if url and insecure_http(url):
        warnings.append(http_warning(url))
    warnings.extend(setting_warnings(engine_config, section, hermes_home, required))
    for index, warning in enumerate(warnings):
        status["warning" if index == 0 else f"warning_{index + 1}"] = warning
    return status


def mcp_report(hermes_home: str) -> dict[str, Any]:
    """:func:`mcp_status` for the profile Hermes has loaded: the plugin's settings, the named
    ``mcp_servers`` entry as written (``${VAR}`` templates unexpanded), the operating mode and the
    profile's ctx keys (:func:`profile_ctx_keys`, only to keep them out of the report)."""
    config = _loaded_config()
    section = umbrella_section(config)
    name = str(section.get("mcp_server") or "ctx")
    servers = _user_config().get("mcp_servers")
    entry = servers.get(name) if isinstance(servers, dict) else None
    return mcp_status(
        name=name,
        entry=entry if isinstance(entry, dict) else {},
        required=checkpoint_required(config),
        engine_config=load_ctx_config(hermes_home, overlay=overlay_from_umbrella(section)),
        section=section,
        hermes_home=hermes_home,
        secrets=profile_ctx_keys(name),
        servers=servers if isinstance(servers, dict) else {},
    )


# -- access groups ------------------------------------------------------------------------------
# One small file per binding under <home>/ctx_state/access/<platform>-<scope_id>-<profile>.json,
# written atomically (mode 0600) and only when what it shows changes: ``bound`` or ``off: <reason>``,
# the rules a proof broke with the value each expected, the key's digest (16 hex), tenant slug, read,
# write, the time of the last change. Display only (``hermes memory status``, ``hermes ctx_checkpoint
# access status``): never read to bind, never a key value (only the fields below are kept, texts pass
# the error redaction). The folder is below ``ctx_state``, so the state pruning (``digest.
# prune_state_dir``, top-level ``*.json`` only) never removes a binding's file. The binding (P-C)
# writes through ``record_access``.

ACCESS_DIR = "access"
# Messaging sessions that served no access group, per platform and the connection they got (formerly
# DP-23): ``{platform: {"profile" | "off": <first seen>}}``. Not a ``*.json`` name, for the pruning.
ACCESS_SESSIONS_FILE = "access-sessions.state"
ACCESS_LOCK_FILE = "access.lock"
# A status file is a few hundred bytes; a far larger one is not ours and is skipped.
ACCESS_FILE_MAX_BYTES = 64 * 1024
# Bounds of what a record keeps: scopes per list (a group reads at most 8), rules, platforms recorded.
ACCESS_LIST_MAX = 16
ACCESS_SESSION_PLATFORMS_MAX = 64
# Groups whose base blocks one binding's record names (a server has at most 32 groups).
ACCESS_BASE_GROUPS_MAX = 32
# ``hermes memory status`` names this many bindings that are off one by one, then counts the rest.
ACCESS_STATUS_LINES = 5
_SAFE_NAME_PART = re.compile(r"^[A-Za-z0-9][A-Za-z0-9_.]{0,63}$")
_KEY_DIGEST_RE = re.compile(r"^[0-9a-f]{16}$")
_SCOPE_TEXT_RE = re.compile(r"^[A-Za-z0-9_:.-]{1,64}$")
_RULE_NAME_RE = re.compile(r"^[A-Za-z0-9_ -]{1,32}$")
# The reasons of the decision table (``access.decide``) for a group that gets no ctx by its own fields
# (no fields, ``enabled: false``, no key with ``governed_unbound: off``): a choice, not a fault.
_UNSET_STATE_RE = re.compile(
    r"^off: row \d+: (?:restricted group without fields|enabled is false"
    r"|group without (?:fields|a key); governed_unbound off)$"
)
# Sessions that are no messaging with other people: local and interactive, cron, the API server,
# webhooks, forks (their parent session was recorded).
_NOT_MESSAGING = frozenset({"cli", "tui", "desktop", "local", "codex", "acp", "gui", "cron", "api_server", "webhook"})


def _now_text() -> str:
    return datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def _name_part(text: str) -> str:
    """A part of a status file name: as it is when it is plain letters, digits, ``_`` and ``.``
    (never ``.``/``..``), else ``h`` and 16 hex of its SHA-256 (no path can come of it)."""
    import hashlib

    if _SAFE_NAME_PART.match(text) and text.strip(".") == text:
        return text
    return "h" + hashlib.sha256(text.encode("utf-8", "surrogatepass")).hexdigest()[:16]


def access_file(hermes_home: str, platform: str, scope_id: str, profile: str) -> Path:
    """The status file of one binding (see above)."""
    name = "-".join(_name_part(str(part)) for part in (platform, scope_id, profile))
    return Path(hermes_home) / FACT_STATE_DIR / ACCESS_DIR / f"{name}.json"


def _display_text(value: Any) -> str:
    return redact_error(value) if isinstance(value, str) else ""


def _scope_list(value: Any) -> list[str]:
    if not isinstance(value, (list, tuple)):
        return []
    return [str(item) for item in value[:ACCESS_LIST_MAX] if isinstance(item, str) and _SCOPE_TEXT_RE.match(item)]


def _access_fields(result: Mapping[str, Any]) -> dict[str, Any]:
    """What a binding's record keeps of *result*: the display fields, each in its form, nothing else."""
    out: dict[str, Any] = {}
    if "state" in result:
        out["state"] = _display_text(result.get("state"))
    if "rules" in result:
        rules = result.get("rules")
        out["rules"] = {
            str(rule): _display_text(text)
            for rule, text in list(rules.items() if isinstance(rules, Mapping) else ())[:ACCESS_LIST_MAX]
            if isinstance(rule, str) and _RULE_NAME_RE.match(rule)
        }
    if "key_digest" in result:
        digest = result.get("key_digest")
        out["key_digest"] = digest if isinstance(digest, str) and _KEY_DIGEST_RE.match(digest) else ""
    if "tenant_slug" in result:
        tenant = result.get("tenant_slug")
        out["tenant_slug"] = tenant if isinstance(tenant, str) and _SCOPE_TEXT_RE.match(tenant) else ""
    if "read" in result:
        out["read"] = _scope_list(result.get("read"))
    if "write" in result:
        write = result.get("write")
        out["write"] = write if isinstance(write, str) and _SCOPE_TEXT_RE.match(write) else ""
    return out


def _read_json_file(path: Path) -> dict[str, Any] | None:
    """A small JSON object file; ``None`` when missing, too large, unreadable or not an object."""
    try:
        with path.open("rb") as handle:
            raw = handle.read(ACCESS_FILE_MAX_BYTES + 1)
    except OSError:
        return None
    if len(raw) > ACCESS_FILE_MAX_BYTES:
        return None
    try:
        data = json.loads(raw.decode("utf-8"))
    except (UnicodeDecodeError, ValueError):
        return None
    return data if isinstance(data, dict) else None


def _write_json_file(path: Path, data: Mapping[str, Any]) -> None:
    """Replace *path* atomically with *data* (mode 0600); raises on failure, leaving no temp file."""
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, tmp = tempfile.mkstemp(prefix=".access-", dir=str(path.parent))
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as handle:
            json.dump(data, handle, ensure_ascii=False, sort_keys=True)
        os.chmod(tmp, 0o600)
        os.replace(tmp, path)
    except Exception:
        try:
            os.unlink(tmp)
        except OSError:
            pass
        raise


def _update_access(
    hermes_home: str, platform: str, scope_id: str, profile: str, change: Callable[[dict[str, Any]], dict[str, Any]]
) -> None:
    """Read a binding's record, apply *change*, write it back only when it changed (stamped ``since``),
    under the lock of the access folder. A record *change* leaves as it is takes no lock (every agent
    build of a governed session records its binding; most of them change nothing)."""
    path = access_file(hermes_home, platform, scope_id, profile)

    def changed() -> dict[str, Any] | None:
        current = {key: value for key, value in (_read_json_file(path) or {}).items() if key != "since"}
        record = change(dict(current))
        record.update(platform=str(platform), scope_id=str(scope_id), profile=str(profile))
        return None if record == current else record

    if changed() is None:
        return
    with _state_lock(path.parent, ACCESS_LOCK_FILE):
        record = changed()
        if record is None:
            return
        if set(record) <= {"platform", "scope_id", "profile"}:  # nothing left to show
            path.unlink(missing_ok=True)
            return
        record["since"] = _now_text()
        _write_json_file(path, record)


def record_access(hermes_home: str, platform: str, scope_id: str, profile: str, result: Mapping[str, Any]) -> None:
    """Record the state of one binding (see above): of *result* only ``state`` (``"bound"`` or
    ``"off: <reason>"``), ``rules`` (rule → the expected value), ``key_digest`` (16 hex),
    ``tenant_slug``, ``read`` and ``write`` are kept; the file is written only when they change. Never
    raises: a status must not cost a binding."""
    if not hermes_home or not isinstance(result, Mapping):
        return
    fields = _access_fields(result)
    try:
        _update_access(hermes_home, platform, scope_id, profile, lambda record: {**record, **fields})
    except Exception:
        logger.debug("ctx_checkpoint: access-group status not recorded", exc_info=True)


def record_base_blocks(
    hermes_home: str, platform: str, scope_id: str, profile: str, group: str, outcome: Mapping[str, Any]
) -> None:
    """Record what the base-block hook did for *group* of a binding, beside the binding's own state
    (``record_access`` keeps it): ``state`` (``delivered``: the text is built and cached — a call that
    ran out of time meanwhile gets it on its next turn; ``not delivered: <reason>``; ``unavailable:
    <reason>``, asked again later), ``loaded`` (blocks fetched for the text), ``cut`` (the text reached
    ``base_max_chars``) and ``skipped`` (block id → why it is not in the text); *outcome* ``None`` removes
    the group's entry (it has no base blocks any more). ``delivered`` says the text went to the core,
    which drops a contribution that would take the group's prompt past 8 000 characters. Never a block's
    content or title, never a key. Written only when it changes (stamped ``at``); at most
    :data:`ACCESS_BASE_GROUPS_MAX` groups per binding. Never raises."""
    if not hermes_home or not isinstance(group, str) or not group:
        return
    name = group[:64]
    entry: dict[str, Any] | None = None
    if isinstance(outcome, Mapping):
        entry = {"state": _display_text(outcome.get("state"))}
        if isinstance(outcome.get("loaded"), int) and not isinstance(outcome.get("loaded"), bool):
            entry["loaded"] = outcome["loaded"]
        if outcome.get("cut") is True:
            entry["cut"] = True
        skipped = outcome.get("skipped")
        if isinstance(skipped, Mapping) and skipped:
            entry["skipped"] = {
                str(block): _display_text(reason)
                for block, reason in list(skipped.items())[:ACCESS_LIST_MAX]
                if _SCOPE_TEXT_RE.match(str(block))
            }

    def change(record: dict[str, Any]) -> dict[str, Any]:
        groups = record.get("base_blocks")
        groups = dict(groups) if isinstance(groups, Mapping) else {}
        previous = groups.get(name)
        if entry is None:  # the group has no base blocks (any more): no entry
            if name not in groups:
                return record
            groups.pop(name)
            out = {key: value for key, value in record.items() if key != "base_blocks"}
            return {**out, "base_blocks": groups} if groups else out
        if isinstance(previous, Mapping):
            kept = {k: v for k, v in previous.items() if k != "at"}
            # The same state without the counts (a cache hit) keeps the counts the fetch recorded.
            if kept == entry or ("loaded" not in entry and kept.get("state") == entry["state"]):
                return record
        if name not in groups and len(groups) >= ACCESS_BASE_GROUPS_MAX:
            return record
        groups[name] = {**entry, "at": _now_text()}
        return {**record, "base_blocks": groups}

    try:
        _update_access(hermes_home, platform, scope_id, profile, change)
    except Exception:
        logger.debug("ctx_checkpoint: base-block status not recorded", exc_info=True)


def read_access(hermes_home: str) -> list[Mapping[str, Any]]:
    """Every recorded binding of the home, sorted by platform, server and profile, each with ``file``
    (its path below the home). A file that is unreadable, too large or not a record is skipped
    (:func:`unreadable_access` names those)."""
    return _scan_access(hermes_home)[0]


def unreadable_access(hermes_home: str) -> list[str]:
    """The status files of the home that :func:`read_access` skips (unreadable, too large, no record), or
    their folder when it cannot be listed."""
    return _scan_access(hermes_home)[1]


def _scan_access(hermes_home: str) -> tuple[list[dict[str, Any]], list[str]]:
    """(the records, the files that could not be read) of the access folder; the folder itself counts as
    unreadable when it is there and cannot be listed: whatever binding it holds may be one that is off."""
    folder = Path(hermes_home) / FACT_STATE_DIR / ACCESS_DIR
    try:
        paths = sorted(path for path in folder.iterdir() if path.suffix == ".json" and not path.is_dir())
    except FileNotFoundError:
        return [], []
    except OSError:
        return [], [f"{FACT_STATE_DIR}/{ACCESS_DIR}"]
    rows: list[dict[str, Any]] = []
    unreadable: list[str] = []
    for path in paths:
        record = _read_json_file(path)
        if (
            record is None
            or not all(isinstance(record.get(key), str) for key in ("platform", "scope_id", "profile"))
            or not isinstance(record.get("state", ""), str)
        ):
            unreadable.append(f"{FACT_STATE_DIR}/{ACCESS_DIR}/{path.name}")
            continue
        record.setdefault("state", "")  # only base blocks recorded so far
        record["file"] = f"{FACT_STATE_DIR}/{ACCESS_DIR}/{path.name}"
        rows.append(record)
    rows.sort(key=lambda row: (row["platform"], row["scope_id"], row["profile"]))
    return rows, unreadable


def access_class(row: Mapping[str, Any]) -> str:
    """``bound``; ``unset`` (off because the group has no ctx by its own fields: a choice); ``off``
    (every other reason: a broken rule, a refused or pending proof, a broken field, the trip wire); or
    ``unknown`` (no binding state recorded, only the base blocks of the hook)."""
    state = str(row.get("state") or "")
    if state == "bound":
        return "bound"
    if not state:
        return "unknown"
    return "unset" if _UNSET_STATE_RE.match(state) else "off"


def base_block_groups(row: Mapping[str, Any]) -> dict[str, Mapping[str, Any]]:
    """The base-block entries of a binding's record by group (``record_base_blocks``)."""
    groups = row.get("base_blocks")
    if not isinstance(groups, Mapping):
        return {}
    return {str(group): entry for group, entry in groups.items() if isinstance(entry, Mapping)}


def base_block_line(group: str, entry: Mapping[str, Any]) -> str:
    """One group's base blocks as ``access status`` names them."""
    state = str(entry.get("state") or "?")
    if state == "delivered" and isinstance(entry.get("loaded"), int):
        state += f", {entry['loaded']} loaded"
    if entry.get("cut"):
        state += ", cut to base_max_chars"
    skipped = entry.get("skipped")
    if isinstance(skipped, Mapping) and skipped:
        state += "; skipped: " + ", ".join(f"{block} ({why})" for block, why in sorted(skipped.items()))
    return f"base blocks of {group}: {state} (since {entry.get('at') or '?'})"


def access_line(row: Mapping[str, Any]) -> str:
    """One binding as a status line names it: server, profile and state."""
    return f"{row.get('platform')}:{row.get('scope_id')} (profile {row.get('profile')}): {row.get('state')}"


def access_status(status: dict[str, Any], hermes_home: str, *, own_expected: bool = True) -> dict[str, Any]:
    """``hermes memory status`` with the profile's access-group bindings. Without a recorded binding
    *status* comes back as it is. With one: ``access_groups`` counts them; every binding that is off
    (not by its own fields) is named (``access_off``, ``access_off_2`` …) and makes the report not ok,
    its summary led by the count — a profile is not "connected" while one of its groups is cut off.
    *own_expected*: the profile needs a connection of its own (False: ``ungoverned`` is ``off`` or
    ``local`` and no standard key is configured, so with every group bound the report is ok). Never
    raises."""
    try:
        rows, unreadable = _scan_access(hermes_home)
    except Exception:
        return status
    if not rows and not unreadable:
        return status
    classes = [access_class(row) for row in rows]
    bound, unset = classes.count("bound"), classes.count("unset")
    off = [row for row, kind in zip(rows, classes, strict=True) if kind == "off"]
    out = dict(status)
    if unreadable:  # a binding that cannot be read may be one that is off
        out["ok"] = False
        out["summary"] = (
            f"✗ {len(unreadable)} access-group status files unreadable · own connection: {status.get('summary') or ''}"
        )
        out["access_unreadable"] = f"✗ status files that cannot be read: {', '.join(unreadable[:ACCESS_STATUS_LINES])}"
    missing = [
        f"{row['platform']}:{row['scope_id']} {group}"
        for row in rows
        for group, entry in sorted(base_block_groups(row).items())
        if entry.get("state") != "delivered"
    ]
    if missing:
        shown = ", ".join(missing[:ACCESS_STATUS_LINES]) + (
            f" and {len(missing) - ACCESS_STATUS_LINES} more" if len(missing) > ACCESS_STATUS_LINES else ""
        )
        out["access_base_blocks"] = (
            f"✗ base blocks not delivered: {shown} — `hermes ctx_checkpoint access status` says why"
        )
    rows = [row for row, kind in zip(rows, classes, strict=True) if kind != "unknown"]
    if not rows:
        return out
    counts = f"{bound} bound, {len(off)} off" + (f", {unset} without ctx by their fields" if unset else "")
    out["access_groups"] = f"{counts} — `hermes ctx_checkpoint access status` shows each"
    for index, row in enumerate(off[:ACCESS_STATUS_LINES]):
        out["access_off" if index == 0 else f"access_off_{index + 1}"] = access_line(row)
    if len(off) > ACCESS_STATUS_LINES:
        out["access_off_more"] = f"{len(off) - ACCESS_STATUS_LINES} more off"
    previous = str(status.get("summary") or "")
    if off:
        out["ok"] = False
        out["summary"] = (
            f"✗ {len(off)} of {len(rows)} access-group bindings off · the profile's own connection: {previous}"
        )
    elif bound and not own_expected and not unreadable:
        out["ok"] = True
        out["summary"] = (
            f"✓ access groups: {bound} bound · no connection of the profile's own (ungoverned: off or local)"
        )
    return out


def record_session_without_access(hermes_home: str, platform: str, agent_context: str, connection: str) -> None:
    """A messaging session that served no access group (a server not governed, a direct message,
    ``/background``): *connection* is what it got, ``profile`` (the profile's own) or ``off``. Kept once
    per platform and connection with the time first seen (``access status`` names it; ``access check``
    warns of it in a profile that serves restricted groups). Local sessions, cron, the API server,
    webhooks and forks are not recorded. Never raises."""
    name = str(platform or "").strip().lower()
    if (
        not hermes_home
        or connection not in ("profile", "off")
        or str(agent_context or "primary") != "primary"
        or not name
        or name in _NOT_MESSAGING
        or name == "subagent"
        or not _SAFE_NAME_PART.match(name)
    ):
        return
    path = Path(hermes_home) / FACT_STATE_DIR / ACCESS_SESSIONS_FILE
    try:
        if connection in (read_sessions_without_access(hermes_home).get(name) or {}):
            return  # already known: no lock, no write
        with _state_lock(path.parent, ACCESS_LOCK_FILE):
            seen = read_sessions_without_access(hermes_home)
            if connection in (seen.get(name) or {}):
                return
            if name not in seen and len(seen) >= ACCESS_SESSION_PLATFORMS_MAX:
                return
            seen.setdefault(name, {})[connection] = _now_text()
            _write_json_file(path, seen)
    except Exception:
        logger.debug("ctx_checkpoint: session without an access group not recorded", exc_info=True)


def read_sessions_without_access(hermes_home: str) -> dict[str, dict[str, str]]:
    """``{platform: {connection: first seen}}`` of :func:`record_session_without_access`."""
    data = _read_json_file(Path(hermes_home) / FACT_STATE_DIR / ACCESS_SESSIONS_FILE) or {}
    return {
        str(platform): {str(kind): str(since) for kind, since in kinds.items() if kind in ("profile", "off")}
        for platform, kinds in data.items()
        if isinstance(kinds, dict)
    }
