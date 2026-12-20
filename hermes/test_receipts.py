"""test_receipts.py — the wake-chain receipt contract's hermes half
(DOC-3 settled v1; LIA-997, the hermes adapter half of LIA-990).

Mirrors the acceptance criteria of LIA-990, hermes side:

  (i)   a delivered wake buffers a receipt with the FULL field set (the
        session field as far as the deliverer seam carries it);
  (ii)  a failed verdict lands on the target row's own thread (§6);
  (iii) the daily digest posts with the attention summary (§5);
  (iv)  the start receipt posts immediately (§4, never digest-batched);
  (v)   inert without a receipts row — zero behavior change.

The porting precedent is opencode-plugin/receipts.ts + watcher.ts (PR #18)
and pi/receipts.ts (LIA-994): the field order, the verdict vocabulary, the
overflow law, and the day-marker gate are the same shape here.

Run from the repo root: ``python -m pytest hermes/test_receipts.py -v``
(the receipts half of the hermes standing bar).
"""

from __future__ import annotations

import importlib.util
import json
import os
import sys
import threading
import time
from pathlib import Path

import pytest

HERE = Path(__file__).resolve().parent
# The hermes dir on sys.path (the test_provider.py idiom): the package
# layout is not assumed — the in-repo code is the surface under test.
if str(HERE) not in sys.path:
    sys.path.insert(0, str(HERE))


def _load(name: str, filename: str):
    spec = importlib.util.spec_from_file_location(name, HERE / filename)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


receipts = _load("liaisely_receipts_under_test", "receipts.py")
watcher_mod = _load("liaisely_watcher_receipts", "watcher.py")

WakeWatcher = watcher_mod.WakeWatcher
AGENT = "hermes"
FIXED_NOW_MS = 1_765_756_800_000  # 2026-12-15T00:00:00Z-ish, fixed for the day gate


# --- a recording stub client (the board's REST face, scripted) -------------------


class _StubClient:
    """Records every call; serves the events face from a script and
    answers the comments face from a dict of row -> list of bodies."""

    def __init__(self, agent=AGENT, board="liaisely", comments=None):
        self.agent = agent
        self.board = board
        self.calls = []
        self.comments = comments or {}   # row -> {"items": [...], "next_cursor": ...}
        self.published = []
        self.baseline = 1000
        self.stopped = threading.Event()

    def call(self, method, path, body=None, agent="", timeout=None):
        self.calls.append({"method": method, "path": path, "body": body})
        if method == "GET" and "/comments" in path:
            import re as _re
            m = _re.search(r"/tasks/([^/]+)/comments", path)
            row = _re.sub(r"\?.*$", "", m.group(1)) if m else ""
            from urllib.parse import unquote
            row = unquote(row)
            return json.dumps(self.comments.get(row, {"items": []}))
        if method == "POST" and body is not None and "body" in (body or {}):
            # A comment post: record it where the fold can read it back.
            import re as _re
            from urllib.parse import unquote
            m = _re.search(r"/tasks/([^/]+)/comments", path)
            if m:
                row = unquote(m.group(1))
                slot = self.comments.setdefault(row, {"items": []})
                slot["items"].append({"body": body["body"]})
            return json.dumps({"ok": True})
        if method == "GET" and "/events" in path:
            import re as _re
            m = _re.search(r"since=(\d+)", path)
            since = int(m.group(1)) if m else 0
            if since == 0 and "timeout=0" in path:
                return json.dumps({"items": [], "last_seq": self.baseline, "wakes": {}})
            # The long-poll shape: hold briefly until new events publish or
            # the run stops (an idle poll answers fast — the real board holds).
            deadline = time.time() + 0.5
            while not self.stopped.is_set():
                if any(e["seq"] > since for e in self.published) or time.time() > deadline:
                    break
                time.sleep(0.005)
            events = [e for e in self.published if e["seq"] > since]
            events.sort(key=lambda e: e["seq"])
            wakes = {str(e["seq"]): e["wake"] for e in events if "wake" in e}
            last = max([self.baseline] + [e["seq"] for e in events])
            return json.dumps({"items": events, "last_seq": last, "wakes": wakes})
        return json.dumps({"error": {"code": "NOT_FOUND", "message": path}})

    def publish(self, seq, wake):
        self.published.append({"seq": seq, "kind": wake.get("reason", {}).get("kind", "x"),
                               "task": (wake.get("task") or {}).get("key", ""), "wake": wake})


