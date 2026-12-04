"""The bot's side of Discord (default profile only): the message listener that prepares each message's facts
(``listener``) and the hydration of what a message points at (``hydrate``). Only discord.py objects are used
here (the ``commands.Bot`` Hermes hands to the platform-handler factory), never Hermes core."""
