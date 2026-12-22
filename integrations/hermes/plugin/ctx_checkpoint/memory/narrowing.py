"""Per-request scope narrowing on the client side and the proof of a group binding (design 02 §4.5).

A narrowed client sends ``X-Context-Read-Scopes`` (and ``X-Context-Write-Scope``) on every call and
expects the server's echo ``X-Context-Narrowed: <read,...>;<write>`` on every answer. A binding is
proven by ``whoami`` answers: one narrowed, and for restricted groups one unnarrowed of the same key.
Only the raw answers are remembered (per base URL, key digest and header set: 60 s after success,
15 s after failure); every binding evaluates the rules E2 to E5 and E7 itself, so a proof for one
group never satisfies another's stricter expectation (BP-21).
"""

from __future__ import annotations

import copy
import hashlib
import threading
import time
from collections.abc import Iterable, Mapping
from dataclasses import dataclass, field
from typing import TYPE_CHECKING, Any

if TYPE_CHECKING:  # pragma: no cover - typing only
    from .client import CtxClient

HEADER_READ_SCOPES = "X-Context-Read-Scopes"
HEADER_WRITE_SCOPE = "X-Context-Write-Scope"
HEADER_NARROWED = "X-Context-Narrowed"

# Raw whoami answers are kept this long (seconds) after a success and after a failure.
PROOF_TTL_OK_S = 60.0
PROOF_TTL_FAILED_S = 15.0
# The ctx label column is VARCHAR(100); a longer label hashes the profile part.
LABEL_MAX = 100
# The proof store drops expired answers whenever it has grown to this many entries, and then again
# at twice the entries left: it never holds much more than the (URL, key, header set) triples asked
# in the last minute, at the cost of one pass per doubling.
PROOF_PRUNE_MIN = 256

# E7 (design 02 §3.3): the core toolsets that read files or run commands (hermes-agent
# ``tools/toolsets.py``) and the prefix of the bundles that contain them (``hermes-*``).
E7_FILE_TOOLSETS = frozenset({"terminal", "file", "code_execution", "debugging", "delegation"})
E7_BUNDLE_PREFIX = "hermes-"
# The names of ``.env`` variables that hold a ctx key (design 02 §3.1 ``key``): the profile's
# standard key and every ``CTX_KEY_<...>``. For E7 every one of them but the server's own
# ``CTX_KEY_<scope_id>_<...>`` is a foreign key a file tool could read.
_STANDARD_KEY_NAMES = frozenset({"CTX_KEY", "CTX_API_KEY"})
_KEY_NAME_PREFIXES = ("CTX_KEY_", "CTX_API_KEY_")


@dataclass(frozen=True)
class Narrowing:
    """The narrowing a client sends: ``read`` = the request's read set, in order (1 to 8 scopes);
    ``write`` = its write scope (``None``: the client writes nothing)."""

    read: tuple[str, ...]
    write: str | None = None

    def headers(self) -> dict[str, str]:
        """The request headers of this narrowing."""
        out = {HEADER_READ_SCOPES: ",".join(self.read)}
        if self.write:
            out[HEADER_WRITE_SCOPE] = self.write
        return out

    def echo(self) -> str:
        """The ``X-Context-Narrowed`` value a server answers this narrowing with."""
        return f"{','.join(self.read)};{self.write or ''}"


@dataclass(frozen=True)
class Expect:
    """What a binding expects of the key (design 02 §3.3). ``strict``: the group is restricted (E2
    to E4 apply in full); ``tenant``/``label``: expected values or ``None``; ``env_names``: the
    variable names in the profile's ``.env`` and ``platform_toolsets``: the toolset list of the
    platform in the profile (both for E7); ``scope_id``: the server the binding is for; ``write``:
    the group's write scope (E3: the key's home scope, its write set exactly ``{write}``, its
    unnarrowed read set exactly ``read ∪ {write}``) — the narrowing of a read client carries no write
    scope, so it is named here (``None``: the key's home scope, unrestricted groups only)."""

    narrowing: Narrowing
    strict: bool
    tenant: str | None
    label: str | None
    env_names: tuple[str, ...]
    platform_toolsets: tuple[str, ...]
    scope_id: str
    write: str | None = None


