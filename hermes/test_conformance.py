"""conformance.py — the watcher conformance kit's hermes harness (LIA-991,
docs/watcher-conformance.md §8).

The shared fixture corpus (docs/watcher-conformance/fixtures/*.json) is DATA:
the same fixtures drive the opencode runner (opencode-plugin/tests/
conformance.test.ts) and the pi runner (pi/test/conformance.test.mjs). This
harness drives the REAL watcher (hermes/watcher.py — WakeWatcher, loaded by
path so no package layout is assumed) against a scripted stub client and a
synchronous recording deliverer, and asserts the corpus: the ordered
deliveries, the per-event verdicts, the final cursor, and the suppression
count.

The divergence registry (contract §9) is honored, not hidden: hermes has no
episode state (D2) — a burst delivers every event, a stamped class does not
exist, and the restart class (F2) / same-turn class (F5) apply to opencode/pi
only (the fixture omits ``hermes`` from those expects). Where this harness's
observations differ from the TS runners', the fixture records it per-adapter.

Run from the repo root: ``python -m pytest hermes/test_provider.py
hermes/test_conformance.py -v`` (the hermes half of the standing bar).
"""

from __future__ import annotations

import importlib.util
import json
import re
import threading
import time
from pathlib import Path

import pytest

HERE = Path(__file__).resolve().parent
FIXTURES_DIR = HERE.parent / "docs" / "watcher-conformance" / "fixtures"
AGENT = "hermes"

# Load the watcher under test by path (the suite is hermetic: the in-repo
# code is the surface under test, no host runtime involved).
_spec = importlib.util.spec_from_file_location("liaisely_watcher_under_test", HERE / "watcher.py")
_watcher_mod = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(_watcher_mod)
WakeWatcher = _watcher_mod.WakeWatcher


def _substitute_self(v):
    """The <self> parameterization: every placeholder becomes this adapter's
    agent name (the runner contract, docs/watcher-conformance.md §8)."""
    if isinstance(v, str):
        return v.replace("<self>", AGENT)
    if isinstance(v, list):
        return [_substitute_self(x) for x in v]
    if isinstance(v, dict):
        return {k: _substitute_self(x) for k, x in v.items()}
    return v


def _load_fixtures():
    out = []
    for f in sorted(FIXTURES_DIR.glob("*.json")):
        fx = _substitute_self(json.loads(f.read_text()))
        out.append(fx)
    return out


_FIXTURES = _load_fixtures()
_CASES = [fx for fx in _FIXTURES if "hermes" in fx.get("expect", {})]


class _StubClient:
    """The board's REST events face, scripted from the fixture: prime (the
    fresh install snapshots to the feed head — stale wakes are never
    re-injected), then polls that serve every published event with
    seq > since plus its wakes. An idle poll blocks briefly (the long-poll's
    shape) until a batch publishes or the run stops."""

    def __init__(self, fx):
        self.fx = fx
        self.published = 0
        self.stopped = threading.Event()

    def _head(self):
        if self.published:
            return max(b["last_seq"] for b in self.fx["batches"][: self.published])
        return self.fx["baseline_seq"]

    def _ready(self, since):
        events = [
            e
            for b in self.fx["batches"][: self.published]
            for e in b["events"]
            if e["seq"] > since
        ]
        events.sort(key=lambda e: e["seq"])
        return events

    def call(self, method, path, timeout=None):
        m = re.search(r"since=(\d+)", path)
        since = int(m.group(1)) if m else 0
        # The prime: a snapshot to the board's current last seq (the watcher's
        # _prime) — history is stale and is never re-injected.
        if since == 0 and "timeout=0" in path and self.published == 0:
            return json.dumps({"items": [], "last_seq": self.fx["baseline_seq"], "wakes": {}})
        # The long-poll shape: wait briefly for new events, then answer idle.
        deadline = time.time() + 1.0
        while True:
            events = self._ready(since)
            if events or self.stopped.is_set() or time.time() > deadline:
                break
            time.sleep(0.005)
        wakes = {}
        for b in self.fx["batches"][: self.published]:
            for k, v in b["wakes"].items():
                if int(k) > since:
                    wakes[k] = v
        return json.dumps({"items": self._ready(since), "last_seq": self._head(), "wakes": wakes})


def _wait_until(cond, timeout_s=5.0):
    start = time.time()
    while not cond():
        if time.time() - start > timeout_s:
            raise AssertionError("wait_until timed out")
        time.sleep(0.005)


def _run_fixture(fx):
    """Drive one fixture through the real watcher; return (watcher, calls)."""
    client = _StubClient(fx)
    calls = []

    def deliver(pack):
        seq = (pack.get("reason") or {}).get("seq")
        key = "{}|{}".format(pack.get("target"), (pack.get("task") or {}).get("key"))
        calls.append({"seq": seq, "key": key, "instance": 1})

    stop_flag = threading.Event()
    w = WakeWatcher(
        client,
        AGENT,
        deliver=deliver,
        poll_timeout_s=1,
        backoff_s=(0.01,),
        stop=stop_flag.is_set,
        wake_filter=fx.get("config", {}).get("wakeFilter", "off"),
    )
    t = threading.Thread(target=w.run, daemon=True)
    t.start()

    # The prime completes: the cursor sits at the fixture's baseline head.
    _wait_until(lambda: w.cursor >= fx["baseline_seq"])

    for batch in fx["batches"]:
        client.published += 1
        wait = batch.get("wait_after") or {}
        if "cursor_gte" in wait:
            _wait_until(lambda: w.cursor >= wait["cursor_gte"])
        if "deliveries_gte" in wait:
            _wait_until(lambda: len(calls) >= wait["deliveries_gte"])
        # hermes delivers synchronously inside the poll iteration: a short
        # settle lets the last delivery land before the next phase.
        time.sleep(0.03)

    fw = fx.get("final_wait") or {}
    if "cursor_gte" in fw:
        _wait_until(lambda: w.cursor >= fw["cursor_gte"])
    time.sleep(0.1)
    client.stopped.set()
    stop_flag.set()
    t.join(timeout=5)
    return w, calls


def _derive_verdicts(fx, delivered_seqs):
    """The runner contract's hermes derivation (§7): a wake addressed to this
    agent is either delivered or filter-suppressed — hermes has no other skip
    class (no episode state, D2)."""
    out = {}
    for batch in fx["batches"]:
        for seq_str, pack in batch["wakes"].items():
            if pack.get("target") != AGENT:
                continue
            seq = int(seq_str)
            out[str(seq)] = "delivered" if seq in delivered_seqs else "suppressed-filter"
    return out


@pytest.mark.parametrize("fx", _CASES, ids=[fx["id"] for fx in _CASES])
def test_conformance(fx):
    w, calls = _run_fixture(fx)
    expected = fx["expect"]["hermes"]

    # The deliveries, in order (seq, episode key, instance).
    assert calls == expected["deliveries"], f"deliveries: {json.dumps(calls)}"

    # The verdicts (DOC-3 vocabulary, hermes derivation).
    verdicts = _derive_verdicts(fx, {c["seq"] for c in calls})
    assert verdicts == expected["verdicts"], f"verdicts: {json.dumps(verdicts)}"

    # The cursor (receipt-advanced) and the accounting surfaces.
    assert w.cursor == expected["cursor"], f"cursor: {w.cursor}"
    assert len(calls) == expected["sessions"], "session count"
    assert w.suppressed == expected["suppressed"], "suppression count"
