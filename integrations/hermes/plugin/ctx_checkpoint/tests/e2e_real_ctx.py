"""Checkpoint chain against a real ctx MCP endpoint, through Hermes' own MCP client (GottZ/ctx#290).

Not a pytest module: ``go/internal/handler/mcp_checkpoint_e2e_integration_test.go`` starts the
ctx MCP handler over HTTP on a fresh database and runs this script against it (the workflow
``hermes-ctx-checkpoint.yml``, job ``e2e``). The chain goes the way it goes in Hermes: the
plugin's ``McpClient`` over ``tools.registry.registry.dispatch``, Hermes' MCP client over
Streamable HTTP to ctx. Nothing is faked.

Checked: a first write stores every part, the manifest and the head; the same transcript
again (a retry after a compaction that did not land) is answered "No change needed" for every
part and rewrites manifest and head in place (same ids); get returns the head and the
manifest with the ids the receipt names; another root with the same transcript lists the
stored parts (every part "No change needed") under a manifest and head of its own, and a part
names no conversation (GottZ/ctx#344). A fact stored as the plugin stores it carries the block type
``session-digest`` and reads back framed; a type the server does not know is refused through Hermes'
MCP client and the fact is stored without it (GottZ/ctx#289; ``CTX_E2E_SERVER=before-196``: the
endpoint itself does not know ``session-digest``).

A passage is searched inside its conversation (GottZ/ctx#343, ``root_session``): from the blocks its manifest names
alone, and on a ctx without the field from every conversation, with nothing in the answer that says otherwise and no
argument sent that ctx would refuse.

Environment: ``CTX_E2E_URL`` (the MCP endpoint), ``CTX_E2E_KEY`` (a key of that database),
``HERMES_REPO`` (the hermes-agent checkout on ``sys.path``). Exit 0 = pass; the last line of the
output is a JSON summary.
"""

from __future__ import annotations

import importlib.util
import json
import os
import sys
from pathlib import Path

ENGINE_DIR = Path(__file__).resolve().parents[1] / "memory"
HANDOVER_ENGINE_DIR = Path(__file__).resolve().parents[2] / "ctx_handover" / "engine"
ROOT = "20261116_120000_e2e290"
OTHER_ROOT = "20261118_120000_e2e344"
THIRD_ROOT = "api/e2e:343 — an id that is no token of a title"
TYPES_REFUSED = json.loads((ENGINE_DIR / "tests" / "mcp_answers.json").read_text(encoding="utf-8"))["search"][
    "types_refused"
]
TITLE_REFUSED = 'validating "arguments": validating root: unexpected additional properties ["title"]'
NEVER_RANKED = ("checkpoint", "system-meta")
# What the endpoint itself is, comma-separated: a checkout of an older ctx with this driver, or a setting.
THIS_SERVER = os.environ.get("CTX_E2E_SERVER", "").split(",")
SESSION_DIGEST = json.loads((ENGINE_DIR / "tests" / "mcp_answers.json").read_text(encoding="utf-8"))["session_digest"]


def _fail(message: str) -> None:
    print(f"FAIL: {message}", flush=True)
    raise SystemExit(1)


def _load_engine():
    spec = importlib.util.spec_from_file_location(
        "ctx_plugin", ENGINE_DIR / "__init__.py", submodule_search_locations=[str(ENGINE_DIR)]
    )
    if spec is None or spec.loader is None:
        _fail(f"cannot load the engine from {ENGINE_DIR}")
    module = importlib.util.module_from_spec(spec)
    sys.modules["ctx_plugin"] = module
    spec.loader.exec_module(module)


def _transcript() -> list[dict[str, str]]:
    turns = []
    for n in range(4):
        turns.append({"role": "user", "content": f"Frage {n}: wie ist der Stand der Welle? " * 18})
        turns.append({"role": "assistant", "content": f"Antwort {n}: der Stand ist belegt und gemessen. " * 18})
    return turns


