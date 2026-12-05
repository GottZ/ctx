"""``hermes ctx_checkpoint access <status|check|provision|reset-marker>`` (contract, S1).

Operator tools for access-group bindings (design 02 §4.7): ``status`` reads the per-binding status
files without network; ``check`` proves a group's fields (E1 to E7) and names every broken rule with
the expected value; ``provision`` computes scope names and the label, calls ctx's
``keyset-provision`` with ``replace_label`` and a tenant-admin key read from a named variable (never
stored), adds the new key to the target profile's ``.env`` and prints the ``/policy field`` lines
(``--emit-yaml``: the whole group entry); ``reset-marker`` lowers the profile's markers.

Naming (design 02 §3.4): a ctx scope name is 1 to 24 characters of lowercase letters, digits and
inner hyphens (ctx ``scopeNamePattern``). Group names may hold ``_`` and 32 characters: ``_`` becomes
``-``, the edges are cleaned, the text is cut; when the name was changed or cut, its last four
characters are a hash of the original. Collisions are refused. One tenant per operator:
``d<server id in base 36>-k`` and ``d<server id in base 36>-<group part of at most 9>``; one tenant
per community: ``k`` and ``<group>``. The key variable is ``CTX_KEY_<server id>_<PROFILE>`` (profile
upper-cased, ``-`` as ``_``), at most 64 characters (a hash suffix replaces the rest).

S1 state: the forms are final, the functions are inert stubs, and ``memory/cli.py`` does not offer
``access`` yet. The tools cluster (P-E) fills them in and wires the subcommand.
"""

from __future__ import annotations

import re
from collections.abc import Mapping, Sequence

# ctx: go/internal/handler/tenant_manage.go scopeNamePattern (name part of <slug>:<name>).
SCOPE_NAME = re.compile(r"^[a-z0-9](?:[a-z0-9-]{0,22}[a-z0-9])?$")
# Hermes: hermes_cli/access_fields.py ENV_NAME.
ENV_NAME = re.compile(r"^[A-Z][A-Z0-9_]{0,63}$")
KNOWLEDGE = "k"


def scope_layout(scope_id: str, groups: Sequence[str], *, per_community: bool = False) -> Mapping[str, str]:
    """The ctx scope name (name part, no slug) for the server's knowledge scope (key ``"k"``) and for
    each group in *groups*; ``ValueError`` when two map to the same name. S1 stub: ``{}``."""
    return {}


def key_env_name(scope_id: str, profile: str) -> str:
    """The ``.env`` variable holding a restricted group's key on server *scope_id* served by
    *profile*. S1 stub: ``""``."""
    return ""


def run_access(argv: Sequence[str], *, hermes_home: str) -> int:
    """Run ``access <argv...>`` for the home; the exit code. S1 stub: 2 (not available)."""
    return 2


__all__ = ["ENV_NAME", "KNOWLEDGE", "SCOPE_NAME", "key_env_name", "run_access", "scope_layout"]