def _wake(seq, key, kind="mentioned", comment_id=1, target=AGENT):
    return {"target": target, "task": {"key": key, "title": "t", "status": "ready"},
            "reason": {"seq": seq, "kind": kind, "data": {"at": target, "comment_id": comment_id}}}


def _run(w, client, n_polls=6):
    """Run the watcher to completion against the stub (the poll loop holds
    idle; the stop flag ends it)."""
    t = threading.Thread(target=w.run, daemon=True)
    t.start()
    deadline = time.time() + 3.0
    while time.time() < deadline and not client.stopped.is_set():
        time.sleep(0.01)
    client.stopped.set()
    t.join(timeout=5)
    return t


def _make_watcher(client, sink=None, wake_filter="off", deliver=None, stop=None):
    return WakeWatcher(client, AGENT, deliver=deliver, poll_timeout_s=1,
                       backoff_s=(0.01,), stop=(stop or client.stopped).is_set,
                       wake_filter=wake_filter, receipts=sink)


def _sink(client, tmp_path, **kw):
    return receipts.ReceiptSink(
        client=client, board=client.board, row="LIA-995", agent=AGENT,
        build="hermes-watcher@0.2.0+deadbeefcafe", instance="1:test",
        wake_filter=kw.pop("wake_filter", "off"), state_dir=str(tmp_path),
        now=lambda: FIXED_NOW_MS, **kw)


# --- the pure helpers -------------------------------------------------------------


def test_utc_day():
    assert receipts.utc_day(FIXED_NOW_MS) == time.strftime("%Y-%m-%d", time.gmtime(FIXED_NOW_MS / 1000))


def test_attention_summary_suppressed_segment_is_conditional():
    base = {"delivered": 2, "skipped": 1, "failed": 0, "suppressed": 0,
            "surfacing_unknowns": 1, "build_skew": 0}
    line = receipts.attention_summary(base)
    assert line == "2 delivered / 1 skipped / 0 failed · surfacing-unknowns: 1 · build-skew episodes: 0"
    base["suppressed"] = 3
    assert "3 suppressed" in receipts.attention_summary(base)


def test_verdict_counts():
    recs = [{"verdict": "delivered"}, {"verdict": "delivered"}, {"verdict": "failed"},
            {"verdict": "suppressed-filter"}, {"verdict": "skipped-stamped"},
            {"verdict": "skipped-same-turn"}]
    assert receipts.verdict_counts(recs) == {"delivered": 2, "skipped": 2, "failed": 1,
                                             "suppressed": 1, "unknown": 0}
    # PR #20 review: an unknown verdict is NOT silently folded into skipped
    # — the CLOSED vocabulary (§2) is counted by explicit membership.
    assert receipts.verdict_counts([{"verdict": "delivered"}, {"verdict": "bogus"}]) == \
        {"delivered": 1, "skipped": 0, "failed": 0, "suppressed": 0, "unknown": 1}


def test_parse_receipt_lines_skips_fences_and_prose():
    body = (
        "prose line\n"
        "```json\n" + json.dumps({"receipt": 1, "kind": "start"}) + "\n"
        "```\n"
        + json.dumps({"receipt": 1, "episode": "hermes|X", "seq": 5}) + "\n"
        + json.dumps({"not": "a receipt"}) + "\n"
    )
    out = receipts.parse_receipt_lines(body)
    assert len(out) == 1 and out[0]["episode"] == "hermes|X"


def test_render_digest_orders_and_folds():
    recs = [
        {"receipt": 1, "episode": "hermes|A", "seq": 20, "verdict": "delivered",
         "completed": True, "session": None, "build": "b1", "at": "t", "reason": "r"},
        {"receipt": 1, "episode": "hermes|B", "seq": 10, "verdict": "suppressed-filter",
         "completed": False, "session": None, "build": "b1", "at": "t", "reason": "r"},
    ]
    surfacing = {"hermes|A|20": {"surfacing": "confirmed", "at": "t"}}
    out = receipts.render_digest(AGENT, "2026-12-15", recs, surfacing, "b1")
    lines = [l for l in out["body"].split("\n") if l.startswith("{")]
    assert len(lines) == 2
    first = json.loads(lines[0])
    assert first["seq"] == 10  # seq order, not input order
    second = json.loads(lines[1])
    assert second["surfacing"] == "confirmed"  # the fold rides the receipt
    assert "1 delivered / 0 skipped / 0 failed / 1 suppressed" in out["body"]
    assert "surfacing-unknowns: 1" in out["body"]  # the folded one is known; the other is not
    assert out["listed"] == 2 and out["overflow"] == []


