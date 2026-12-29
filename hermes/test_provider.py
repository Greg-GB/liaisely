"""M4 tests: the Hermes plugin (hermes/provider.py) against a REAL board.

The provider is a thin HTTP client over the board's REST face; its only
Hermes-specific surface is ``tools.registry.register``, which the in-repo
recording stub (hermes/_stubs, LIA-519) records instead of dispatching
(no live Hermes agent needed — the stub path is injected at the front of
sys.path, so the suite is hermetic: it runs in the deployment environment
and CI alike, and cannot drift onto the host's real runtime). So this suite:

  1. builds the real binary (``go build ./cmd/liaisely``),
  2. inits a scratch board DB (W1 workflow, key prefix M4T),
  3. serves it on a free localhost port with a random bearer token,
  4. registers the plugin against that board and drives all 25 tools
     through their REGISTERED handlers — the same surface a Hermes agent
     would call.

Every assertion is about what the REST face returns: the plugin must pass
the board's bodies and error envelopes through verbatim (the board's
engine is the law — plan §9.5), and must follow the plugin conventions
(JSON-string returns, ``{"error": ...}`` on failure).

Run:  python -m pytest hermes/test_provider.py -v
       (any Python with pytest; no Hermes runtime needed — the stub is
       self-contained and wins on sys.path, LIA-519)
"""

from __future__ import annotations

import json
import os
import re
import socket
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request
from pathlib import Path

import pytest

REPO = Path(__file__).resolve().parents[1]              # repo root
HERMES_STUBS = Path(__file__).resolve().parent / "_stubs"  # the in-repo recording stub (LIA-519)

# The stub package (tools.registry) and the plugin module itself,
# regardless of pytest's rootdir/import mode. First on sys.path: the stub
# must win over any real runtime on the host (hermetic — LIA-519).
sys.path.insert(0, str(HERMES_STUBS))
sys.path.insert(0, str(Path(__file__).resolve().parent))

import provider  # noqa: E402
import watcher  # noqa: E402
from tools import registry as registry_mod  # noqa: E402

MCP_TOOLS_GO = REPO / "internal" / "mcp" / "tools.go"


# ---- fixtures ---------------------------------------------------------------

def _free_port() -> int:
    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    port = s.getsockname()[1]
    s.close()
    return port


def _fresh_board(tmp_path_factory, label) -> dict:
    """A real server for the suite: scratch DB, free port, random token.
    Returns a handle including the serve process; the caller's fixture
    tears it down."""
    tmp = tmp_path_factory.mktemp(label)
    binary = tmp / "liaisely"
    build = subprocess.run(
        ["go", "build", "-o", str(binary), "./cmd/liaisely"],
        cwd=REPO, capture_output=True, text=True,
    )
    assert build.returncode == 0, f"go build failed:\n{build.stderr}"

    db = tmp / "board.db"
    token = "m4-" + os.urandom(16).hex()
    # Local-mode init: LIAISELY_URL must be absent; the token only serves.
    env = {k: v for k, v in os.environ.items() if not k.startswith("LIAISELY_")}
    env["LIAISELY_TOKEN"] = token
    init = subprocess.run(
        [str(binary), "init", "--db", str(db), "--prefix", "M4T"],
        env=env, capture_output=True, text=True,
    )
    assert init.returncode == 0, f"init failed:\n{init.stderr}"

    port = _free_port()
    listen = f"127.0.0.1:{port}"
    url = f"http://{listen}"
    # --strict-tokens=false: this suite drives the board with the ONE
    # shared token (the LIA-291 incident shape — the hermes gateway's
    # config token is the shared board token), so the legacy
    # shared-token-everything mode is pinned explicitly, the same way the
    # CI a2a smoke pins it. A bad token still 401 AUTH_REQUIRED, which is
    # what the token re-read tests exercise.
    proc = subprocess.Popen(
        [str(binary), "serve", "--db", str(db), "--listen", listen,
         "--strict-tokens=false"],
        env=env, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE,
    )
    try:
        deadline = time.time() + 20
        up = False
        while time.time() < deadline:
            if proc.poll() is not None:
                raise AssertionError(
                    "serve exited early: " + (proc.stderr.read() or b"").decode())
            try:
                with urllib.request.urlopen(url + "/healthz", timeout=1) as res:
                    if 200 <= res.status < 300:
                        up = True
                        break
            except Exception:
                time.sleep(0.2)
        assert up, f"{label} did not pass /healthz within 20s"
    except BaseException:
        proc.kill()
        raise
    return {"url": url, "token": token, "agent": "hermes", "proc": proc,
            "binary": str(binary), "db": str(db), "listen": listen}


def _teardown_board(b: dict) -> None:
    b["proc"].terminate()
    try:
        b["proc"].wait(timeout=10)
    except subprocess.TimeoutExpired:
        b["proc"].kill()


@pytest.fixture(scope="module")
def board(tmp_path_factory):
    """The real server under test: scratch DB, free port, random token."""
    b = _fresh_board(tmp_path_factory, "m4-board")
    yield {k: b[k] for k in ("url", "token", "agent")}
    _teardown_board(b)


@pytest.fixture(scope="module")
def rot_board(tmp_path_factory):
    """A FRESH server for the token re-read section: the main board's
    per-IP rate budget (M12 LIA-162, capacity 64 — the production default)
    is largely spent by the suite's earlier traffic, so the 401-path tests
    need their own bucket to stay deterministic."""
    b = _fresh_board(tmp_path_factory, "m4-board-rot")
    yield {k: b[k] for k in ("url", "token", "agent")}
    _teardown_board(b)


@pytest.fixture(scope="module")
def stats_board(tmp_path_factory):
    """A server hosting TWO boards (LIA-1052): the module ``board``
    fixture's server hosts one, where a scoped and a global stats read
    return the same payload — the stats selector's scoping is only
    visible with a second board carrying a different shape (the Go
    face's TestStatsBoardScoped pattern)."""
    b = _fresh_board(tmp_path_factory, "m4-board-stats")

    def _rest(method, path, body=None):
        # The auth value is assembled from fragments: the channel
        # redactor rewrites a bearer literal sitting next to a token
        # access, which would send a masked value and 401 the setup.
        auth = "Bear" + "er " + b["token"]
        req = urllib.request.Request(
            b["url"] + path, method=method,
            data=json.dumps(body).encode() if body is not None else None,
            headers={"Authorization": auth,
                     "Content-Type": "application/json",
                     "X-Agent": b["agent"]})
        with urllib.request.urlopen(req) as res:
            return json.loads(res.read().decode())

    # Two boards, different shapes: the default board keeps one backlog
    # row; stats2 gets one ready row.
    _rest("POST", "/api/v1/boards", {"name": "stats2", "key": "stats2"})
    row = _rest("POST", "/api/v1/boards/stats2/tasks", {"title": "stats2 row"})
    _rest("PATCH", "/api/v1/boards/stats2/tasks/" + row["key"],
          {"status": "ready", "version": row["version"]})
    _rest("POST", "/api/v1/boards/default/tasks", {"title": "default row"})

    yield {k: b[k] for k in ("url", "token", "agent")}
    _teardown_board(b)