class Server:
    """What a search reaches: the real ctx MCP endpoint, or that endpoint seen as another ctx would answer
    (GottZ/ctx#342). ``refuses``: a search whose ``types`` name ``checkpoint`` gets the error a ctx server before
    #342 answers — the fixture's ``search.types_refused``, which the ctx side checks against its own code — in the
    form Hermes hands a tool error over (``{"error": "<text>"}``). ``lacks_title``: a search by ``title`` is
    refused as by a ctx server before v5.103.85 (GottZ/ctx#343): in Hermes' tool dispatch by Hermes' own check of
    the registered schema, which loses the argument for that call; on the handler ``call_mcp`` builds, which has no
    such check, with ctx's text. ``drops_never_ranked``: a search without ``types`` answers without checkpoint and
    system-meta rows, as a server with ``search.leave_out_never_ranked`` does."""

    def __init__(self, *, lacks_title: bool = False, refuses: bool = False, drops_never_ranked: bool = False) -> None:
        self.lacks_title = lacks_title
        self.refuses = refuses
        self.drops_never_ranked = drops_never_ranked
        self.searches: list[dict] = []

    def asked(self) -> list[str]:
        """The searches since the last call: by ``title``, or as ``text`` with or ``text-untyped`` without types."""
        forms = ["title" if "title" in a else "text" if a.get("types") else "text-untyped" for a in self.searches]
        self.searches.clear()
        return forms

    def answer(self, tool: str, args: dict, call):
        if tool != "search":
            return call(args)
        self.searches.append(dict(args))
        if self.lacks_title and "title" in args:
            return _without_title(args, call)
        if self.refuses and "checkpoint" in (args.get("types") or []):
            return json.dumps({"error": TYPES_REFUSED}, ensure_ascii=False)
        raw = call(args)
        if not self.drops_never_ranked or args.get("types"):
            return raw
        envelope = json.loads(raw)
        rows = [row for row in json.loads(envelope["result"]) if row.get("type") not in NEVER_RANKED]
        return json.dumps({"result": json.dumps(rows, ensure_ascii=False)}, ensure_ascii=False)


def _without_title(args: dict, call):
    """A search by ``title`` where the registered schema does not declare it."""
    if getattr(call, "through_handler", False) or importlib.util.find_spec("tools.arg_validation") is None:
        return json.dumps({"error": TITLE_REFUSED})  # nothing in front of ctx checks (Hermes before v0.23.2)
    from tools.registry import registry

    properties = registry.get_entry("mcp__ctx__search").schema["parameters"]["properties"]
    held = properties.pop("title", None)
    try:
        raw = call(args)
    finally:
        if held is not None:
            properties["title"] = held
    if "title: not a parameter of mcp__ctx__search. The tool was NOT invoked" not in raw:
        _fail(f"Hermes did not refuse the undeclared title itself: {raw[:200]}")
    return raw


def _load_handover_records():
    """ctx_handover's ``engine/ctxrecords.py``, loaded by path the way its dashboard loads the engine."""
    spec = importlib.util.spec_from_file_location(
        "ctxh_engine", HANDOVER_ENGINE_DIR / "__init__.py", submodule_search_locations=[str(HANDOVER_ENGINE_DIR)]
    )
    if spec is None or spec.loader is None:
        _fail(f"cannot load the ctx_handover engine from {HANDOVER_ENGINE_DIR}")
    module = importlib.util.module_from_spec(spec)
    sys.modules["ctxh_engine"] = module
    spec.loader.exec_module(module)
    import ctxh_engine.ctxrecords as ctxrecords

    return ctxrecords


