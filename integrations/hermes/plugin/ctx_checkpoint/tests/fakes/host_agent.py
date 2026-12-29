"""An agent for the tests that run Hermes' own compaction and prompt code without building an ``AIAgent``."""

from __future__ import annotations

from types import SimpleNamespace

try:  # where Hermes declares the attributes its compaction reads, an agent of the tests has their defaults too
    from agent.compaction.host_defaults import CompactionHostDefaults as _Declared
except ImportError:
    _Declared = object


class HostAgent(SimpleNamespace, _Declared):
    """A namespace of what a test sets, over the defaults Hermes gives every agent."""

    _persist_disabled = False  # ``agent_init``: True only on the fork of the background review
