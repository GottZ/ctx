"""Per-request scope narrowing on the client side and the proof of a group binding (contract, S1).

A narrowed client sends ``X-Context-Read-Scopes`` (and ``X-Context-Write-Scope``) on every call and
expects the server's echo ``X-Context-Narrowed: <read,...>;<write>`` on every answer. A binding is
proven by ``whoami`` answers: one narrowed, and for restricted groups one unnarrowed of the same key.
Only the raw answers are remembered (per base URL, key digest and header set: 60 s after success,
15 s after failure); every binding evaluates the rules E2 to E5 and E7 itself, so a proof for one
group never satisfies another's stricter expectation.

S1 state: the data forms are final, the functions are inert stubs (nothing calls them yet). The
client cluster (P-A) fills them in.
"""

from __future__ import annotations

import hashlib
from collections.abc import Mapping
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
    profile part. S1 stub: ``""``."""
    return ""


def whoami_raw(client: CtxClient, *, narrowed: bool, budget_s: float) -> Mapping[str, Any]:
    """The raw ``whoami`` answer of *client* (narrowed: with its headers; else the same key without
    them), from the proof store or the server within *budget_s*; a failure is remembered 15 s and
    raised as ``CtxApiError``. S1 stub: an empty answer."""
    return {}


def evaluate(raw_narrowed: Mapping[str, Any], raw_unnarrowed: Mapping[str, Any] | None, expect: Expect) -> VerifyResult:
    """E2 to E5 and E7 over raw answers, pure, without network. S1 stub: not proven."""
    return VerifyResult(ok=False, failed=("E5",), detail={"E5": "narrowing is not available"})


def reset_proofs() -> None:
    """Forget every remembered ``whoami`` answer (tests, ``access check``). S1 stub: no-op."""
    return None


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
    "evaluate",
    "expected_label",
    "key_digest",
    "reset_proofs",
    "whoami_raw",
]