def _head_lookups(registry, McpClient, ChainWriter, first) -> dict:
    """The head lookups of both plugins (GottZ/ctx#343, #342) against this endpoint: by title on this server, and on
    the same server answering as one without the field ``title``, as one before #342, as one that leaves never-ranked
    types out, and as one that is updated from an older to the last while the client runs. ``CTX_E2E_SERVER``
    ``before-343`` or ``before-342`` says the endpoint itself is such a server (a checkout of v5.103.84, or of
    v5.52.0 as ``before-342,before-196``): then the first lookup must be refused and fall back."""
    from hermes_cli.plugins import PluginContext

    try:  # since Hermes 1.0.0 (GottZ/ctx#579)
        from tools.mcp.handlers import _make_tool_handler
    except ImportError:
        from tools.mcp_tool_handlers import _make_tool_handler

    ctxrecords = _load_handover_records()
    real_before_342, real_before_343 = "before-342" in THIS_SERVER, "before-343" in THIS_SERVER
    real_leaves_out = "leaves-out-never-ranked" in THIS_SERVER
    out: dict = {}
    by_title, by_text, untyped = ["title"], ["title", "text"], ["title", "text", "text-untyped"]

    def checkpoint_lookup(label: str, server: Server, sent: list, client=None, *, headless: bool = False):
        """ctx_checkpoint's head lookup for ROOT, or for a root without a head: it finds the head (or none) and
        sends ``sent``."""

        def dispatch(name, args):
            return server.answer(name.rsplit("__", 1)[-1], args, lambda a: registry.dispatch(name, a))

        from ctx_plugin.checkpoint import _ChainRun, window_writes

        client = client or McpClient(dispatch, "ctx")
        writer = ChainWriter(client=client, chunk_chars=1_000)
        run = _ChainRun(
            deadline=writer.monotonic() + 60.0, budget_s=60.0, window_writes=window_writes(writer.max_parts)
        )
        # a run learns its scope from the first part it stored (0.21.2)
        run.scope = client.get_block(first.part_ids[0])["block"].get("scope") or ""
        title, want = (_head_title() + "-none", None) if headless else (_head_title(), first.manifest_id)
        manifest_id, _hashes, _checkpoint_id = writer.load_previous_head(title, run)
        if manifest_id != want:
            _fail(f"{label}: ctx_checkpoint's head lookup answered manifest {manifest_id!r}, want {want}")
        out[f"checkpoint {label}"] = server.asked()
        if out[f"checkpoint {label}"] != sent:
            _fail(f"{label}: ctx_checkpoint sent {out[f'checkpoint {label}']}, want {sent}")
        return client

    def handover_lookup(label: str, server: Server, sent: list, *, finds: bool = True):
        """ctx_handover's head search for ROOT: it finds the head (or, ``finds=False``, not) and sends ``sent``."""

        def call_mcp(name, tool, args, timeout):
            handler = _make_tool_handler(name, tool, max(1.0, float(timeout)))

            def through(a):
                return handler(a)

            through.through_handler = True
            return PluginContext._mcp_envelope(server.answer(tool, dict(args), through))

        head = ctxrecords._checkpoint_head(call_mcp, "ctx", ROOT, 10.0)
        if head != (first.head_id if finds else None):
            _fail(f"{label}: ctx_handover found head {head!r}, want {first.head_id if finds else None}")
        out[f"handover {label}"] = server.asked()
        if out[f"handover {label}"] != sent:
            _fail(f"{label}: ctx_handover sent {out[f'handover {label}']}, want {sent}")

    real = Server()
    sent = untyped if real_before_342 else by_text if real_before_343 else by_title
    client = checkpoint_lookup("this server", real, sent)
    if bool(client._refused_types) != real_before_342 or client._no_title_argument != (sent != by_title):
        _fail(f"this server: refused {client._refused_types}, title refused {client._no_title_argument}")
    checkpoint_lookup("this server, a root without a head", real, sent, headless=True)
    # ctx_handover reads the schema Hermes registered the tool with and leaves out what it does not declare (so does
    # ctx_checkpoint, whose provider hands that to the client). From then on it cannot read it, and reads the refusals.
    ctxrecords._older_servers.clear()
    handover_lookup("this server, schema read", real, sent if sent == by_title else sent[1:])
    ctxrecords.hostcompat.mcp_tool_arguments = lambda _server, _tool: None
    ctxrecords._older_servers.clear()
    handover_lookup("this server", real, sent)

    if real_leaves_out:
        # The endpoint itself leaves never-ranked types out of a search without types (search.leave_out_never_ranked
        # on): both lookups above found the head because they name the type, and a search without it does not. A
        # server that refuses the type cannot also leave it out, so the simulations below do not apply.
        bare = McpClient(registry.dispatch, "ctx")
        if any(
            row.get("id") == first.head_id for row in bare.search(_head_title(), tags=["checkpoint-head"])["results"]
        ):
            _fail("this server leaves never-ranked types out, yet a search without types finds the head")
        return out

    if not real_before_342:
        without = Server(lacks_title=True)
        client = checkpoint_lookup("before 343", without, by_text)
        if client._refused_types or not client._no_title_argument:
            _fail(f"before 343: types {client._refused_types}, title refused {client._no_title_argument}")
        checkpoint_lookup("before 343, remembered", without, ["text"], client)
        ctxrecords._older_servers.clear()
        handover_lookup("before 343", without, by_text)
        handover_lookup("before 343, remembered", without, ["text"])

    old = Server(lacks_title=True, refuses=True)
    client = checkpoint_lookup("before 342", old, untyped)
    if client._refused_types != {"checkpoint"}:
        _fail(f"before 342: the client did not remember the refusal ({client._refused_types})")
    ctxrecords._older_servers.clear()
    handover_lookup("before 342", old, untyped)
    handover_lookup("before 342, remembered", old, ["text-untyped"])

    if not real_before_342 and not real_before_343:
        later = Server(drops_never_ranked=True)
        bare = McpClient(lambda name, args: later.answer("search", args, lambda a: registry.dispatch(name, a)), "ctx")
        if any(
            row.get("id") == first.head_id for row in bare.search(_head_title(), tags=["checkpoint-head"])["results"]
        ):
            _fail("after the later step: a search without types still finds the head (the simulation is not one)")
        later.searches.clear()
        checkpoint_lookup("after the later step", later, by_title)
        ctxrecords._older_servers.clear()
        handover_lookup("after the later step", later, by_title)

        # A client that met a server before #342, the server then updated to the later step. Its search without
        # types misses the head and it asks with them; a root without a head lets the next search go by title.
        updated = Server(lacks_title=True, refuses=True)
        client = checkpoint_lookup("updated meanwhile (before)", updated, untyped)
        updated.lacks_title, updated.refuses, updated.drops_never_ranked = False, False, True
        checkpoint_lookup("updated meanwhile (after)", updated, ["text-untyped", "text"], client)
        if client._refused_types:
            _fail(f"updated meanwhile: ctx_checkpoint still counts {client._refused_types} as refused")
        checkpoint_lookup("updated meanwhile (a root without a head)", updated, ["text"], client, headless=True)
        checkpoint_lookup("updated meanwhile (by title again)", updated, by_title, client)
        # ctx_handover remembers the refusal; after the update the first search without the type misses (that
        # record goes without the link) and drops the memory, so the next asks by title and finds the head.
        ctxrecords._older_servers.clear()
        updated.lacks_title, updated.refuses, updated.drops_never_ranked = True, True, False
        handover_lookup("updated meanwhile (before)", updated, untyped)
        handover_lookup("updated meanwhile (before, remembered)", updated, ["text-untyped"])
        updated.lacks_title, updated.refuses, updated.drops_never_ranked = False, False, True
        handover_lookup("updated meanwhile (after, the miss)", updated, ["text-untyped"], finds=False)
        handover_lookup("updated meanwhile (after)", updated, by_title)
    return out