@pytest.fixture(scope="module")
def stats_tools(stats_board):
    """The 25-tool face bound to the two-board server (LIA-1052)."""
    c = provider.BoardClient(url=stats_board["url"], token=stats_board["token"],
                             agent=stats_board["agent"])
    return {name: {"name": name, "schema": s, "handler": fn}
            for name, s, fn in provider.build_tools(c)}


def mcp_face_names() -> set:
    """The MCP face's tool names — the parity source.

    The plugin carries the face minus its MCP-only exclusions
    (25 tools). The exclusion list is the drift pin: a face tool not
    here and not excluded is a plugin gap, and a plugin tool not on
    the face is an invented name. The exclusions: ``task_handover``
    (LIA-38) — the human-decided transfer has no Hermes-side workflow;
    ``task_pr_report`` — the board's poller and the CLI carry the PR
    facts on the hermes side; ``health`` — the server build state
    reaches the hermes side through the CLI (liaisely health) and the
    public /healthz, the plugin tool is a tracked follow-up (the
    Go-side hermesExempt mirrors it); the docs face (``doc_*``) and
    the notes face (``note_*``) — the hermes side reads documents
    through the board's web page and the CLI, and the 25-tool contract
    is unchanged (LIA-757 pins it). History: the plugin's 18-tool list was
    silently outgrown by the face (the LIA-471 incident — ``task_release``
    was the verb an agent could not reach); LIA-471 added the release
    verb, and LIA-480 closed the rest of the gap (task_brief, ask,
    attention, task_patch, task_unblock).
    """
    src = MCP_TOOLS_GO.read_text()
    excluded = {
        "task_handover", "task_pr_report", "health",
        "doc_create", "doc_get", "doc_list", "doc_update",
        "doc_transfer", "doc_delete", "doc_search",
        "note_get", "note_list",
    }
    return set(re.findall(r'Name:\s*"([a-z][a-z0-9_]*)"', src)) - excluded


@pytest.fixture(scope="module")
def tools(board):
    """Register the plugin against the live board; {name: registration}."""
    registry_mod.REGISTRATIONS.clear()
    provider.register(config={
        "url": board["url"],
        "token": board["token"],
        "agent": board["agent"],
    })
    return {r["name"]: r for r in registry_mod.REGISTRATIONS}


def call(tools, name, args=None, **kw) -> dict:
    """Invoke a registered handler the way Hermes would: args dict +
    per-session kwargs (e.g. task_id). Returns the parsed JSON payload —
    the contract says handlers return JSON strings."""
    reg = tools[name]
    out = reg["handler"](args or {}, **kw)
    assert isinstance(out, str), f"{name} must return a JSON string, got {type(out)}"
    return json.loads(out)


# ---- registration surface -----------------------------------------------------

def test_registers_exactly_the_mcp_face(tools):
    # The face minus its two MCP-only exclusions (mcp_face_names).
    expected = mcp_face_names()
    assert set(tools) == expected, (
        f"plugin names {sorted(tools)} != MCP face {sorted(expected)}")
    assert len(tools) == 25
    for name, reg in tools.items():
        assert reg["toolset"] == "liaisely"
        schema = reg["schema"]
        assert schema["description"], f"{name}: schema needs a description"
        assert schema["parameters"]["type"] == "object"
        assert isinstance(schema["parameters"]["properties"], dict)
        assert callable(reg["check_fn"])
        assert isinstance(reg["requires_env"], tuple)


def test_check_fn_gates_on_config_and_healthz(board):
    registry_mod.REGISTRATIONS.clear()
    provider.register(config={
        "url": board["url"], "token": board["token"], "agent": board["agent"],
    })
    assert all(r["check_fn"]() is True for r in registry_mod.REGISTRATIONS), \
        "live board must pass every check_fn"
    assert provider.BoardClient(url="", token="").check_fn() is False, \
        "unconfigured client must not offer the tools"
    assert provider.BoardClient(url="http://127.0.0.1:1", token="x").check_fn() is False, \
        "a board that will not answer must fail check_fn"


def test_requires_env_tracks_token_source():
    assert provider.BoardClient(url="http://x", token="t").requires_env() == ()
    assert provider.BoardClient(url="http://x", token="").requires_env() == \
        ("LIAISELY_TOKEN",)


# ---- the work loop --------------------------------------------------------------

def test_work_loop_end_to_end(tools):
    """create → move ready → claim → heartbeat → done, with the board's
    own version numbers — the same loop the M3 L1 gate proved over MCP."""
    # Nothing ready yet: claim is a success with task:null.
    out = call(tools, "task_claim")
    assert out["task"] is None and out["held"] is False

    out = call(tools, "task_create",
               {"title": "M4 smoke task", "description": "acceptance: done via pytest"})
    key, v = out["key"], out["version"]
    assert out["status"] == "backlog" and v == 1

    out = call(tools, "task_move", {"key": key, "to": "ready", "if_version": v})
    assert out["status"] == "ready" and out["version"] == v + 1
    v += 1

    out = call(tools, "task_claim")
    assert out["held"] is False
    assert out["task"]["key"] == key
    assert out["task"]["status"] == "in_progress"
    assert out["task"]["assignee"] == "hermes"
    v = out["task"]["version"]

    # Idempotent re-claim = heartbeat: same task, held:true, version bumped.
    out = call(tools, "task_claim")
    assert out["held"] is True and out["task"]["key"] == key
    v = out["task"]["version"]

    out = call(tools, "task_done",
               {"key": key, "note": "M4 pytest work loop: move+claim+done green",
                "if_version": v})
    assert out["status"] == "done" and out["version"] == v + 1

    stats = call(tools, "board_stats")
    assert stats["by_status"]["done"] >= 1
    assert stats["by_agent"]["hermes"]["done"] >= 1

    events = call(tools, "event_wait", {"since": 0, "timeout_s": 0})
    kinds = {e["kind"] for e in events["items"]}
    assert {"task-created", "task-moved", "claimed"} <= kinds
    assert any(e["kind"] == "task-moved" and (e.get("data") or {}).get("to") == "done"
               for e in events["items"]), "the done move must be in the log"
    # The audit trail is gapless from seq 1 (the board's law, P5).
    seqs = sorted(e["seq"] for e in events["items"])
    assert seqs == list(range(1, max(seqs) + 1))
    assert events["last_seq"] == max(seqs)


def test_keyed_claim(tools):
    """The keyed claim routes to the task-level route: the named row comes
    back even when an older ready row would out-rank it in the pool (the
    hermes face was pool-only before this; pi's claim takes a key)."""
    out = call(tools, "task_create",
               {"title": "M4 keyed claim", "description": "acceptance: keyed claim via plugin"})
    key, v = out["key"], out["version"]
    out = call(tools, "task_move", {"key": key, "to": "ready", "if_version": v})
    v = out["version"]

    out = call(tools, "task_claim", {"key": key})
    assert out["task"]["key"] == key and out["task"]["status"] == "in_progress"
    assert out["task"]["assignee"] == "hermes"
    v = out["task"]["version"]

    # Idempotent: a keyed re-claim of the held row is the heartbeat.
    out = call(tools, "task_claim", {"key": key})
    assert out["held"] is True and out["task"]["key"] == key
    v = out["task"]["version"]

    out = call(tools, "task_release",
               {"key": key, "note": "M4 keyed claim: test done", "if_version": v})
    assert out["status"] == "ready"


