"""Settings panels of ``/policy``, one module each. Importing this package registers them.

Add a panel: create ``pages/<name>.py`` following :mod:`.identity` (a policy-file setting) or :mod:`.channels`
(a setting that changes Hermes' configuration) and import it below.
"""

from . import channels, guidance, identity, lanes, managers, operator_lane, profile, role  # noqa: F401
