"""HTTP backend of the Hermes settings page, framework-free.

``dashboard/plugin_api.py`` (mounted by Hermes behind its dashboard sign-in) carries these handlers with
FastAPI; nothing here imports FastAPI or Hermes at import time. The page edits only the plain settings of the
policy store (``store.ops``, ``PolicyStore.update``) and the plugin's settings in the default profile's
``config.yaml`` (``hermes_api.set_plugin_settings``); it never writes Hermes' routing or admission
configuration, which only an operator's action writes (``dsp.manage``).
"""
