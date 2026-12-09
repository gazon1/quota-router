"""Test setup: allow importing alias_slice_plugin without litellm installed.

The plugin imports RoutingContext from litellm at module load; for unit tests we
stub that module so tests run without docker/litellm.
"""

from __future__ import annotations

import sys
import types


def _install_litellm_stub() -> None:
    if "litellm" in sys.modules:
        return
    litellm = types.ModuleType("litellm")
    litellm_types = types.ModuleType("litellm.types")
    litellm_router = types.ModuleType("litellm.types.router")

    class RoutingContext:
        """Minimal stand-in for litellm.types.router.RoutingContext."""

        def __init__(self, candidate_models=None, metadata=None):
            self.candidate_models = list(candidate_models or [])
            self.metadata = dict(metadata or {})

    litellm_router.RoutingContext = RoutingContext
    litellm.types = litellm_types
    litellm_types.router = litellm_router
    sys.modules["litellm"] = litellm
    sys.modules["litellm.types"] = litellm_types
    sys.modules["litellm.types.router"] = litellm_router


_install_litellm_stub()