@dataclass(frozen=True)
class VerifyResult:
    """The outcome of ``evaluate``: ``ok`` and, when not, the rules broken (``"E2"`` ...) with the
    expected value per rule (no key value ever)."""

    ok: bool
    failed: tuple[str, ...] = ()
    detail: Mapping[str, str] = field(default_factory=dict)


def key_digest(api_key: str) -> str:
    """The first 16 hex characters of SHA-256 of a key: the only form of a key in caches, status
    files and logs."""
    return hashlib.sha256(str(api_key or "").encode("utf-8")).hexdigest()[:16]


def expected_label(platform: str, scope_id: str, profile: str) -> str:
    """The label a restricted group's key carries (E4): ``hermes:<platform>:<scope_id>:<profile>``;
    past 100 characters ``#`` and 16 hex characters of SHA-256 of the profile name replace the
    profile part. A label still longer than that (an unusually long platform or server id) fits no
    key, so E4 fails for it."""
    label = f"hermes:{platform}:{scope_id}:{profile}"
    if len(label) <= LABEL_MAX:
        return label
    return f"hermes:{platform}:{scope_id}:#{hashlib.sha256(str(profile).encode('utf-8')).hexdigest()[:16]}"


# -- proof store: raw whoami answers per (base URL, key digest, header set) ------------------------


@dataclass(frozen=True)
class _Proof:
    """One remembered ``whoami``: the raw answer, or the failure as (message, status, code).
    ``budget``: for a failure without an answer from the server (connection error, time out), the
    budget it had — it is no answer for a caller with more time left; ``None`` for answers."""

    expires: float
    answer: Mapping[str, Any] | None = None
    failure: tuple[str, int | None, str] | None = None
    budget: float | None = None
    answered_at: float = 0.0  # time.monotonic() when the server gave the answer

    def serves(self, now: float, left: float) -> bool:
        """Whether this proof answers a caller with ``left`` seconds of budget at ``now``."""
        return self.expires > now and (self.budget is None or left <= self.budget)


class _Answer(dict):
    """A raw ``whoami`` answer as :func:`whoami_raw` and :func:`received` return it: a plain mapping, which
    also knows when the server gave it (``answered_at``, ``time.monotonic()``) — a remembered answer keeps
    the time of its request (:func:`answered_at`)."""

    __slots__ = ("answered_at",)

    def __init__(self, answer: Mapping[str, Any], at: float) -> None:
        super().__init__(answer)
        self.answered_at = at


def received(answer: Mapping[str, Any]) -> Mapping[str, Any]:
    """*answer*, a ``whoami`` answer that has just come back, stamped with now (:func:`answered_at`): what is
    read off it later, after a wait, is still as old as the answer."""
    return _Answer(answer, time.monotonic())


def answered_at(answer: Any) -> float | None:
    """When the server gave a raw answer of :func:`whoami_raw` or :func:`received` (``time.monotonic()``);
    None for any other mapping."""
    return answer.answered_at if isinstance(answer, _Answer) else None


_PROOFS: dict[tuple[str, str, str], _Proof] = {}
_PROOFS_LOCK = threading.Lock()
_next_prune = PROOF_PRUNE_MIN
# Slots whose whoami is on its way: the callers that find one wait for it instead of asking too.
_ASKING: dict[tuple[str, str, str], threading.Event] = {}


def _remember(slot: tuple[str, str, str], proof: _Proof) -> None:
    global _next_prune
    with _PROOFS_LOCK:
        _PROOFS[slot] = proof
        if len(_PROOFS) >= _next_prune:
            now = time.monotonic()
            for stale in [s for s, p in _PROOFS.items() if p.expires <= now]:
                del _PROOFS[stale]
            _next_prune = max(PROOF_PRUNE_MIN, 2 * len(_PROOFS))