def test_render_digest_overflow_law():
    big = [{"receipt": 1, "episode": f"hermes|ROW{i}", "seq": i, "verdict": "delivered",
            "completed": True, "session": None, "build": "b", "at": "t",
            "reason": "x" * 500} for i in range(400)]
    out = receipts.render_digest(AGENT, "2026-12-15", big, {}, "b")
    assert len(out["body"]) <= receipts.DIGEST_BODY_CAP
    assert out["listed"] + len(out["overflow"]) == 400
    assert "ride the next digest" in out["body"]


def test_resolve_build_id_from_repo():
    # PR #20 review: the version is PARSED from the nearest pyproject.toml,
    # not pinned — the next version bump must not break the test.
    import re as _re
    m = _re.search(r'^version\s*=\s*"([^"]+)"',
                   (HERE / "pyproject.toml").read_text(), _re.MULTILINE)
    assert m, "no version in hermes/pyproject.toml"
    bid = receipts.resolve_build_id("hermes-watcher", HERE)
    assert bid.startswith(f"hermes-watcher@{m.group(1)}+")
    # the repo carries a VCS stamp (or the deployment pins +dev — either is
    # a legal §4 shape; the repo checkout carries one).
    assert not bid.endswith("+dev") or os.environ.get("LIAISELY_NO_VCS")


def test_resolve_build_id_linked_worktree(tmp_path):
    # LIA-1087: a linked worktree on a BRANCH checkout must stamp the HEAD
    # sha — the worktree's gitdir carries its HEAD, but the loose ref lives
    # in the common dir, so _vcs_stamp must resolve refs through commondir.
    import subprocess
    repo = HERE.parent
    wt = tmp_path / "wt"
    branch = f"lia-1087-fixture-{os.getpid()}"
    subprocess.run(["git", "worktree", "add", "-b", branch, str(wt), "HEAD"],
                   cwd=repo, check=True, capture_output=True)
    try:
        head = subprocess.run(["git", "-C", str(wt), "rev-parse", "HEAD"],
                              check=True, capture_output=True,
                              text=True).stdout.strip()
        bid = receipts.resolve_build_id("hermes-watcher", wt / "hermes")
        assert bid.endswith("+" + head[:12])
    finally:
        subprocess.run(["git", "worktree", "remove", "--force", str(wt)],
                       cwd=repo, capture_output=True)
        subprocess.run(["git", "branch", "-D", branch],
                       cwd=repo, capture_output=True)


def test_resolve_build_id_degrades_to_dev():
    d = Path(os.environ.get("TMPDIR", "/tmp")) / "no-vcs-build-id-test"
    d.mkdir(exist_ok=True)
    bid = receipts.resolve_build_id("hermes-watcher", d / "deep" / "deeper")
    assert bid.startswith("hermes-watcher@")
    assert bid.endswith("+dev") or "+" in bid.split("@", 1)[1]


# --- the buffer --------------------------------------------------------------------


def test_buffer_roundtrip_and_torn_lines(tmp_path):
    sink = _sink(_StubClient(), tmp_path)
    sink.emit_decision(episode="hermes|A", seq=7, verdict="delivered", completed=True,
                       session=None, reason="delivery resolved (session started)")
    p = tmp_path / receipts.BUFFER_FILE
    lines = p.read_text().strip().split("\n")
    assert len(lines) == 1
    # the contract's field order (§1)
    keys = list(json.loads(lines[0]).keys())
    assert keys[:5] == ["receipt", "episode", "seq", "verdict", "completed"]
    assert keys[5:] == ["session", "build", "at", "reason"]  # no ageMs (never skipped-stamped)
    # torn lines cost the line, never the buffer
    with open(p, "a") as f:
        f.write('{"torn": true\n')
    assert len(receipts.read_receipt_buffer(str(tmp_path))) == 1


# --- the sink: start receipt, landing spot, digest ----------------------------------


def test_start_receipt_posts_immediately(tmp_path):
    client = _StubClient()
    sink = _sink(client, tmp_path)
    sink.emit_start()
    posts = [c for c in client.calls if c["method"] == "POST"]
    assert len(posts) == 1
    assert "/tasks/LIA-995/comments" in posts[0]["path"]
    rec = json.loads(posts[0]["body"]["body"])
    assert rec["receipt"] == 1 and rec["kind"] == "start"
    assert rec["agent"] == AGENT and rec["board"] == "liaisely"
    assert rec["build"].startswith("hermes-watcher@")
    # nothing buffered — the start receipt is NEVER digest-batched
    assert receipts.read_receipt_buffer(str(tmp_path)) == []