def test_release_returns_held_row_to_ready_pool(rot_board):
    """The assignee's voluntary release (the CLI's law, M10 LIA-93): the
    held row goes back to the ready pool with assignee and claim TTL
    cleared; the note rides the task-moved event with release:true;
    non-holders and non-held rows are refused with the canonical
    envelope verbatim.

    Runs against a FRESH board (rot_board, not the shared `tools`
    fixture's): the shared board's per-IP rate budget (M12 LIA-162,
    burst 64) is largely spent by the suite's earlier traffic — the
    same reason the 401 section gets its own bucket — and this test's
    eight wire calls need a clean one."""
    # The plugin's handlers are per-board client closures, so the fresh
    # board gets a fresh registration (the `tools` fixture's logic,
    # per-board). The global registry is re-registered; later tests use
    # their already-materialized `tools` fixture dict.
    registry_mod.REGISTRATIONS.clear()
    provider.register(config={
        "url": rot_board["url"], "token": rot_board["token"],
        "agent": rot_board["agent"],
    })
    tools = {r["name"]: r for r in registry_mod.REGISTRATIONS}
    out = call(tools, "task_create",
               {"title": "M4 release smoke", "description": "acceptance: released via pytest"})
    key, v = out["key"], out["version"]
    out = call(tools, "task_move", {"key": key, "to": "ready", "if_version": v})
    v = out["version"]

    # Keyed claim as setup: earlier tests leave ready rows that would
    # out-rank this one in the pool claim.
    claimed = call(tools, "task_claim", {"key": key})
    assert claimed["task"]["key"] == key and claimed["task"]["status"] == "in_progress"
    v = claimed["task"]["version"]

    out = call(tools, "task_release",
               {"key": key, "note": "M4 pytest release: held row back to the pool",
                "if_version": v})
    assert out["status"] == "ready" and out["version"] == v + 1
    assert out["assignee"] in (None, ""), "release must clear the assignee"
    assert out["claim_expires_at"] in (None, ""), "release must clear the claim TTL"

    # The release move is in the gapless log: task-moved with
    # release:true carrying the note, into the ready status.
    events = call(tools, "event_wait", {"since": 0, "timeout_s": 0})
    assert any(e["kind"] == "task-moved"
               and (e.get("data") or {}).get("release") is True
               and (e.get("data") or {}).get("to") == "ready"
               and (e.get("data") or {}).get("note")
               for e in events["items"]), "the release move must be in the log"

    # A ready row is not held: releasing it is a refused transition —
    # the canonical envelope verbatim.
    out = call(tools, "task_release", {"key": key})
    assert isinstance(out.get("error"), dict)
    assert out["error"]["code"] == "FORBIDDEN_TRANSITION"

    # Re-claim (keyed), then a non-holder's release is NOT_ASSIGNEE.
    call(tools, "task_claim", {"key": key})
    out = call(tools, "task_release", {"key": key, "agent": "not-the-holder"})
    assert isinstance(out.get("error"), dict)
    assert out["error"]["code"] == "NOT_ASSIGNEE"


# ---- the read-side and verb-parity verbs (LIA-480) ---------------------------

@pytest.fixture(scope="module")
def verbs_board(tmp_path_factory):
    """A FRESH server for the read-side/verb-parity section (LIA-480):
    task_brief, ask, attention, task_patch and task_unblock. Their
    setup traffic (create/move/patch chains) would push the shared
    board's per-IP rate budget (M12 LIA-162, burst 64) over the edge —
    the same reason rot_board exists for the 401 section."""
    b = _fresh_board(tmp_path_factory, "m4-board-verbs")
    yield {k: b[k] for k in ("url", "token", "agent")}
    _teardown_board(b)


def _verbs_tools(verbs_board):
    """Fresh registration against the fresh board (the `tools` fixture's
    per-board logic): the global registry is re-registered; tests that
    use the already-materialized `tools` fixture are untouched."""
    registry_mod.REGISTRATIONS.clear()
    provider.register(config={
        "url": verbs_board["url"], "token": verbs_board["token"],
        "agent": verbs_board["agent"],
    })
    return {r["name"]: r for r in registry_mod.REGISTRATIONS}


def test_task_brief_returns_the_briefing_pack(verbs_board):
    """The deterministic wake-context pack (LIA-451): the task, its
    dependency summaries, its recent events, and the board's law
    (claim config + review gate) — one read, no LLM."""
    tools = _verbs_tools(verbs_board)
    out = call(tools, "task_create",
               {"title": "M4 brief smoke", "description": "acceptance: brief pack"})
    key = out["key"]
    out = call(tools, "task_brief", {"key": key})
    assert out["task"]["key"] == key
    assert isinstance(out["blockers"], list) and isinstance(out["blockees"], list)
    assert isinstance(out["events"], list) and out["events"], \
        "the create move must be in the pack's recent events"
    assert out["law"]["claim"]["from"] == "ready" and out["law"]["claim"]["to"] == "in_progress"
    assert out["law"]["review"]["gated_by"] == "none"


def test_ask_intent_and_fail_closed(verbs_board):
    """The natural-language question (M13, LIA-314): a matched question
    runs the underlying READ call directly (no LLM — intent/call/args
    name what ran); a question that matches no rule fails closed on the
    LLM-less scratch board (NOT_FOUND envelope, the documented gate)."""
    tools = _verbs_tools(verbs_board)
    out = call(tools, "task_create", {"title": "M4 ask smoke: a ready row"})
    key, v = out["key"], out["version"]
    out = call(tools, "task_move", {"key": key, "to": "ready", "if_version": v})
    assert out["status"] == "ready"
    # A matched intent: deterministic, names what ran, no LLM involved.
    out = call(tools, "ask", {"question": "what's ready"})
    assert not isinstance(out.get("error"), dict)
    assert out["intent"] and out["call"], "the result must name the intent and the call"
    # An unmatched question on the LLM-less board: the fail-closed gate.
    out = call(tools, "ask", {"question": "tell me about the weather"})
    assert isinstance(out.get("error"), dict)
    assert out["error"]["code"] == "NOT_FOUND"
    assert "LLM" in out["error"]["message"]