def _passages(registry, McpClient, ChainWriter, first) -> dict:
    """The passage search inside a conversation, with the schema Hermes registered the tool with. ROOT and OTHER_ROOT
    list the same parts; THIRD_ROOT holds a text of its own that shares a word with theirs, in a category of its own
    (the Go side counts the chains of the default one). ``CTX_E2E_SERVER=before-root-session``: a ctx with ``title``
    and without ``root_session`` (v5.103.85 to v5.103.88)."""
    from ctx_plugin.client import UNKNOWN_ROOT, of_session

    older = any(flag in THIS_SERVER for flag in ("before-342", "before-343", "before-root-session"))
    parameters = registry.get_entry("mcp__ctx__search").schema["parameters"]
    if ("root_session" in parameters["properties"]) == older or parameters.get("additionalProperties") is not False:
        _fail(f"the registered search tool declares {sorted(parameters['properties'])}, older server: {older}")
    sent: list[dict] = []

    def dispatch(name, args):
        if name.endswith("__search"):
            sent.append(dict(args))
        return registry.dispatch(name, args)

    client = McpClient(dispatch, "ctx", declared=lambda tool: frozenset(parameters["properties"]))
    third = ChainWriter(client=client, category="e2e-343-passages", chunk_chars=1_000).write(
        [
            {"role": "user", "content": "Frage: wie ist der Stand am Leuchtturm? " * 5},
            {"role": "assistant", "content": "ok"},
        ],
        root_session_id=THIRD_ROOT,
        session_id=THIRD_ROOT,
        budget_s=60.0,
        host_api=2,
    )
    of = {
        ROOT: {first.head_id, first.manifest_id, *first.part_ids},
        THIRD_ROOT: {third.head_id, third.manifest_id, *third.part_ids},
    }
    sent.clear()
    out = {}
    for label, root, words, parts in (
        ("own", ROOT, "Stand", first.part_ids),
        ("another's", THIRD_ROOT, "Stand", third.part_ids),
        ("its word in another", ROOT, "Leuchtturm", []),
    ):
        data = client.search(words, limit=50, root_session=root)
        found = {row["id"] for row in data["results"]}
        out[label] = [len(found), of_session(data, root)]
        if of_session(data, root) == older:
            _fail(f"passage {label}: the answer says of itself that it kept to the conversation: {not older}")
        if older:
            if words == "Stand" and not (found & of[ROOT] and found & of[THIRD_ROOT]):
                _fail(f"passage {label}: a server without the field answered {found}, want both conversations")
        elif not set(parts) <= found <= of[root] or bool(found) != bool(parts):
            _fail(f"passage {label}: found {found}, want {parts} and nothing outside {of[root]}")
    if any("root_session" in args for args in sent) == older:
        _fail(f"passages: root_session sent to an older server, or not to this one: {sent}")
    if of_session(client.search("Frage", root_session=UNKNOWN_ROOT), UNKNOWN_ROOT) or "root_session" in sent[-1]:
        _fail(f"the root of conversations without an id was sent: {sent[-1]}")
    return out