def test_landing_spot_targets_the_row_thread(tmp_path):
    client = _StubClient()
    sink = _sink(client, tmp_path)
    sink.landing_spot("LIA-777", "hermes|LIA-777", 1234, RuntimeError("boom"))
    posts = [c for c in client.calls if c["method"] == "POST"]
    assert len(posts) == 1
    assert "/tasks/LIA-777/comments" in posts[0]["path"]  # the TARGET row's own thread
    line = posts[0]["body"]["body"]
    assert "seq 1234" in line and "RuntimeError" in line and "boom" in line
    # no row named — nowhere to land (the digest still counts it)
    sink.landing_spot("", "hermes|X", 1, RuntimeError("x"))
    assert len([c for c in client.calls if c["method"] == "POST"]) == 1


def test_digest_day_marker_gates_and_folds(tmp_path):
    client = _StubClient()
    sink = _sink(client, tmp_path)
    sink.emit_decision(episode="hermes|A", seq=11, verdict="delivered", completed=True,
                       session=None, reason="delivery resolved (session started)")
    # a surfacing attestation + a start receipt posted on the row (the fold)
    fold = client.comments.setdefault("LIA-995", {"items": []})
    fold["items"].append({"body": json.dumps(
        {"receipt": 1, "kind": "surfacing", "episode": "hermes|A", "seq": 11,
         "surfacing": "confirmed", "at": "2026-12-15T00:00:01.000Z"})})
    fold["items"].append({"body": json.dumps(
        {"receipt": 1, "kind": "start", "agent": AGENT,
         "build": "hermes-watcher@0.2.0+deadbeefcafe",  # matches the sink's build
         "at": "2026-12-14T23:00:00.000Z"})})
    assert sink.maybe_digest(False) is False       # a follower posts nothing
    assert sink.maybe_digest(True) is True          # the leader posts the day's digest
    day = receipts.utc_day(FIXED_NOW_MS)
    posts = [c for c in client.calls if c["method"] == "POST" and "/LIA-995/" in c["path"]]
    assert len(posts) == 1
    body = posts[0]["body"]["body"]
    assert f"Receipt digest — {AGENT} · {day}" in body
    assert "1 delivered / 0 skipped / 0 failed" in body
    assert "surfacing-unknowns: 0" in body          # the attestation folded
    assert "build-skew episodes: 0" in body         # the start build matches
    assert "confirmed" in body
    # the skew count is real: a receipt whose build differs from the latest
    # start receipt's build is a build-skew episode (§4).
    sink2 = _sink(client, tmp_path / "skew")
    sink2.emit_decision(episode="hermes|A", seq=12, verdict="delivered", completed=True,
                        session=None, reason="r")
    client.comments.setdefault("LIA-995", {"items": []})["items"].append({"body": json.dumps(
        {"receipt": 1, "kind": "start", "agent": AGENT,
         "build": "hermes-watcher@0.2.0+otherbuild", "at": "2026-12-14T23:30:00.000Z"})})
    assert sink2.maybe_digest(True) is True
    body2 = [c for c in client.calls if c["method"] == "POST" and "/LIA-995/" in c["path"]][-1]["body"]["body"]
    assert "build-skew episodes: 1" in body2
    assert sink.maybe_digest(True) is False         # the day marker gates the second post
    assert receipts.read_receipt_buffer(str(tmp_path)) == []  # the buffer cleared


def test_digest_empty_day_is_silence(tmp_path):
    client = _StubClient()
    sink = _sink(client, tmp_path)
    assert sink.maybe_digest(True) is False
    assert [c for c in client.calls if c["method"] == "POST"] == []


# --- the watcher: emission at every decision point ----------------------------------


def test_delivered_buffers_full_field_set(tmp_path):
    client = _StubClient()
    client.publish(1234, _wake(1234, "LIA-500"))
    sink = _sink(client, tmp_path)
    delivered = []

    def deliver(pack):
        delivered.append(pack)
        return "sess-42"  # the seam carries a session id

    w = _make_watcher(client, sink=sink, deliver=deliver)
    _run(w, client)
    buf = receipts.read_receipt_buffer(str(tmp_path))
    assert len(buf) == 1
    r = buf[0]
    # (i) the FULL field set — the session field as far as the seam carries it
    assert r["episode"] == "hermes|LIA-500" and r["seq"] == 1234
    assert r["verdict"] == "delivered" and r["completed"] is True
    assert r["session"] == "sess-42"
    assert r["build"].startswith("hermes-watcher@")
    assert r["at"].endswith("Z") and r["reason"]


