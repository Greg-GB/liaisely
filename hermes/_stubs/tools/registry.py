"""Recording stub of the Hermes ``tools.registry`` surface (test-only).

The M4 suite (test_provider.py) drives the provider against this stub
instead of a live Hermes runtime: ``register`` records each tool's
registration in the module-level ``REGISTRATIONS`` list instead of
dispatching, and ``registry`` is the instance the provider imports
(``from tools.registry import registry`` — the plan §3 contract).

test_provider.py injects this directory at the front of ``sys.path``,
so the stub wins over any real runtime on the host. That is what keeps
the suite hermetic: it runs in the deployment environment (and CI)
without a Hermes agent, and it cannot drift onto the host's real
registry (LIA-519: the pre-repo stub lived in a container-local
/tmp path, so on a host without it the import fell through to the
deployed runtime's ToolRegistry instance — no module-level
REGISTRATIONS — and 23 of 24 tests errored at fixture setup).
"""

# Each entry: {name, toolset, schema, handler, check_fn, requires_env}
REGISTRATIONS: list = []


class _RecordingRegistry:
    """The registry instance the provider imports and calls .register on."""

    def register(self, name, toolset, schema, handler,
                 check_fn=None, requires_env=()):
        REGISTRATIONS.append({
            "name": name,
            "toolset": toolset,
            "schema": schema,
            "handler": handler,
            "check_fn": check_fn,
            "requires_env": tuple(requires_env),
        })


registry = _RecordingRegistry()