def _session_digest_type(client) -> dict:
    """GottZ/ctx#289: a fact stored as the plugin stores it (``store_typed`` with the entry's state) carries
    the block type ``session-digest`` and comes back framed; a type the server does not know is refused
    through Hermes' MCP client with the text the plugin reads, and the write is stored without it, once.
    ``CTX_E2E_SERVER=before-196`` says the endpoint itself does not know ``session-digest``."""
    from ctx_plugin.checkpoint import EntryState, store_typed

    before_196 = "before-196" in THIS_SERVER
    out: dict = {}
    for label, block_type in (("plugin_type", SESSION_DIGEST["type"]), ("unknown_type", "session-digest-e2e-unknown")):
        entry = EntryState()
        refused = block_type != SESSION_DIGEST["type"] or before_196
        title = f"fact: e2e 289 {label} — the staging proxy keeps its previous image as rollback"
        data = store_typed(
            entry,
            block_type,
            client.store,
            category="learnings",
            title=title,
            content=f"The staging proxy keeps its previous image as rollback ({label}).",
            sensitivity="internal",
        )
        block_id = (data.get("block") or {}).get("id") if isinstance(data, dict) else None
        if not block_id:
            _fail(f"{label}: the store answered {data!r}")
        block = client.get_block(block_id).get("block") or {}
        want = "knowledge" if refused else SESSION_DIGEST["type"]
        if block.get("type") != want:
            _fail(f"{label}: stored as {block.get('type')!r}, want {want!r}")
        if (block.get("untrusted") is True) == refused:
            _fail(f"{label}: untrusted={block.get('untrusted')!r} for a block of type {block.get('type')!r}")
        verdict = entry.type_to_send(block_type)
        want_verdict = "" if refused else "known"
        if verdict != want_verdict:
            _fail(f"{label}: the entry's verdict on {block_type!r} is {verdict!r}, want {want_verdict!r}")
        out[label] = {"type": block.get("type"), "untrusted": bool(block.get("untrusted")), "refused": refused}
    return out


def _head_title() -> str:
    from ctx_plugin.checkpoint import head_title_for

    return head_title_for(ROOT)