def whoami_raw(client: CtxClient, *, narrowed: bool, budget_s: float) -> Mapping[str, Any]:
    """The raw ``whoami`` answer of *client* (narrowed: with its headers; else the same key without
    them), from the proof store or the server within *budget_s* (the call's whole bound, its one
    429 retry included); a failure is remembered 15 s and raised as ``CtxApiError``.

    The store is a state of the credentials, not of a binding: its slot is (base URL, key digest,
    header set), so every binding with the same key and narrowing reads the same raw answer and
    judges it itself (:func:`evaluate`). Callers that miss the store together ask once: the others
    wait for that answer within their own budget. What the server answered (an identity, a refusal,
    a failure envelope) is remembered for every caller; a call that got no answer (connection error,
    time out) only for callers with no more time than it had, so a caller with a short budget never
    takes the proof from one with time left; a refusal of the client itself (off after a lost
    narrowing, a binding no longer current) and a budget used up before the call are the caller's
    and never touch the store. ``ValueError`` for a narrowed proof of a client without a narrowing."""
    from .client import CtxApiError, is_failure_envelope, response_code

    narrowing = client.narrowing
    if narrowed and narrowing is None:
        raise ValueError("a narrowed proof needs a client built with a narrowing")
    if client.narrowing_lost:
        raise client.narrowing_lost_error()
    slot = (client.base_url, client.key_digest, narrowing.echo() if narrowed and narrowing else "")
    deadline = time.monotonic() + budget_s
    while True:
        with _PROOFS_LOCK:
            proof = _PROOFS.get(slot)
            now = time.monotonic()
            fresh = proof is not None and proof.serves(now, deadline - now)
            asking = None if fresh else _ASKING.get(slot)
            if not fresh and asking is None:
                asking = _ASKING[slot] = threading.Event()
                break
        if fresh:
            if proof.failure is not None:
                message, status, code = proof.failure
                raise CtxApiError(message, status=status, code=code)
            return _Answer(copy.deepcopy(dict(proof.answer or {})), proof.answered_at)
        left = deadline - time.monotonic()
        if left <= 0 or not asking.wait(left):
            raise CtxApiError("connection error: timed out")  # this caller's budget, not the server's answer
    try:
        budget = deadline - time.monotonic()
        if budget <= 0:
            raise CtxApiError("connection error: timed out")  # nothing sent, nothing remembered
        answered = False
        try:
            answer = client.whoami(timeout=budget, unnarrowed=not narrowed)
            answered = True
            if is_failure_envelope(answer):
                error = answer.get("error") if isinstance(answer, dict) else None
                raise CtxApiError(
                    f"whoami answered no identity: {str(error or 'no answer')[:300]}", code=response_code(answer)
                )
        except CtxApiError as exc:
            # An answer of the server (a refusal, an answer without the echo: they carry the answer's
            # status; a failure envelope) holds for every caller. No answer within this caller's
            # budget holds for callers with no more time. A refusal of the client itself carries a
            # code and no status (off after a lost narrowing, a binding no longer current): never.
            failure = (str(exc), exc.status, exc.code)
            expires = time.monotonic() + PROOF_TTL_FAILED_S
            if answered or exc.status is not None:
                _remember(slot, _Proof(expires=expires, failure=failure))
            elif not exc.code:
                _remember(slot, _Proof(expires=expires, failure=failure, budget=budget))
            raise
        at = time.monotonic()
        _remember(slot, _Proof(expires=at + PROOF_TTL_OK_S, answer=copy.deepcopy(dict(answer)), answered_at=at))
        return _Answer(copy.deepcopy(dict(answer)), at)
    finally:
        with _PROOFS_LOCK:
            _ASKING.pop(slot, None)
        asking.set()


def reset_proofs() -> None:
    """Forget every remembered ``whoami`` answer (tests, ``access check``)."""
    global _next_prune
    with _PROOFS_LOCK:
        _PROOFS.clear()
        _next_prune = PROOF_PRUNE_MIN


# -- the rules, pure ------------------------------------------------------------------------------


