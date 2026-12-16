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
from datetime import datetime, timezone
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

# The digest harness (the §5 overflow amendment's sink side): the REAL digest
# machinery (ReceiptSink.maybe_digest + the buffer/marker constants), loaded
# by path the same way.
_rspec = importlib.util.spec_from_file_location("liaisely_receipts_under_test", HERE / "receipts.py")
_receipts_mod = importlib.util.module_from_spec(_rspec)
_rspec.loader.exec_module(_receipts_mod)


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
# The feed-side classes drive the watcher harness; the sink-side class
# (digest-fixture/v1) drives the digest harness below (§8 dispatch).
_CASES = [fx for fx in _FIXTURES
          if fx.get("$schema") == "watcher-fixture/v1" and "hermes" in fx.get("expect", {})]
_DIGEST_CASES = [fx for fx in _FIXTURES
                 if fx.get("$schema") == "digest-fixture/v1" and "hermes" in fx.get("expect", {})]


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


# --- the digest-overflow class (digest-fixture/v1, §8) --------------------------------
#
# The SINK side of the §5 overflow amendment (DOC-3 v4): materialize the
# fixture's busy-day seed into the adapter's buffer (the §8 materialization
# law — identical across the three runners), run the REAL digest entry point
# (ReceiptSink.maybe_digest) with a stub board, and assert the per-adapter
# expect block: hermes's transport is the OVERFLOW NOTE — one postable body
# listing what fits, the remainder staying buffered to ride the next digest.


class _DigestStubClient:
    """The board's comment face for the digest harness: the fold's GET is
    served empty (the fixture carries no attestations), POSTs are recorded."""

    def __init__(self):
        self.posts = []

    def call(self, method, path, body=None, **kw):
        if method == "POST" and isinstance(body, dict) and "body" in body:
            self.posts.append(body["body"])
            return json.dumps({})
        return json.dumps({"items": [], "next_cursor": ""})


def _materialize_digest_seed(fx):
    """The §8 materialization law — identical across the three runners."""
    s = fx["seed"]
    out = []
    for i in range(s["count"]):
        verdict = s["verdicts"][i % len(s["verdicts"])]
        out.append({
            "receipt": 1,
            "episode": s["episodePattern"].replace("{i}", str(i)),
            "seq": s["seqBase"] + i,
            "verdict": verdict,
            "completed": verdict == "delivered",
            "session": None,
            "build": s["build"],
            "at": f"{s['day']}T12:00:00.000Z",
            "reason": s["reason"],
            "surfacing": "unknown",
        })
    return out


@pytest.mark.parametrize("fx", _DIGEST_CASES, ids=[fx["id"] for fx in _DIGEST_CASES])
def test_digest_overflow(fx, tmp_path):
    expected = fx["expect"]["hermes"]
    seed = _materialize_digest_seed(fx)
    (tmp_path / _receipts_mod.BUFFER_FILE).write_text(
        "".join(json.dumps(r) + "\n" for r in seed))

    fixed_ms = int(datetime.strptime(f"{fx['seed']['day']}T12:00:00",
                                     "%Y-%m-%dT%H:%M:%S")
                   .replace(tzinfo=timezone.utc).timestamp() * 1000)
    client = _DigestStubClient()
    sink = _receipts_mod.ReceiptSink(
        client=client, board="liaisely", row="digest-carrier", agent=AGENT,
        build=fx["seed"]["build"], instance="1:test", wake_filter="off",
        state_dir=str(tmp_path), now=lambda: fixed_ms)
    assert sink.maybe_digest(True) is True, "the digest posts"

    # Exactly one digest post for the day (hermes's transport: the capped
    # single body + the overflow note — NOT a series).
    assert len(client.posts) == expected["posts"]["exactly"], \
        f"posts: {len(client.posts)}"
    body = client.posts[0]

    # Postable: the board's cap (UTF-8 bytes) and the digest's own cap.
    assert len(body.encode("utf-8")) <= fx["expect"]["maxBodyBytes"], \
        f"body must be postable (<= {fx['expect']['maxBodyBytes']} bytes), got {len(body.encode('utf-8'))}"
    assert len(body) <= fx["expect"]["digestCap"], \
        f"body must respect the digest cap ({fx['expect']['digestCap']}), got {len(body)}"

    # The header + the visible split (the overflow note).
    assert body.startswith(expected["headerPrefix"]), "the digest header"
    m = re.search(r"… (\d+) more receipt\(s\) buffered", body)
    assert m, "the overflow note is present"
    n_overflow = int(m.group(1))
    assert expected["overflowMarker"] in body
    assert n_overflow > 0 if expected["overflowNonZero"] else True, \
        "a busy day overflows — the note is not decorative"

    # listed + overflow = the seed — nothing silently dropped.
    listed = [json.loads(line) for line in body.split("\n") if line.startswith('{"receipt"')]
    assert len(listed) + n_overflow == len(seed), \
        f"listed ({len(listed)}) + overflow ({n_overflow}) != seed ({len(seed)})"
    seqs = [r["seq"] for r in listed]
    assert seqs == sorted(seqs), "listed receipts are in seq order"

    # The remainder stays buffered — it rides the NEXT digest (the overflow
    # law), and it is the seq-ordered TAIL of the seed.
    remaining = _receipts_mod.read_receipt_buffer(str(tmp_path))
    assert len(remaining) == n_overflow, f"remainder buffered: {len(remaining)}"
    base = fx["seed"]["seqBase"]
    assert [r["seq"] for r in remaining] == list(range(base + len(listed), base + len(seed))), \
        "the remainder is the seed's tail"