def main() -> int:
    url, key = os.environ.get("CTX_E2E_URL", ""), os.environ.get("CTX_E2E_KEY", "")
    hermes = os.environ.get("HERMES_REPO", "")
    if not (url and key and hermes):
        _fail("CTX_E2E_URL, CTX_E2E_KEY and HERMES_REPO are required")
    sys.path.insert(0, hermes)
    _load_engine()

    from tools.registry import registry

    try:  # since Hermes 1.0.0 (GottZ/ctx#579)
        from tools.mcp.manager import register_mcp_servers
        from tools.mcp.runtime import shutdown_mcp_servers
    except ImportError:
        from tools.mcp_tool_discovery import register_mcp_servers
        from tools.mcp_tool_lifecycle import shutdown_mcp_servers

    from ctx_plugin.checkpoint import ChainWriter
    from ctx_plugin.mcp_client import McpClient

    names = register_mcp_servers({"ctx": {"url": url, "headers": {"Authorization": f"Bearer {key}"}, "timeout": 60}})
    try:
        for tool in ("store", "get", "search"):
            if f"mcp__ctx__{tool}" not in names:
                _fail(f"Hermes did not register mcp__ctx__{tool}; registered: {sorted(names)}")
        client = McpClient(registry.dispatch, "ctx")
        writer = ChainWriter(client=client, chunk_chars=1_000)
        messages = _transcript()

        first = writer.write(messages, root_session_id=ROOT, session_id=ROOT, budget_s=60.0, host_api=2)
        parts = len(first.part_ids)
        if parts < 2 or not first.head_id or not first.manifest_id:
            _fail(f"first write: {parts} parts, head {first.head_id!r}, manifest {first.manifest_id!r}")
        if (first.writes, first.reused) != (parts + 2, 0):
            _fail(f"first write: writes={first.writes} reused={first.reused}, want {parts + 2} and 0")

        again = writer.write(messages, root_session_id=ROOT, session_id=ROOT, budget_s=60.0, host_api=2)
        if (again.head_id, again.manifest_id, again.part_ids) != (first.head_id, first.manifest_id, first.part_ids):
            _fail(f"the retry made other blocks: {again} vs {first}")
        # Parts carry no evidence_date, so ctx answers each "No change needed"; manifest and head
        # keep it and are written again in place (memory/CHANGELOG.md 0.10.0, idempotent retries).
        if (again.reused, again.writes) != (parts, 2):
            _fail(f"the retry: reused={again.reused} writes={again.writes}, want {parts} and 2 (manifest, head)")

        head = client.get_block(first.head_id).get("block") or {}
        manifest = client.get_block(first.manifest_id).get("block") or {}
        head_meta, manifest_meta = head.get("metadata") or {}, manifest.get("metadata") or {}
        if head_meta.get("latest_manifest_id") != first.manifest_id:
            _fail(f"the head names manifest {head_meta.get('latest_manifest_id')!r}, want {first.manifest_id}")
        if manifest_meta.get("source_block_ids") != first.part_ids:
            _fail(f"the manifest names parts {manifest_meta.get('source_block_ids')!r}, want {first.part_ids}")
        if head.get("type") != "checkpoint" or manifest.get("type") != "checkpoint":
            _fail(f"types: head {head.get('type')!r}, manifest {manifest.get('type')!r}")

        # Another conversation with the same text (a branch, GottZ/ctx#344): ctx's own
        # identical-content check answers every part "No change needed" and names the stored
        # block; only the other root's manifest and head are written.
        other = writer.write(messages, root_session_id=OTHER_ROOT, session_id=OTHER_ROOT, budget_s=60.0, host_api=2)
        if other.part_ids != first.part_ids:
            _fail(f"the other root lists other parts: {other.part_ids} vs {first.part_ids}")
        if (other.reused, other.writes) != (parts, 2):
            _fail(f"the other root: reused={other.reused} writes={other.writes}, want {parts} and 2")
        if other.head_id == first.head_id or other.manifest_id == first.manifest_id:
            _fail(f"the other root shares a head or manifest: {other} vs {first}")
        other_manifest = (client.get_block(other.manifest_id).get("block") or {}).get("metadata") or {}
        if (
            other_manifest.get("root_session_id") != OTHER_ROOT
            or other_manifest.get("source_block_ids") != first.part_ids
        ):
            _fail(f"the other root's manifest: {other_manifest!r}")
        part = client.get_block(first.part_ids[0]).get("block") or {}
        if part.get("id") != first.part_ids[0] or "## Direct transcript" not in str(part.get("content") or ""):
            _fail(f"the part {first.part_ids[0]} was not read back: {sorted(part)}")
        part_meta = part.get("metadata") or {}
        if ROOT in str(part.get("content")) or "root_session_id" in part_meta or OTHER_ROOT in str(part.get("content")):
            _fail("a part names a conversation")

        heads = _head_lookups(registry, McpClient, ChainWriter, first)
        passages = _passages(registry, McpClient, ChainWriter, first)
        session_digest = _session_digest_type(client)

        summary = {
            "parts": parts,
            "first": {"writes": first.writes, "reused": first.reused, "lookup": first.lookup},
            "again": {"writes": again.writes, "reused": again.reused, "lookup": again.lookup},
            "other": {"writes": other.writes, "reused": other.reused, "lookup": other.lookup},
            "head": first.head_id,
            "head_lookups": heads,
            "passages": passages,
            "session_digest": session_digest,
        }
        print(json.dumps(summary, sort_keys=True), flush=True)
        return 0
    finally:
        shutdown_mcp_servers()


if __name__ == "__main__":
    raise SystemExit(main())