def _scopes(value: Any) -> tuple[str, ...] | None:
    """A list of scope names as a tuple, ``None`` when it is not a list of strings."""
    if not isinstance(value, list) or not all(isinstance(item, str) for item in value):
        return None
    return tuple(value)


def _foreign_keys(env_names: Iterable[str], scope_id: str) -> list[str]:
    """The ctx key variables of *env_names* that are not the server's own key: every one but a single
    ``CTX_KEY_<scope_id>_...`` (the profile's key for this server). A second variable of the same
    server belongs to another profile (or is a leftover of a renamed one), so then all of them count."""
    own = f"CTX_KEY_{str(scope_id).upper()}_"
    keys = [
        str(name) for name in env_names if str(name) in _STANDARD_KEY_NAMES or str(name).startswith(_KEY_NAME_PREFIXES)
    ]
    mine = [name for name in keys if name.startswith(own)]
    return keys if len(mine) > 1 else [name for name in keys if not name.startswith(own)]


def evaluate(raw_narrowed: Mapping[str, Any], raw_unnarrowed: Mapping[str, Any] | None, expect: Expect) -> VerifyResult:
    """E2 to E5 and E7 over raw answers, pure, without network (design 02 §3.3).

    E5 (every binding): the narrowed answer reports exactly the narrowing sent. E2: the tenant, when
    expected, in every answer; restricted (``strict``) also ``admin: false`` and ``role: member`` in the
    unnarrowed answer (a narrowed answer always reports member and no admin) and ``scope_narrowing:
    required`` in both (each answer comes from its own slot of the proof store). E3: the group's write
    scope is the key's home; restricted also the key's write set exactly ``{write}``, its unnarrowed
    read set exactly ``read ∪ {write}`` and ``confirm_writes`` off; unrestricted the read set within
    the key's. E4: the label, when expected, and always for
    restricted groups. E7 (restricted): no foreign ctx key in the ``.env`` while the platform's
    toolsets read files or run commands. Restricted groups need an unnarrowed answer that reports no
    narrowing (and is of the same key, when both answers name it); without one E2 to E4 fail. A
    missing or malformed field fails its rule.

    A restricted group is proven through its read narrowing, ``Narrowing(read=<group read>)`` without
    a write scope, with ``write`` naming the group's write scope (a strict expectation that carries a
    narrowing with a write scope fails E3: E3 needs the group's read set, which a write client's
    narrowing does not carry). The write and the store client of a binding prove their own narrowing
    with ``strict=False`` (E5, and E3's home scope for the write client) next to that group proof."""
    broken: dict[str, list[str]] = {}

    def fail(rule: str, text: str) -> None:
        broken.setdefault(rule, []).append(text)

    narrowed = raw_narrowed if isinstance(raw_narrowed, Mapping) else {}
    unnarrowed = raw_unnarrowed if isinstance(raw_unnarrowed, Mapping) else None
    read = tuple(expect.narrowing.read)
    write = expect.write
    answers = [narrowed] if unnarrowed is None else [narrowed, unnarrowed]

    # E5: the narrowing the server applied is the one sent.
    applied = narrowed.get("narrowed")
    if not isinstance(applied, Mapping):
        fail("E5", "the narrowed whoami reports no narrowing (ctx without per-request narrowing)")
    else:
        if _scopes(applied.get("read")) != read:
            fail("E5", f"narrowed read scopes {','.join(read)}")
        if applied.get("write") != (expect.narrowing.write or ""):
            fail("E5", f"narrowed write scope {expect.narrowing.write or '(none)'}")

    # The unnarrowed answer of a restricted group must be one: E2 to E4 judge the key itself.
    key_answer: Mapping[str, Any] | None = unnarrowed
    if expect.strict and (
        unnarrowed is None
        or "narrowed" not in unnarrowed
        or unnarrowed.get("narrowed") is not None
        or _other_key(narrowed, unnarrowed)
    ):
        missing = "an unnarrowed whoami of the key"
        fail("E2", missing)
        fail("E3", missing)
        fail("E4", missing)
        key_answer = None

    # E2: tenant, and for restricted groups no admin, member role, narrowing required.
    if expect.tenant is None:
        if expect.strict:
            fail("E2", "a tenant for the group")
    elif any(answer.get("tenant_slug") != expect.tenant for answer in answers):
        fail("E2", f"tenant {expect.tenant}")
    if expect.strict and key_answer is not None:
        if key_answer.get("admin") is not False:
            fail("E2", "admin false")
        if key_answer.get("role") != "member":
            fail("E2", "role member")
    # Both answers report the key's scope_narrowing, and each comes from its own slot of the proof store
    # (one can be remembered from before the key changed): a restricted proof needs both to say it.
    judged = [answer for answer in (narrowed, key_answer) if answer is not None]
    if expect.strict and any(answer.get("scope_narrowing") != "required" for answer in judged):
        fail("E2", "scope_narrowing required")

    # E3: the write scope is the key's home; restricted: the key's sets exactly the group's.
    if write is None:
        if expect.strict:
            fail("E3", "a write scope for the group")
    elif any(answer.get("home_scope") != write for answer in answers):
        fail("E3", f"home scope {write}")
    if expect.strict:
        if expect.narrowing.write is not None:
            fail("E3", "the group proven through its read narrowing (no write scope in it)")
        if write is not None and write in read:
            fail("E3", f"write scope {write} outside the read scopes")
        if key_answer is not None and write is not None:
            if _scopes(key_answer.get("write_scopes")) is None or set(key_answer["write_scopes"]) != {write}:
                fail("E3", f"write scopes exactly {write}")
            wanted = {*read, write}
            if _scopes(key_answer.get("read_scopes")) is None or set(key_answer["read_scopes"]) != wanted:
                fail("E3", f"read scopes exactly {','.join(sorted(wanted))}")
            if key_answer.get("confirm_writes") is not False:
                fail("E3", "confirm_writes false")
    elif unnarrowed is not None:
        known = _scopes(unnarrowed.get("read_scopes"))
        if known is None or not set(read) <= set(known):
            fail("E3", f"read scopes within the key's: {','.join(read)}")

    # E4: the label names the server and the serving profile.
    if expect.label is None:
        if expect.strict:
            fail("E4", "a label for the key")
    else:
        labelled = [key_answer] if expect.strict else answers
        if any(answer is not None and answer.get("label") != expect.label for answer in labelled):
            fail("E4", f"label {expect.label}")

    # E7: no foreign ctx key in the profile's .env while its tools read files or run commands.
    if expect.strict:
        foreign = _foreign_keys(expect.env_names, expect.scope_id)
        tools = [
            name
            for name in expect.platform_toolsets
            if name in E7_FILE_TOOLSETS or str(name).startswith(E7_BUNDLE_PREFIX)
        ]
        if foreign and tools:
            fail("E7", f"no ctx key of another server or profile next to the toolsets {','.join(sorted(tools))}")

    if not broken:
        return VerifyResult(ok=True)
    failed = tuple(rule for rule in ("E2", "E3", "E4", "E5", "E7") if rule in broken)
    return VerifyResult(ok=False, failed=failed, detail={rule: "; ".join(broken[rule]) for rule in failed})


def _other_key(narrowed: Mapping[str, Any], unnarrowed: Mapping[str, Any]) -> bool:
    """Do the two answers name different keys (``api_key_id``, when both carry one)?"""
    one, two = narrowed.get("api_key_id"), unnarrowed.get("api_key_id")
    return bool(one) and bool(two) and one != two


__all__ = [
    "HEADER_NARROWED",
    "HEADER_READ_SCOPES",
    "HEADER_WRITE_SCOPE",
    "LABEL_MAX",
    "PROOF_TTL_FAILED_S",
    "PROOF_TTL_OK_S",
    "Expect",
    "Narrowing",
    "VerifyResult",
    "answered_at",
    "evaluate",
    "expected_label",
    "key_digest",
    "received",
    "reset_proofs",
    "whoami_raw",
]
