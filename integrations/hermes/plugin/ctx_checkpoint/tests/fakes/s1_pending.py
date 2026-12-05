"""Clusters whose red S1 tests are still shielded (``tests/conftest.py`` gives each test marked
``access_cluster(<c>)`` with ``c`` listed here a strict xfail). Switching a cluster on = deleting
its line. ``CTX_S1_UNSHIELD=1`` lifts the shield for every cluster (the red proof)."""

S1_PENDING = frozenset(
    {
        "P-A",
        "P-B",
        "P-C",
        "P-D",
        "P-E",
        "P-F",
        "P-G",
    }
)