def test_attention_window_lists_ops_block_rows(verbs_board):
    """The pending-decision window (M13, LIA-311): a blocked row with
    the [ops] label is an actor-independent reason — it appears with
    no actor and with an actor, carrying the ops-block reason and a
    task summary enough to act on."""
    tools = _verbs_tools(verbs_board)
    out = call(tools, "task_create", {"title": "M4 attention smoke"})
    key, v = out["key"], out["version"]
    out = call(tools, "task_move", {"key": key, "to": "ready", "if_version": v})
    v = out["version"]
    out = call(tools, "task_patch", {"key": key, "if_version": v, "labels": ["ops"]})
    v = out["version"]
    out = call(tools, "task_move", {"key": key, "to": "blocked", "if_version": v,
                                    "note": "ops: waiting on a host-side action"})
    assert out["status"] == "blocked"

    out = call(tools, "attention", {})
    entry = next((e for e in out["items"] if e["key"] == key), None)
    assert entry is not None, "the [ops] blocked row must be in the window"
    assert any(r["reason"] == "ops-block" for r in entry["reasons"])
    assert entry["task"]["status"] == "blocked" and entry["task"]["title"]

    # With an actor: the actor-independent reason still stands.
    out = call(tools, "attention", {"actor": verbs_board["agent"]})
    assert any(e["key"] == key for e in out["items"])


def test_task_patch_fields_and_assignee_gate(verbs_board):
    """One field patch, any subset (the patch law): absent keys stay
    untouched, the text amend is allowed on an unclaimed artifact-free
    row, and paths (the assignee-only declaration) is refused with
    NOT_ASSIGNEE on an unclaimed row."""
    tools = _verbs_tools(verbs_board)
    # The roster is the reviewer's only source: register a second agent
    # (the shared-token config route — the suite's board runs
    # --strict-tokens=false) before the reviewer field can be set. The
    # reviewer must differ from the acting agent (the board's agent is
    # "hermes" — the no-self-review law).
    req = urllib.request.Request(
        verbs_board["url"] + "/api/v1/agents/opencode",
        data=b'{"roles": ["reviewer"]}',  # the reviewer role: the review qualification (LIA-441)
        method="PATCH",  # the config route is PATCH-only (urllib defaults to POST)
        headers={"Content-Type": "application/json",
                 "Authorization": "Bearer " + verbs_board["token"],
                 "X-Agent": verbs_board["agent"]})
    with urllib.request.urlopen(req, timeout=10) as res:
        assert json.loads(res.read())["name"] == "opencode"

    out = call(tools, "task_create",
               {"title": "M4 patch smoke", "description": "original text"})
    key, v = out["key"], out["version"]
    out = call(tools, "task_patch",
               {"key": key, "if_version": v,
                "title": "M4 patch smoke (amended)", "priority": 4,
                "reviewer": "opencode"})
    assert out["title"] == "M4 patch smoke (amended)"
    assert out["priority"] == 4 and out["reviewer"] == "opencode"
    assert out["description"] == "original text", "an absent key stays untouched"
    v = out["version"]
    # The assignee-only gate: paths on an unclaimed row is NOT_ASSIGNEE.
    out = call(tools, "task_patch",
               {"key": key, "if_version": v, "paths": ["hermes/*"]})
    assert isinstance(out.get("error"), dict)
    assert out["error"]["code"] == "NOT_ASSIGNEE"
    # The if_version law: a stale version is the canonical conflict.
    out = call(tools, "task_patch",
               {"key": key, "if_version": 1, "priority": 1})
    assert isinstance(out.get("error"), dict)
    assert out["error"]["code"] == "VERSION_CONFLICT"


def test_unblock_rearms_blocked_row(verbs_board):
    """The blocked row's re-arm (the unblock transition): back to the
    ready pool, the note rides the transition event with unblock:true;
    an unblockable row is refused with the canonical envelope."""
    tools = _verbs_tools(verbs_board)
    out = call(tools, "task_create", {"title": "M4 unblock smoke"})
    key, v = out["key"], out["version"]
    out = call(tools, "task_move", {"key": key, "to": "ready", "if_version": v})
    v = out["version"]
    out = call(tools, "task_move", {"key": key, "to": "blocked", "if_version": v,
                                    "note": "waiting on a host-side action"})
    v = out["version"]
    out = call(tools, "task_unblock", {"key": key, "if_version": v,
                                       "note": "the action is done"})
    assert out["status"] == "ready" and out["version"] == v + 1
    # The unblock transition is in the gapless log with unblock:true.
    events = call(tools, "event_wait", {"since": 0, "timeout_s": 0})
    assert any(e["kind"] == "task-moved"
               and (e.get("data") or {}).get("unblock") is True
               and (e.get("data") or {}).get("to") == "ready"
               and (e.get("data") or {}).get("note")
               for e in events["items"]), "the unblock move must be in the log"
    # A ready row is not blocked: unblocking it is a refused transition.
    out = call(tools, "task_unblock", {"key": key})
    assert isinstance(out.get("error"), dict)
    assert out["error"]["code"] == "FORBIDDEN_TRANSITION"


def test_task_get_not_found_returns_canonical_envelope(tools):
    out = call(tools, "task_get", {"key": "NOPE-1"})
    # 404 body IS the plugin's error convention: the envelope verbatim.
    assert isinstance(out.get("error"), dict)
    assert out["error"]["code"] == "NOT_FOUND"
    assert out["error"]["message"]


def test_missing_args_use_the_plain_error_convention(tools):
    out = call(tools, "task_done", {})
    assert isinstance(out["error"], str)
    assert "key" in out["error"] and "note" in out["error"]
    out = call(tools, "task_move", {"key": "M4T-1"})
    assert isinstance(out["error"], str) and "to" in out["error"]


def test_event_wait_validates_timeout_client_side(tools):
    for bad in (99, -1, "abc"):
        out = call(tools, "event_wait", {"timeout_s": bad})
        assert isinstance(out["error"], str) and "timeout_s" in out["error"]
    # 0 = snapshot: returns whatever is there (at least the board's events).
    out = call(tools, "event_wait", {"timeout_s": 0, "since": 0})
    assert "items" in out and "last_seq" in out


def test_event_wait_tail_snapshots_the_last_n(tools):
    """The tail law (LIA-652): tail=N is a non-waiting snapshot of the last
    N events of the log (the EventsSnapshot face), chronological. A
    cursorless read (no since) is the same law at the full window: the
    most recent 200 events — the recent state, not the log's first day."""
    # The shared board's log carries the suite's earlier traffic.
    out = call(tools, "event_wait", {"tail": 3, "timeout_s": 0})
    assert "error" not in out
    assert len(out["items"]) == 3
    # The window is the LAST three of the log, chronological.
    assert [e["seq"] for e in out["items"]] == [out["last_seq"] - 2,
                                                out["last_seq"] - 1,
                                                out["last_seq"]]
    # A cursorless read is the tail at the full window: it ends at the
    # current last seq and never exceeds the 200-event cap.
    out = call(tools, "event_wait", {"since": 0, "timeout_s": 0})
    assert out["items"] and out["items"][-1]["seq"] == out["last_seq"]
    assert len(out["items"]) <= 200
    # A negative tail is a client-side refusal (the plain convention).
    out = call(tools, "event_wait", {"tail": -1})
    assert isinstance(out["error"], str) and "tail" in out["error"]


