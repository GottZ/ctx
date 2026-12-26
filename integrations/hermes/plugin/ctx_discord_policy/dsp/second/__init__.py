"""Members' turns in a second Hermes: what connects the gateway to ``dsp.broker``. Switched on per member profile by the
operator's setting ``member_second_hermes``; with no profile named there, nothing in this package runs.

For a member profile ``P`` that is switched on, an apply creates the *front* ``P-front``: a Hermes profile that holds
nothing but what the plugin writes, with no model, no key of a provider and no login. Members' routes lead there. Hermes'
own proxy mode (``gateway.proxy_url``) hands every message the front gets to :mod:`.relay` in the bot profile's copy of the
plugin, and that to the broker, which runs the turn in a second Hermes with ``P``'s model and keys and a folder of its own.
``P`` itself stays as it is: the operator's settings, checked as before; nobody's turn runs there.

* :mod:`.profiles`: which profiles are switched on, their fronts, the port and the keys;
* :mod:`.front`: the front's files, and whether they are still what the plugin wrote;
* :mod:`.mark`: how a message says at the relay whose it is;
* :mod:`.home`: the second Hermes' own configuration, made from ``P``'s;
* :mod:`.history`, :mod:`.history_tool`: the channel-history tool there, and what it may answer from;
* :mod:`.attachments`: what is attached to a message, from the front to the model;
* :mod:`.relay`: from Hermes' proxy mode to the broker and back;
* :mod:`.needs`: what has to be there, and what the operator is told.
"""
