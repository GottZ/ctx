"""Members' turns in a Hermes process of their own, with a time limit. NOT SWITCHED ON: no hook, command or page of the
plugin starts any of this yet (README, "Members' turns in a process of their own").

One small process, the broker, is started by the gateway and ends with it. For each member profile it keeps one second
Hermes with a home of its own, hands it a member's message over Hermes' documented runs API (``/v1/runs``) and gives
back the answer or a refusal, always within the time limits of :mod:`dsp.broker.settings`. A second Hermes that stops
answering, or a turn in it that does not stop when asked, costs that process and never the gateway.

    gateway ── launch.py ──> main.py (broker) ── second_hermes.py ──> keeper.py ──> inside.py = the second Hermes

* ``launch.py``: what the gateway calls: start the broker, ask whether it runs, end it.
* ``main.py``: the broker process. ``server.py``: what it listens to. ``turns.py``: one turn. ``runs.py``: runs a
  process left behind. ``second_hermes.py``: one member profile's second Hermes: start, end, replace.
* ``keeper.py``: a process between the two that outlives a killed broker just long enough to end the second Hermes.
* ``inside.py`` and ``confine.py``: run in the second Hermes' own process before Hermes is loaded: its limits.
"""