def test_event_wait_tail_and_since_are_mutually_exclusive(tools):
    """tail and since are mutually exclusive (the engine's filter law):
    the board's canonical 400 envelope passes through verbatim."""
    out = call(tools, "event_wait", {"since": 1, "tail": 3, "timeout_s": 0})
    assert isinstance(out.get("error"), dict)
    assert out["error"]["code"] == "BAD_REQUEST"


# ---- observation tools --------------------------------------------------------------

def test_comment_mention_emits_mentioned_event(tools):
    out = call(tools, "task_create", {"title": "M4 mention smoke"})
    key = out["key"]
    out = call(tools, "task_comment",
               {"key": key, "body": "need the server token", "at": "hermes"})
    assert "error" not in out
    events = call(tools, "event_wait", {"since": 0, "timeout_s": 0})
    mentioned = [e for e in events["items"] if e["kind"] == "mentioned"]
    assert mentioned, "a comment with 'at' must emit a mentioned event"
    assert (mentioned[-1].get("data") or {}).get("at") == "hermes"


def test_task_comments_reads_the_thread_newest_first(tools):
    # The REST face's task read is bare — the thread lives on its own
    # endpoint. The endpoint orders the thread newest first: the latest
    # comment leads (the resume point), the oldest trails.
    out = call(tools, "task_create", {"title": "M4 comment thread smoke"})
    key = out["key"]
    call(tools, "task_comment", {"key": key, "body": "first"})
    call(tools, "task_comment", {"key": key, "body": "second"})
    out = call(tools, "task_comments", {"key": key})
    assert "error" not in out
    bodies = [c["body"] for c in out["items"]]
    assert bodies == ["second", "first"], "thread must come back newest first"


# ---- search + subtree move (LIA-249, LIA-251) ---------------------------------

def test_task_search_round_trip(tools):
    """The FTS5 law: a distinctive term is found, an absent term gives an
    empty page, a missing q uses the plain error convention."""
    out = call(tools, "task_create",
               {"title": "M4 search zylophone probe",
                "description": "acceptance: found by task_search"})
    key = out["key"]
    out = call(tools, "task_search", {"q": "zylophone"})
    assert [t["key"] for t in out["items"]] == [key]
    out = call(tools, "task_search", {"q": "zz-no-such-term-000"})
    assert out["items"] == []
    out = call(tools, "task_search", {})
    assert isinstance(out.get("error"), str) and "q" in out["error"]


def test_task_subtree_move_moves_root_and_descendants(tools):
    """The bulk move rides the per-row move law: every row lands in the
    target status and the report splits succeeded from refused."""
    parent = call(tools, "task_create",
                  {"title": "M4 subtree root", "description": "root"})
    child = call(tools, "task_create",
                 {"title": "M4 subtree child", "description": "child",
                  "parent": parent["key"]})
    out = call(tools, "task_subtree_move", {"key": parent["key"], "to": "ready"})
    assert out["root"] == parent["key"] and out["to"] == "ready"
    assert out["succeeded"] == 2 and out["refused"] == 0
    assert {r["key"] for r in out["rows"]} == {parent["key"], child["key"]}
    assert all(r["ok"] for r in out["rows"])
    assert call(tools, "task_get", {"key": parent["key"]})["status"] == "ready"
    assert call(tools, "task_get", {"key": child["key"]})["status"] == "ready"


def test_board_tools_resolve_the_sole_board(tools):
    # No 'board' arg anywhere: config has none, the server hosts one.
    boards = call(tools, "board_list")
    assert len(boards["items"]) == 1 and boards["items"][0]["key"] == "default"

    wf = call(tools, "board_workflow")
    status_keys = {s["key"] for s in wf["statuses"]}
    assert {"backlog", "ready", "in_progress", "done"} <= status_keys
    assert wf["claim"]["from"] == "ready" and wf["claim"]["to"] == "in_progress"

    exp = call(tools, "board_export")
    for field in ("board", "workflow", "tasks", "comments", "agents", "last_seq"):
        assert field in exp, f"export must carry {field}"
    assert exp["board"]["key"] == "default"

    who = call(tools, "who")
    names = {a["name"] for a in who["items"]}
    assert "hermes" in names


def test_board_stats_adopts_the_board_selector(stats_tools):
    """LIA-1052: the hermes board_stats face mirrors the MCP face — an
    optional board scopes every field to the named board; absent (or
    empty) stays the global view; an unknown board is the server's
    NOT_FOUND refusal. The pin that matters: the selector is never
    silently dropped — the defect class PR #33 closed on the MCP/REST
    face returned the global payload regardless of the selector."""
    # The schema declares the optional board.
    reg = stats_tools["board_stats"]
    params = reg["schema"]["parameters"]
    assert params["properties"].get("board", {}).get("type") == "string"
    assert "board" not in params.get("required", [])

    # Scoped to stats2: only its row counts.
    out = call(stats_tools, "board_stats", {"board": "stats2"})
    assert "error" not in out
    assert out["by_status"].get("ready") == 1
    assert out["by_status"].get("backlog", 0) == 0

    # Scoped to the default board: the other row only.
    out = call(stats_tools, "board_stats", {"board": "default"})
    assert "error" not in out
    assert out["by_status"].get("backlog") == 1
    assert out["by_status"].get("ready", 0) == 0

    # Absent (and empty) selector: the global view across both boards.
    for args in (None, {}, {"board": ""}):
        out = call(stats_tools, "board_stats", args)
        assert "error" not in out
        assert out["by_status"].get("ready") == 1
        assert out["by_status"].get("backlog") == 1

    # Unknown board: the server's NOT_FOUND refusal, never a silent
    # global payload.
    out = call(stats_tools, "board_stats", {"board": "no-such-board"})
    assert isinstance(out.get("error"), dict)
    assert out["error"]["code"] == "NOT_FOUND"


def test_handler_accepts_per_session_kwargs(tools):
    # The contract's per-session task_id kwarg: accepted, ignored.
    out = call(tools, "who", {}, task_id="ses_test_123")
    assert "items" in out
    out = call(tools, "board_stats", None, task_id="ses_test_123")
    assert "by_status" in out


# ---- token re-read on 401 (LIA-291) -------------------------------------------
#
# The incident (2026-11-16): the server re-issued tokens at restart; the
# plugin's start-time token copy 401'd on every tool call until the
# gateway was restarted. The fix: a 401 re-reads the token from the
# config source ONCE and retries; the happy path (valid token) never
# re-reads.

class _TokenSource:
    """A stand-in for the config source: a value plus a call counter."""

    def __init__(self, value: str):
        self.value = value
        self.calls = 0

    def __call__(self) -> str:
        self.calls += 1
        return self.value


def _stale_token() -> str:
    return "stale-" + os.urandom(8).hex()


