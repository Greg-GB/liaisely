"""Liaisely board plugin (Hermes Agent) — package marker + entry point.

The Hermes plugin loader imports this directory as a package and calls
``register(ctx)``. The 16 board tools (claim / work / done loop, events, review
gates) are defined and wired in ``provider.py``. See provider.py for the config
shape (``plugins.liaisely``) and the board wire contract.
"""

from .provider import register  # noqa: F401

__all__ = ["register"]