def test_delivered_session_null_when_seam_carries_none(tmp_path):
    client = _StubClient()
    client.publish(1235, _wake(1235, "LIA-501"))
    sink = _sink(client, tmp_path)
    w = _make_watcher(client, sink=sink, deliver=lambda pack: None)
    _run(w, client)
    buf = receipts.read_receipt_buffer(str(tmp_path))
    assert len(buf) == 1 and buf[0]["session"] is None and buf[0]["verdict"] == "delivered"


def test_suppressed_filter_receipt(tmp_path):
    client = _StubClient()
    client.publish(1236, _wake(1236, "LIA-502", kind="task-moved", comment_id=0))
    sink = _sink(client, tmp_path, wake_filter="mention")
    w = _make_watcher(client, sink=sink, wake_filter="mention", deliver=lambda p: None)
    _run(w, client)
    buf = receipts.read_receipt_buffer(str(tmp_path))
    assert len(buf) == 1
    assert buf[0]["verdict"] == "suppressed-filter" and buf[0]["completed"] is False
    assert "suppressed the event" in buf[0]["reason"]


def test_failed_verdict_lands_on_the_target_thread(tmp_path):
    client = _StubClient()
    client.publish(1237, _wake(1237, "LIA-503"))
    sink = _sink(client, tmp_path)

    def boom(pack):
        raise ConnectionError("board injection refused")

    w = _make_watcher(client, sink=sink, deliver=boom)
    _run(w, client)
    buf = receipts.read_receipt_buffer(str(tmp_path))
    assert len(buf) == 1
    assert buf[0]["verdict"] == "failed" and buf[0]["completed"] is False
    assert "board injection refused" in buf[0]["reason"]
    # (ii) the failed verdict lands on the TARGET row's own thread (§6).
    # The watcher's start also posted one (the start receipt, §4) — the
    # landing is the post to the TARGET row, not the receipts row.
    posts = [c for c in client.calls
             if c["method"] == "POST" and "/tasks/LIA-503/comments" in c["path"]]
    assert len(posts) == 1
    assert "seq 1237" in posts[0]["body"]["body"]


def test_inert_without_a_sink_zero_behavior_change(tmp_path):
    client = _StubClient()
    client.publish(1238, _wake(1238, "LIA-504"))
    client.publish(1239, _wake(1239, "LIA-505", kind="claimed", comment_id=0))
    delivered = []
    w = _make_watcher(client, sink=None, deliver=lambda p: delivered.append(p))
    _run(w, client)
    # the two-line contract stands exactly as before: both wakes delivered,
    # no receipts anywhere, no posts (the polls are the channel itself).
    assert len(delivered) == 2
    assert [c for c in client.calls if c["method"] == "POST"] == []
    assert not (tmp_path / receipts.BUFFER_FILE).exists()


def test_inert_without_a_receipts_row_is_zero_change(tmp_path):
    # (v) the provider gate: no row (or no board key) → no sink is built.
    client = _StubClient(board="")
    w_none = _make_watcher(client, sink=None)
    assert w_none.receipts is None
    # the provider wiring itself: receipts_row unset → inert; the config
    # field wins, the env is the fallback (the same precedence as watch).
    import provider as provider_mod
    assert provider_mod._receipts_row({}) == ""
    assert provider_mod._receipts_row({"receipts_row": " LIA-995 "}) == "LIA-995"
    os.environ["LIAISELY_RECEIPTS_ROW"] = "LIA-996"
    try:
        assert provider_mod._receipts_row({}) == "LIA-996"
        assert provider_mod._receipts_row({"receipts_row": "LIA-995"}) == "LIA-995"
    finally:
        del os.environ["LIAISELY_RECEIPTS_ROW"]


def test_digest_overflow_rides_the_next_digest(tmp_path):
    client = _StubClient()
    sink = _sink(client, tmp_path)
    for i in range(400):
        sink.emit_decision(episode=f"hermes|ROW{i}", seq=i, verdict="delivered",
                           completed=True, session=None, reason="x" * 500)
    assert sink.maybe_digest(True) is True
    remaining = receipts.read_receipt_buffer(str(tmp_path))
    assert 0 < len(remaining) < 400  # the overflow rode the next digest; the rest posted
    day = receipts.utc_day(FIXED_NOW_MS)
    posts = [c for c in client.calls if c["method"] == "POST" and "/LIA-995/" in c["path"]]
    assert len(posts) == 1
    assert "ride the next digest" in posts[0]["body"]["body"]