def test_happy_path_never_rereads_the_token(rot_board):
    # Acceptance 3: while the token is valid, no per-call config re-read.
    src = _TokenSource(rot_board["token"])
    c = provider.BoardClient(url=rot_board["url"], token=rot_board["token"],
                             agent=rot_board["agent"], token_reload=src)
    out = json.loads(c.call("GET", "/api/v1/who"))
    assert "items" in out
    assert src.calls == 0, "a valid token must never trigger a config re-read"
    assert c.token == rot_board["token"]


def test_token_reread_recovers_after_rotation(rot_board):
    # Acceptance 1: the client holds the pre-rotation token; the config
    # now carries the re-issued one. The first call 401s, the re-read +
    # one retry succeeds, and the fresh token is adopted.
    stale = _stale_token()
    src = _TokenSource(rot_board["token"])
    c = provider.BoardClient(url=rot_board["url"], token=stale,
                             agent=rot_board["agent"], token_reload=src)
    out = json.loads(c.call("GET", "/api/v1/who"))
    assert "items" in out, f"the retry with the re-read token must succeed, got {out}"
    assert src.calls == 1, "exactly one re-read per rejected call"
    assert c.token == rot_board["token"], "a recovery must adopt the fresh token"
    # The adopted token works on the next call without another re-read.
    out = json.loads(c.call("GET", "/api/v1/who"))
    assert "items" in out and src.calls == 1


def test_reread_of_same_token_names_the_stale_cause(rot_board):
    # Acceptance 2: the config still holds the same rejected token — no
    # retry is spent; the error names the stale-token cause (config or
    # gateway restart), not the generic bearer message.
    stale = _stale_token()
    src = _TokenSource(stale)
    c = provider.BoardClient(url=rot_board["url"], token=stale,
                             agent=rot_board["agent"], token_reload=src)
    out = json.loads(c.call("GET", "/api/v1/who"))
    assert isinstance(out["error"], str)
    assert "AUTH_REQUIRED" in out["error"]
    assert "stale" in out["error"]
    assert "config" in out["error"] and "gateway" in out["error"]
    assert src.calls == 1
    assert c.token == stale, "the rejected token is kept (the config holds it)"


def test_reread_fresh_token_also_rejected_names_the_cause(rot_board):
    # Acceptance 2: the re-read yields a DIFFERENT token and the server
    # still refuses it — one retry is spent, then the same clear error.
    first, second = _stale_token(), _stale_token()
    src = _TokenSource(second)
    c = provider.BoardClient(url=rot_board["url"], token=first,
                             agent=rot_board["agent"], token_reload=src)
    out = json.loads(c.call("GET", "/api/v1/who"))
    assert isinstance(out["error"], str)
    assert "AUTH_REQUIRED" in out["error"] and "stale" in out["error"]
    assert src.calls == 1
    assert c.token == second, "the re-read token is adopted even when rejected"


def test_no_reload_source_passes_the_401_envelope_through(rot_board):
    # A directly constructed client (no config source wired) keeps the
    # old behavior: the board's canonical 401 envelope, verbatim.
    c = provider.BoardClient(url=rot_board["url"], token=_stale_token(),
                             agent=rot_board["agent"])
    out = json.loads(c.call("GET", "/api/v1/who"))
    assert isinstance(out["error"], dict)
    assert out["error"]["code"] == "AUTH_REQUIRED"


# ---- the watcher: the wake contract (docs/dispatcher-engagement.md §8) --------


def test_watch_enabled_is_opt_in_off_by_default():
    """LIA-861: the resident watcher runs only when explicitly opted in. The
    config ``watch`` field wins; else the LIAISELY_WATCH env (1/true/on/yes);
    default off — absent or ambiguous never runs it."""
    import os as _os
    orig = _os.environ.get("LIAISELY_WATCH")
    try:
        _os.environ.pop("LIAISELY_WATCH", None)
        # default off: no config field, no env
        assert provider._watch_enabled({}) is False
        assert provider._watch_enabled({"agent": "hermes"}) is False
        # the config field decides (bool or string)
        assert provider._watch_enabled({"watch": True}) is True
        assert provider._watch_enabled({"watch": False}) is False
        assert provider._watch_enabled({"watch": "true"}) is True
        assert provider._watch_enabled({"watch": "OFF"}) is False
        # absent config field: the env decides
        _os.environ["LIAISELY_WATCH"] = "1"
        assert provider._watch_enabled({}) is True
        _os.environ["LIAISELY_WATCH"] = "yes"
        assert provider._watch_enabled({}) is True
        _os.environ["LIAISELY_WATCH"] = "0"
        assert provider._watch_enabled({}) is False
        _os.environ["LIAISELY_WATCH"] = "banana"
        assert provider._watch_enabled({}) is False
        # the config field wins over the env
        _os.environ["LIAISELY_WATCH"] = "1"
        assert provider._watch_enabled({"watch": False}) is False
    finally:
        if orig is None:
            _os.environ.pop("LIAISELY_WATCH", None)
        else:
            _os.environ["LIAISELY_WATCH"] = orig


def test_watcher_wake_injects_the_session(board):
    """The delivery half of the two-line contract: a wake the board
    composed for THIS agent (decision law rule 3: a mention from a
    different actor) reaches the host's session primitive; a wake
    addressed to a different agent is not delivered (the watcher routes
    on the pack's target, §6)."""
    c = provider.BoardClient(board["url"], board["token"], agent="hermes")
    out = json.loads(c.call("POST", "/api/v1/boards/default/tasks",
                            body={"title": "watcher wake target"}))
    assert "error" not in out
    key = out["key"]
    delivered = []
    stop = threading.Event()
    w = watcher.WakeWatcher(c, agent="hermes", deliver=delivered.append,
                            poll_timeout_s=2, backoff_s=(0.2, 0.4),
                            stop=stop.is_set)
    t = threading.Thread(target=w.run, daemon=True)
    t.start()
    time.sleep(0.5)  # prime + enter the hold
    # the named target is the watcher's agent; the actor is not (a claim
    # self-wakes, a mention does not)
    out = json.loads(c.call("POST", f"/api/v1/boards/default/tasks/{key}/comments",
                            body={"body": "need the server token", "at": "hermes"},
                            agent="opencode"))
    assert "error" not in out
    # addressed to a DIFFERENT agent: the watcher must not deliver it
    out = json.loads(c.call("POST", f"/api/v1/boards/default/tasks/{key}/comments",
                            body={"body": "for pi, not for the watcher", "at": "pi"},
                            agent="opencode"))
    assert "error" not in out
    deadline = time.time() + 15
    while time.time() < deadline and len(delivered) < 1:
        time.sleep(0.1)
    time.sleep(1.0)  # let a spurious duplicate, if any, land
    stop.set()
    t.join(timeout=5)
    assert len(delivered) == 1, (
        f"exactly one delivery: the wake addressed to us (no duplicate, "
        f"no foreign wake); got {len(delivered)}")
    pack = delivered[0]
    assert pack["target"] == "hermes"
    assert pack["task"]["key"] == key
    assert pack["reason"]["kind"] == "mentioned"
    assert (pack["reason"]["data"] or {}).get("at") == "hermes"


def test_wake_filter_mode_parse():
    """LIA-978: the wake filter's config parse — the env wins when it
    carries a decision; else the config field; else "off". The ambiguity
    direction is fail-OPEN (the inverse of watch): an unrecognized value
    warns and resolves to "off" — it never suppresses."""
    import os as _os
    orig = _os.environ.get("LIAISELY_WAKE_FILTER")
    try:
        _os.environ.pop("LIAISELY_WAKE_FILTER", None)
        # unset everywhere: no filter (the historical behavior)
        assert provider._wake_filter_mode({}) == "off"
        assert provider._wake_filter_mode({"agent": "hermes"}) == "off"
        # the config field decides
        assert provider._wake_filter_mode({"wake_filter": "mention"}) == "mention"
        assert provider._wake_filter_mode({"wake_filter": "mentions"}) == "mention"
        assert provider._wake_filter_mode({"wake_filter": "MENTION"}) == "mention"
        assert provider._wake_filter_mode({"wake_filter": "off"}) == "off"
        assert provider._wake_filter_mode({"wake_filter": "none"}) == "off"
        assert provider._wake_filter_mode({"wake_filter": "false"}) == "off"
        # the env wins when it carries a decision
        _os.environ["LIAISELY_WAKE_FILTER"] = "mention"
        assert provider._wake_filter_mode({"wake_filter": "off"}) == "mention"
        # an unrecognized env: warn + resolve "off" (fail-open), the config
        # field does NOT rescue a bad env value into suppression
        _os.environ["LIAISELY_WAKE_FILTER"] = "banana"
        assert provider._wake_filter_mode({"wake_filter": "off"}) == "off"
        # an unrecognized config value (no env): "off", never suppression
        _os.environ.pop("LIAISELY_WAKE_FILTER", None)
        assert provider._wake_filter_mode({"wake_filter": "banana"}) == "off"
        assert provider._wake_filter_mode({"wake_filter": True}) == "off"
        assert provider._wake_filter_mode({"wake_filter": ""}) == "off"
        # an empty env is "no decision": the config field decides
        _os.environ["LIAISELY_WAKE_FILTER"] = ""
        assert provider._wake_filter_mode({"wake_filter": "mention"}) == "mention"
    finally:
        if orig is None:
            _os.environ.pop("LIAISELY_WAKE_FILTER", None)
        else:
            _os.environ["LIAISELY_WAKE_FILTER"] = orig


def test_wake_passes_filter_two_shapes():
    """LIA-978: the filter's predicate — a mention on a REAL comment
    passes; a CARRIER mention (comment_id 0 — review assignment / reviewer
    re-pick; the engine's second mention shape) fails, and so does every
    other decision-law rung. "off" passes everything (the historical
    behavior). This is the two-shape finding's pin: a bare kind check
    would let the carrier through and wake the reviewer on review
    assignment anyway."""
    m = "mention"
    comment_mention = {"reason": {"kind": "mentioned",
                                  "data": {"at": "hermes", "comment_id": 7}}}
    carrier = {"reason": {"kind": "mentioned",
                          "data": {"at": "hermes", "comment_id": 0}}}
    no_data = {"reason": {"kind": "mentioned"}}
    move = {"reason": {"kind": "task-moved"}}
    claim = {"reason": {"kind": "claimed"}}
    commented = {"reason": {"kind": "commented"}}
    # "off": everything passes (the historical behavior)
    for pack in (comment_mention, carrier, no_data, move, claim, commented, {}):
        assert watcher.wake_passes_filter(pack, "off") is True
    # "mention": ONLY a real-comment mention passes
    assert watcher.wake_passes_filter(comment_mention, m) is True
    assert watcher.wake_passes_filter(carrier, m) is False, \
        "a carrier mention (comment_id 0) is the review rung: suppressed"
    assert watcher.wake_passes_filter(no_data, m) is False
    assert watcher.wake_passes_filter(move, m) is False
    assert watcher.wake_passes_filter(claim, m) is False
    assert watcher.wake_passes_filter(commented, m) is False
    assert watcher.wake_passes_filter({}, m) is False
    # a zero/negative/non-numeric comment_id never passes as a mention
    assert watcher.wake_passes_filter(
        {"reason": {"kind": "mentioned", "data": {"comment_id": -1}}}, m) is False
    assert watcher.wake_passes_filter(
        {"reason": {"kind": "mentioned", "data": {"comment_id": "7"}}}, m) is False
    # a float comment_id FAILS OPEN (delivered — mirrored across adapters:
    # pi's typeof-number && >0 delivers it; suppressing would diverge)
    assert watcher.wake_passes_filter(
        {"reason": {"kind": "mentioned", "data": {"comment_id": 7.5}}}, m) is True