# --- the PR #20 review round: the race laws -----------------------------------------


def test_digest_clear_is_subtractive_not_truncating(tmp_path):
    # WARNING 1 (receipts.py:469): a receipt appended DURING the fold+post
    # window must SURVIVE the clear — the old blind truncate wiped it
    # silently (not overflow, never listed, emit had succeeded).
    client = _StubClient()
    sink = _sink(client, tmp_path)
    sink.emit_decision(episode="hermes|A", seq=1, verdict="delivered", completed=True,
                       session=None, reason="r1")
    orig_post = sink._post_comment

    def racing_post(row_key, body):
        ok = orig_post(row_key, body)
        # the watcher thread's exact shape: a decision lands inside the window
        sink.emit_decision(episode="hermes|A", seq=2, verdict="delivered", completed=True,
                           session=None, reason="r2")
        return ok

    sink._post_comment = racing_post
    assert sink.maybe_digest(True) is True
    buf = receipts.read_receipt_buffer(str(tmp_path))
    # seq 1 was listed (dropped); seq 2 arrived in-window and SURVIVES
    assert [r["seq"] for r in buf] == [2]
    assert buf[0]["episode"] == "hermes|A"


def test_day_claim_blocks_a_second_poster(tmp_path):
    # WARNING 2 (receipts.py:460): two processes sharing a state dir must
    # not both post the day's digest — the O_EXCL claim is the gate, and
    # it holds even when the marker JSON is gone (the claim survives).
    client = _StubClient()
    sink_a = _sink(client, tmp_path)
    sink_a.emit_decision(episode="hermes|A", seq=1, verdict="delivered", completed=True,
                         session=None, reason="r")
    assert sink_a.maybe_digest(True) is True
    (tmp_path / receipts.MARKER_FILE).unlink()  # the marker gone; the claim remains
    sink_b = _sink(client, tmp_path)
    sink_b.emit_decision(episode="hermes|A", seq=2, verdict="delivered", completed=True,
                         session=None, reason="r2")
    assert sink_b.maybe_digest(True) is False  # the CLAIM gates, not the marker
    posts = [c for c in client.calls if c["method"] == "POST" and "/LIA-995/" in c["path"]]
    assert len(posts) == 1  # exactly one digest for the day


def test_claim_released_on_post_failure(tmp_path):
    # the retry semantics (PR #20 review): a failed post RELEASES the claim,
    # so the next tick may digest again.
    client = _StubClient()
    sink = _sink(client, tmp_path)
    sink.emit_decision(episode="hermes|A", seq=1, verdict="delivered", completed=True,
                       session=None, reason="r")
    orig_call = client.call

    def failing(method, path, body=None, **kw):
        if method == "POST" and "/comments" in path:
            return json.dumps({"error": {"code": "BOARD_DOWN", "message": "x"}})
        return orig_call(method, path, body=body, **kw)

    client.call = failing
    assert sink.maybe_digest(True) is False  # the post failed — nothing posted
    client.call = orig_call
    day = receipts.utc_day(FIXED_NOW_MS)
    assert not (tmp_path / f"{receipts.MARKER_FILE}.{day}").exists()  # the claim released
    assert sink.maybe_digest(True) is True   # the retry posts


def test_state_dir_keyed_by_url_and_agent(tmp_path, monkeypatch):
    # WARNING 2 (provider.py:1052): the state dir keys on the (url, agent)
    # PAIR — two profiles on one host must not share a buffer or marker.
    import provider as provider_mod
    monkeypatch.setenv("LIAISELY_STATE_DIR", str(tmp_path))
    d1 = provider_mod._receipts_state_dir("http://board:8790", "hermes")
    d2 = provider_mod._receipts_state_dir("http://board:8790", "other")
    d3 = provider_mod._receipts_state_dir("http://board2:8790", "hermes")
    assert len({d1, d2, d3}) == 3  # the pair, not the url alone
    # the separator keeps the hash injective (no url+agent concatenation collision)
    assert provider_mod._receipts_state_dir("http://a", "bc") != \
        provider_mod._receipts_state_dir("http://ab", "c")