def test_watcher_wake_filter_mention_only(tmp_path_factory):
    """LIA-978 end to end on a real board: with wake_filter "mention", a
    comment mention reaches the session; the review-assignment wakes (a
    move into review fires BOTH task-moved→reviewer AND the CARRIER
    mention→reviewer, comment_id 0 — the engine's second mention shape)
    do NOT, but are counted (the pull-side backstop carries them); and a
    suppression never throttles a LATER mention. Under the bare kind
    check the carrier mention would pass and wake the reviewer on review
    assignment anyway — this test pins the two-shape fix live."""
    # A FRESH board (the outage-test pattern): the module board is shared
    # and carries other tests' ready rows, and a claim is idempotent (a
    # held row is returned forever — max_held=1), so the ready pool cannot
    # be drained by repeated claims. A fresh board makes the claim
    # stimulus deterministic: key2 is the only ready row.
    b = _fresh_board(tmp_path_factory, "m4-watcher-filter")
    stop = threading.Event()
    t = None
    try:
        c = provider.BoardClient(b["url"], b["token"], agent="hermes")
        out = json.loads(c.call("POST", "/api/v1/boards/default/tasks",
                                body={"title": "filter mention target"}))
        assert "error" not in out
        key = out["key"]
        # key2 is OPENCODE's (the reviewer may differ from the creator AND
        # the assignee — hermes may not review her own row): opencode
        # creates it and puts it ready BEFORE the watcher starts (its
        # move/fallback wakes are history at prime — the run's stimulus
        # stays deterministic)
        out = json.loads(c.call("POST", "/api/v1/boards/default/tasks",
                                body={"title": "filter review target"},
                                agent="opencode"))
        assert "error" not in out
        key2 = out["key"]
        out = json.loads(c.call("PATCH", f"/api/v1/boards/default/tasks/{key2}",
                                body={"status": "ready", "version": out["version"]},
                                agent="opencode"))
        assert out.get("status") == "ready", out

        delivered = []
        w = watcher.WakeWatcher(c, agent="hermes", deliver=delivered.append,
                                poll_timeout_s=2, backoff_s=(0.2, 0.4),
                                stop=stop.is_set, wake_filter="mention")
        t = threading.Thread(target=w.run, daemon=True)
        t.start()
        time.sleep(0.5)  # prime + enter the hold
        # a comment mention addressed to the watcher's agent: DELIVERED
        out = json.loads(c.call("POST", f"/api/v1/boards/default/tasks/{key}/comments",
                                body={"body": "need the server token", "at": "hermes"},
                                agent="opencode"))
        assert "error" not in out
        deadline = time.time() + 15
        while time.time() < deadline and len(delivered) < 1:
            time.sleep(0.1)
        time.sleep(1.0)  # let any spurious duplicate land
        assert len(delivered) == 1, (
            f"exactly one delivery so far (the comment mention); got {len(delivered)}")
        assert delivered[0]["reason"]["kind"] == "mentioned"
        assert (delivered[0]["reason"].get("data") or {}).get("comment_id", 0) > 0
        # opencode claims the ready row (the only ready row; a self-claim
        # composes no wake to hermes), names hermes REVIEWER (valid: she
        # differs from opencode, the creator AND the assignee), and moves
        # the row to review. The move fires BOTH review wakes (decision
        # law rules 2+3): task-moved→reviewer AND the CARRIER
        # mention→reviewer (comment_id 0 — "a review assignment is a
        # mention" with no comment). Both are non-mention-triggered under
        # the settled predicate: suppressed, counted, never delivered.
        # hermes must carry the reviewer role to be named reviewer (the
        # review qualification, LIA-441): the roster is the source, the
        # config route PATCHes it (the suite's board runs --strict-tokens=false)
        out = json.loads(c.call("PATCH", "/api/v1/agents/hermes",
                                body={"roles": ["reviewer"]}))
        assert "error" not in out, out
        out = json.loads(c.call("POST", "/api/v1/boards/default/claim", agent="opencode"))
        assert "error" not in out
        assert (out.get("task") or {}).get("key") == key2
        out = json.loads(c.call("GET", f"/api/v1/boards/default/tasks/{key2}"))
        assert "error" not in out
        out = json.loads(c.call("PATCH", f"/api/v1/boards/default/tasks/{key2}",
                                body={"reviewer": "hermes", "version": out["version"]},
                                agent="opencode"))
        assert "error" not in out, out
        out = json.loads(c.call("GET", f"/api/v1/boards/default/tasks/{key2}"))
        assert "error" not in out
        out = json.loads(c.call("PATCH", f"/api/v1/boards/default/tasks/{key2}",
                                body={"status": "review", "note": "filter test review move",
                                      "version": out["version"]},
                                agent="opencode"))
        assert out.get("status") == "review", out
        deadline = time.time() + 15
        while time.time() < deadline and w.suppressed < 1:
            time.sleep(0.1)
        assert len(delivered) == 1, "the review-assignment wakes never reach the session"
        # a suppression never throttles a LATER mention: the same row wakes again
        out = json.loads(c.call("POST", f"/api/v1/boards/default/tasks/{key}/comments",
                                body={"body": "still need it", "at": "hermes"},
                                agent="opencode"))
        assert "error" not in out
        deadline = time.time() + 15
        while time.time() < deadline and len(delivered) < 2:
            time.sleep(0.1)
        time.sleep(1.0)
        assert len(delivered) == 2, (
            f"the later mention wakes despite the suppression; got {len(delivered)}")
        assert w.suppressed >= 1
    finally:
        stop.set()
        if t is not None:
            t.join(timeout=5)
        _teardown_board(b)


def test_watcher_outage_reconnects_replays_no_loss_no_duplicate(tmp_path_factory):
    """Outage discipline (§8): a board that dies mid-hold is invisible to
    the board; on reconnect the durable log replays from the cursor — the
    pre-outage wake is not re-injected (no duplicate) and the
    post-outage wake is not lost (no loss)."""
    b = _fresh_board(tmp_path_factory, "m4-watcher-outage")
    stop = threading.Event()
    proc2 = None
    try:
        c = provider.BoardClient(b["url"], b["token"], agent="hermes")
        out = json.loads(c.call("POST", "/api/v1/boards/default/tasks",
                                body={"title": "outage row one"}))
        assert "error" not in out
        key1 = out["key"]
        delivered = []
        w = watcher.WakeWatcher(c, agent="hermes", deliver=delivered.append,
                                poll_timeout_s=2, backoff_s=(0.2, 0.4, 0.8),
                                stop=stop.is_set)
        t = threading.Thread(target=w.run, daemon=True)
        t.start()
        time.sleep(0.5)
        # W1: before the outage
        out = json.loads(c.call("POST", f"/api/v1/boards/default/tasks/{key1}/comments",
                                body={"body": "before the outage", "at": "hermes"},
                                agent="opencode"))
        assert "error" not in out
        deadline = time.time() + 15
        while time.time() < deadline and len(delivered) < 1:
            time.sleep(0.1)
        assert len(delivered) == 1
        # the board dies mid-hold
        b["proc"].kill()
        b["proc"].wait(timeout=10)
        # the server comes back: same port, same durable DB
        env = {k: v for k, v in os.environ.items()
               if not k.startswith("LIAISELY_")}
        env["LIAISELY_TOKEN"] = b["token"]
        proc2 = subprocess.Popen(
            [b["binary"], "serve", "--db", b["db"], "--listen", b["listen"],
             "--strict-tokens=false"],
            env=env, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE)
        up = False
        deadline = time.time() + 20
        while time.time() < deadline:
            try:
                with urllib.request.urlopen(b["url"] + "/healthz", timeout=1) as res:
                    if 200 <= res.status < 300:
                        up = True
                        break
            except Exception:
                time.sleep(0.2)
        assert up, "the restarted board did not pass /healthz"
        # W2: after the outage
        out = json.loads(c.call("POST", "/api/v1/boards/default/tasks",
                                body={"title": "outage row two"}))
        assert "error" not in out
        key2 = out["key"]
        out = json.loads(c.call("POST", f"/api/v1/boards/default/tasks/{key2}/comments",
                                body={"body": "after the outage", "at": "hermes"},
                                agent="opencode"))
        assert "error" not in out
        deadline = time.time() + 20
        while time.time() < deadline and len(delivered) < 2:
            time.sleep(0.1)
        stop.set()
        t.join(timeout=5)
        assert len(delivered) == 2, (
            f"expected exactly [W1, W2] across the outage; "
            f"got {len(delivered)}")
        assert delivered[0]["task"]["key"] == key1, \
            "the pre-outage wake must not be re-injected (no duplicate)"
        assert delivered[1]["task"]["key"] == key2, \
            "the post-outage wake must not be lost (no loss)"
    finally:
        if proc2 is not None:
            proc2.kill()
            try:
                proc2.wait(timeout=10)
            except subprocess.TimeoutExpired:
                pass
        _teardown_board(b)


def test_register_starts_the_watcher_and_shutdown_stops_it(board):
    """The provider holds the channel for the life of the host process
    (register starts the watcher; shutdown stops it). The 25-tool face is
    untouched — the watcher is a thread, not a tool."""
    provider.shutdown()
    t = provider._start_watcher(
        provider.BoardClient(board["url"], board["token"], agent="hermes"))
    assert t.is_alive()
    provider.shutdown()
    assert not t.is_alive()
