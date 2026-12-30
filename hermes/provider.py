"""Liaisely board plugin (Hermes Agent).

The board surface as 25 tools — the MCP face minus its MCP-only
exclusions (``task_handover``: the human-decided transfer has no
Hermes-side workflow; ``task_pr_report``: the board's poller and the CLI
carry the PR facts on the hermes side; the docs face (``doc_*``) and the
notes face (``note_*``): the hermes side reads documents through the
board's web page and the CLI) — driven over the REST face by a
thin stdlib HTTP client. There is no board logic here:
transitions, claims, review gates, evidence notes and the audit trail
are enforced by the board's engine;
this file only speaks its wire contract.

Config: $HERMES_HOME/config.yaml under ``plugins.liaisely``::

    plugins:
      liaisely:
        url: http://<board-host>:8790   # board host (required; or LIAISELY_URL)
        token: <bearer token>         # required; or LIAISELY_TOKEN
        agent: hermes                 # your audit-trail identity (default "hermes")
        board: default                # default board key (optional)
        watch: false                  # opt-in the resident watcher; default off
                                      # (or LIAISELY_WATCH=1). Off = context-only.
        wake_filter: off              # opt-in (LIA-978): "mention" injects only
                                      # wakes triggered by a mention on a real
                                      # comment (or LIAISELY_WAKE_FILTER).
                                      # Off = inject every delivered wake.
        receipts_row: ""              # opt-in (DOC-3 §5, LIA-997): the standing
                                      # receipts channel row the daily digest +
                                      # start receipts post to (or
                                      # LIAISELY_RECEIPTS_ROW). Unset = the
                                      # receipt carrier is INERT (zero behavior
                                      # change).

The config fields also fall back to the LIAISELY_URL / LIAISELY_TOKEN /
LIAISELY_AGENT / LIAISELY_WATCH environment variables (the same controls the
CLI and the MCP spawn use), so a profile clone or a cron job can point the
plugin at a board without touching config.yaml.

Token rotation: the token is read when the plugin registers.
If the server re-issues tokens, the first call that comes back 401
(AUTH_REQUIRED) re-reads the token from the config source ONCE and
retries the request — a rotation does not cost a gateway restart. While
the token is valid no re-read happens (the happy path is unchanged). If
the re-read cannot produce a token the server accepts, the tool error
names the stale-token cause (update the config token or restart the
gateway) instead of the generic bearer message.

Hermes plugin tool contract (read from the hermes-agent docs):
``registry.register(name, toolset, schema, handler, check_fn, requires_env)``.
Handlers MUST return JSON strings; errors as ``{"error": "..."}``. ``check_fn``
gates availability; async handlers are supported (these are sync); the
per-session ``task_id`` kwarg is accepted and ignored.

Error convention: the board's canonical error envelope
(``{"error": {"code", "message", ...}}``) IS the plugin's error convention —
a non-2xx body that parses as the envelope is returned verbatim, so the agent
sees the same codes on every face (NOT_FOUND, VERSION_CONFLICT, NOT_READY,
NOTE_REQUIRED, NOT_ASSIGNEE, ...). Transport failures are wrapped as
``{"error": "board request failed: ..."}``.
"""

from __future__ import annotations

import json
import logging
import os
import threading
import urllib.error
import urllib.parse
import urllib.request

logger = logging.getLogger(__name__)

TOOLSET = "liaisely"
_DEFAULT_AGENT = "hermes"
_DEFAULT_TIMEOUT_S = 60      # ordinary calls
_WAIT_MARGIN_S = 10          # long-poll deadline beyond the requested wait (Go client parity)
_MAX_TIMEOUT_S = 55         # server-capped event_wait window


def _load_plugin_config() -> dict:
    """``plugins.liaisely`` from the hermes config; {} when absent.

    Same lazy-import shape: a broken config load must
    never break plugin import (the tools then simply fail check_fn)."""
    try:
        from hermes_cli.config import cfg_get, load_config_readonly
        return cfg_get(load_config_readonly(), "plugins", "liaisely", default={}) or {}
    except Exception as exc:
        logger.warning("liaisely plugin config load failed (%s) — using defaults", exc)
        return {}


def _config_token(cfg: dict) -> str:
    """The token the config source holds: the config field first, the
    LIAISELY_TOKEN env as the fallback (the same precedence from_config
    uses). The 401 re-read calls this again on the freshly
    loaded config, so a server-side token rotation is picked up without a
    gateway restart."""
    return cfg.get("token", "") or os.environ.get("LIAISELY_TOKEN", "")


def _watch_enabled(cfg: dict) -> bool:
    """Opt-in: the resident watcher runs only when explicitly enabled. The
    config ``watch`` field wins; else the LIAISELY_WATCH env (1/true/on/yes,
    case-insensitive). Default off — the watcher injects into live sessions,
    so an absent or ambiguous value never runs it."""
    truthy = ("1", "true", "on", "yes")
    v = cfg.get("watch")
    if v is None:
        return (os.environ.get("LIAISELY_WATCH") or "").strip().lower() in truthy
    if isinstance(v, bool):
        return v
    if isinstance(v, str):
        return v.strip().lower() in truthy
    return bool(v)


def _parse_wake_filter(raw):
    """One source's wake-filter decision (LIA-978): "mention"/"off" for the
    recognized values; None when the source carries NO decision (unset or
    empty) — or carries an UNRECOGNIZED value (the caller warns on a
    non-empty unrecognized value). The fail-open shape mirrors the pi
    adapter's parseWakeFilter: ambiguity never resolves to suppression."""
    if raw is None:
        return None
    if not isinstance(raw, str):
        return None  # a non-string (bool/number) is unrecognized
    s = raw.strip().lower()
    if not s:
        return None
    if s in ("mention", "mentions"):
        return "mention"
    if s in ("off", "none", "0", "false"):
        return "off"
    return None  # unrecognized — the caller warns


def _wake_filter_mode(cfg: dict) -> str:
    """Opt-in wake filter (LIA-978): "mention" delivers only wakes whose
    trigger is a mention on a REAL comment (comment_id > 0 — carrier
    mentions, the review-assignment rung, are suppressed); "off" (default)
    delivers every wake addressed to the agent. Precedence: the
    LIAISELY_WAKE_FILTER env wins when it carries a decision; else the
    config ``wake_filter`` field; else "off". The ambiguity direction is
    fail-OPEN — the INVERSE of watch: an unrecognized non-empty value
    warns and resolves to "off" (inject everything), because a filter that
    swallows wakes on a typo is worse than one that did not filter."""
    env_raw = os.environ.get("LIAISELY_WAKE_FILTER")
    mode = _parse_wake_filter(env_raw)
    if mode is None:
        mode = _parse_wake_filter(cfg.get("wake_filter"))
    if mode is not None:
        return mode
    # No decision from either source: warn if a source carried a value that
    # simply did not parse (the fail-open direction), then "off".
    for src, raw in (("LIAISELY_WAKE_FILTER", env_raw),
                     ("wake_filter", cfg.get("wake_filter"))):
        if raw is None:
            continue
        if not isinstance(raw, str) or raw.strip():
            logger.warning(
                "liaisely: %s = %r is not recognized (expected \"mention\" "
                "or \"off\") — ignoring it, delivering every wake (a filter "
                "never silently swallows wakes)", src, raw)
            break
    return "off"


def _err(message: str) -> str:
    """The plugin's error convention: one JSON string with an 'error' key."""
    return json.dumps({"error": message})


def _q(s: str) -> str:
    """Path-segment escape for a board/task key (keys are [A-Za-z0-9-], but
    escape anyway: the board is the law, its keys are not a threat model)."""
    return urllib.parse.quote(s, safe="")


class BoardClient:
    """One REST client per (url, token, agent) triple.

    Stateless (one request per tool call), so the per-call ``agent``
    override is a header swap, and many calls can be in flight without
    shared mutable state."""

    def __init__(self, url: str, token: str, agent: str = "", board: str = "",
                 token_reload=None):
        self.url = (url or "").rstrip("/")
        self.token = token or ""
        self.agent = agent or _DEFAULT_AGENT
        self.board = board or ""
        # A zero-arg callable returning the token the config source
        # holds NOW ("" when it holds none). The token is read at register()
        # time, so a server-side rotation leaves this client holding a stale
        # copy for the process lifetime; token_reload is the recovery path
        # (re-read + one retry on a 401, without a gateway restart). None =
        # no re-read source (direct construction, tests): a 401 passes the
        # board's envelope through verbatim.
        self.token_reload = token_reload

    @classmethod
    def from_config(cls, cfg: dict) -> "BoardClient":
        """config.yaml fields first, LIAISELY_* env as the fallback (PR-5)."""
        return cls(
            url=cfg.get("url", "") or os.environ.get("LIAISELY_URL", ""),
            token=cfg.get("token", "") or os.environ.get("LIAISELY_TOKEN", ""),
            agent=cfg.get("agent", "") or os.environ.get("LIAISELY_AGENT", ""),
            board=cfg.get("board", "") or "",
        )

    # ---- availability -----------------------------------------------------

    def configured(self) -> bool:
        return bool(self.url and self.token)

    def check_fn(self) -> bool:
        """Gates availability: config present AND the board answers /healthz.
        A board that is down (or mis-typed) must not offer 18 dead tools."""
        if not self.configured():
            return False
        try:
            status, _ = self._raw("GET", "/healthz", timeout=3)
            return 200 <= status < 300
        except Exception:
            return False

    def requires_env(self) -> tuple:
        """Env vars the tools depend on, when the config does not supply the
        value itself (the token may live in LIAISELY_TOKEN instead)."""
        return ("LIAISELY_TOKEN",) if not self.token else ()

    # ---- transport ----------------------------------------------------------

    def _raw(self, method: str, path: str, body=None, agent: str = "",
             timeout: int = _DEFAULT_TIMEOUT_S) -> tuple:
        """One HTTP call. Returns (status, body_bytes); raises on transport
        failure, which the caller maps to the error convention."""
        data, headers = None, {"Accept": "application/json"}
        if body is not None:
            data = json.dumps(body).encode()
            headers["Content-Type"] = "application/json"
        if self.token:
            headers["Authorization"] = "Bearer " + self.token
        who = agent or self.agent
        if who:
            headers["X-Agent"] = who
        req = urllib.request.Request(self.url + path, data=data, headers=headers, method=method)
        with urllib.request.urlopen(req, timeout=timeout) as res:
            return res.status, res.read()

    def call(self, method: str, path: str, body=None, agent: str = "",
             timeout: int = _DEFAULT_TIMEOUT_S) -> str:
        """A REST call rendered as a JSON string under the plugin convention.

        2xx        → the board's canonical body verbatim
        non-2xx    → the canonical error envelope verbatim (it IS the
                     {"error": ...} convention), or a wrapped plain error
        transport  → {"error": "board request failed: ..."}

        401 (AUTH_REQUIRED): the token was rejected — the server
        re-issued tokens and this client still holds its start-time copy
        (the config was read once, at register). The token source is
        re-read ONCE and the request retried with the fresh token (safe:
        a 401 means the request body was never applied); a recovery
        adopts the fresh token for later calls. While the token is valid
        the re-read never happens — the happy path costs no extra config
        reads. When the re-read cannot produce a token the server will
        accept, the error names the stale-token cause (update the config
        token or restart the gateway) instead of the generic bearer
        message.
        """
        out, status = self._call_once(method, path, body=body, agent=agent, timeout=timeout)
        if status != 401:
            return out
        if self.token_reload is None:
            # No config source wired (direct construction): the board's
            # canonical 401 envelope is the answer — unchanged behavior.
            return out
        fresh = self.token_reload()
        if not fresh:
            return _err("board token rejected (AUTH_REQUIRED): no token available in "
                        "the plugin config — set 'token' in config.yaml (or "
                        "LIAISELY_TOKEN) and retry")
        if fresh == self.token:
            return _err("board token rejected (AUTH_REQUIRED): the token in the plugin "
                        "config is stale — update it to the server's current token "
                        "(config.yaml 'token' or LIAISELY_TOKEN), or restart the "
                        "gateway to re-read the config")
        self.token = fresh
        out, status = self._call_once(method, path, body=body, agent=agent, timeout=timeout)
        if status != 401:
            return out
        # A freshly re-read token was also rejected: the same cause, said once.
        return _err("board token rejected (AUTH_REQUIRED): the token re-read from the "
                    "plugin config is also stale — update it to the server's current "
                    "token (config.yaml 'token' or LIAISELY_TOKEN), or restart the "
                    "gateway to re-read the config")

    def _call_once(self, method: str, path: str, body=None, agent: str = "",
                   timeout: int = _DEFAULT_TIMEOUT_S) -> tuple:
        """One attempt, rendered. Returns (json_string, status): the HTTP
        status, or None for a transport failure (the json_string already
        carries the error convention)."""
        try:
            status, data = self._raw(method, path, body=body, agent=agent, timeout=timeout)
        except urllib.error.HTTPError as e:
            # urllib raises on non-2xx, but the response body is the
            # board's error envelope — read it back out of the exception.
            try:
                data = e.read()
            except Exception:
                data = b""
            status = e.code
        except Exception as exc:  # URLError, timeout, refused, DNS...
            return _err(f"board request failed: {exc}"), None
        text = data.decode("utf-8", "replace")
        if 200 <= status < 300:
            return text, status
        try:
            env = json.loads(text)
            if isinstance(env, dict) and isinstance(env.get("error"), dict) and env["error"].get("code"):
                return text, status  # canonical envelope: verbatim
        except ValueError:
            pass
        return _err(f"server returned HTTP {status}: {text.strip()[:500]}"), status

    def board_key(self, board) -> tuple:
        """Resolve the board key: argument > config default > the server's
        sole board (the MCP host's fallback rule, restated in Python).
        Returns (key, error_json) — exactly one is non-empty."""
        key = board or self.board
        if key:
            return key, ""
        out = self.call("GET", "/api/v1/boards")
        try:
            items = json.loads(out)["items"]
        except (ValueError, KeyError, TypeError):
            return "", out  # call() already returned a JSON error string
        if len(items) == 1:
            return items[0]["key"], ""
        return "", _err(f"board required (server hosts {len(items)} boards; pass 'board')")


def build_tools(c: BoardClient) -> list:
    """The 24 (name, schema, handler) triples — the MCP face minus its
    two MCP-only exclusions (the list is pinned by the test suite in
    test_provider.py).

    Each handler is one REST call: arguments map straight onto the wire
    (see internal/api/client.go for the canonical shapes)."""

    def need(args: dict, *names) -> str:
        missing = [n for n in names if not args.get(n)]
        if missing:
            return _err(f"missing required argument(s): {', '.join(missing)}")
        return ""

    def h(fn):
        def wrapped(args: dict, **kwargs) -> str:  # kwargs carries task_id et al.
            return fn(args or {})
        return wrapped

    BOARD = {"board": {"type": "string",
                       "description": "board key (default: the config's board, else the server's sole board)"}}
    AGENT = {"agent": {"type": "string",
                       "description": "acting agent identity — your name in the audit trail (default: the config's agent)"}}

    def schema(desc: str, props: dict, required=()) -> dict:
        return {
            "description": desc,
            "parameters": {
                "type": "object",
                "properties": {k: v for k, v in props.items()},
                "required": list(required),
            },
        }

    def merge(*dicts) -> dict:
        out = {}
        for d in dicts:
            out.update(d)
        return out

    # ---- the work loop ------------------------------------------------------

    def task_claim(args):
        key, err = c.board_key(args.get("board"))
        if err:
            return err
        task_key = args.get("key")
        if task_key:
            # Keyed claim: the named row (the engine's fail-loud envelope —
            # NOT_ASSIGNEE, the cap refusal naming the held rows — passes
            # through untouched; a keyed claim never substitutes).
            return c.call("POST", f"/api/v1/boards/{_q(key)}/tasks/{_q(task_key)}/claim",
                          agent=args.get("agent"))
        # Board-level claim: the best ready task (or task:null when none).
        # Idempotent — a slot-occupying held task is returned with TTL
        # refreshed (heartbeat); a merge-wait row is board-owned (no slot).
        return c.call("POST", f"/api/v1/boards/{_q(key)}/claim", agent=args.get("agent"))

    def task_release(args):
        bad = need(args, "key")
        if bad:
            return bad
        key, err = c.board_key(args.get("board"))
        if err:
            return err
        # The assignee's voluntary release of a held row back to the ready
        # pool (the CLI's law): the optional note rides the event; an
        # absent version is "no concurrency check" by the engine.
        body = {}
        if args.get("note"):
            body["note"] = args["note"]
        if args.get("if_version") is not None:
            body["version"] = args["if_version"]
        return c.call("POST", f"/api/v1/boards/{_q(key)}/tasks/{_q(args['key'])}/release",
                      body=body, agent=args.get("agent"))

    def task_done(args):
        bad = need(args, "key", "note")
        if bad:
            return bad
        key, err = c.board_key(args.get("board"))
        if err:
            return err
        body = {"note": args["note"]}
        if args.get("if_version") is not None:
            body["version"] = args["if_version"]
        return c.call("POST", f"/api/v1/boards/{_q(key)}/tasks/{_q(args['key'])}/done",
                      body=body, agent=args.get("agent"))

    def task_create(args):
        bad = need(args, "title")
        if bad:
            return bad
        key, err = c.board_key(args.get("board"))
        if err:
            return err
        body = {"title": args["title"]}
        for src, dst in (("description", "description"), ("reviewer", "reviewer"),
                         ("parent", "parent"), ("status", "status")):
            if args.get(src):
                body[dst] = args[src]
        if args.get("priority") is not None:
            body["priority"] = args["priority"]
        for src, dst in (("labels", "labels"), ("blocked_by", "blocked_by")):
            if args.get(src):
                body[dst] = args[src]
        return c.call("POST", f"/api/v1/boards/{_q(key)}/tasks", body=body, agent=args.get("agent"))

    def task_get(args):
        bad = need(args, "key")
        if bad:
            return bad
        key, err = c.board_key(args.get("board"))
        if err:
            return err
        return c.call("GET", f"/api/v1/boards/{_q(key)}/tasks/{_q(args['key'])}")

    def task_brief(args):
        bad = need(args, "key")
        if bad:
            return bad
        key, err = c.board_key(args.get("board"))
        if err:
            return err
        # The deterministic briefing pack: the task, its
        # dependency summaries, its recent events, the board's law.
        # Pure read — the server composes, the client stays thin.
        return c.call("GET", f"/api/v1/boards/{_q(key)}/tasks/{_q(args['key'])}/briefing")

    def task_list(args):
        key, err = c.board_key(args.get("board"))
        if err:
            return err
        q = {}
        for p in ("status", "assignee", "reviewer", "label", "parent"):
            if args.get(p):
                q[p] = args[p]
        if args.get("limit"):
            q["limit"] = args["limit"]
        if args.get("cursor"):
            q["cursor"] = args["cursor"]
        qs = ("?" + urllib.parse.urlencode(q)) if q else ""
        return c.call("GET", f"/api/v1/boards/{_q(key)}/tasks{qs}")

    def task_search(args):
        bad = need(args, "q")
        if bad:
            return bad
        key, err = c.board_key(args.get("board"))
        if err:
            return err
        q = {"q": args["q"]}
        if args.get("limit"):
            q["limit"] = args["limit"]
        if args.get("cursor"):
            q["cursor"] = args["cursor"]
        return c.call("GET", f"/api/v1/boards/{_q(key)}/tasks/search?" +
                      urllib.parse.urlencode(q))

    def task_move(args):
        bad = need(args, "key", "to")
        if bad:
            return bad
        key, err = c.board_key(args.get("board"))
        if err:
            return err
        body = {"status": args["to"]}
        if args.get("note"):
            body["note"] = args["note"]
        if args.get("if_version") is not None:
            body["version"] = args["if_version"]  # absent → the server says "version required"
        return c.call("PATCH", f"/api/v1/boards/{_q(key)}/tasks/{_q(args['key'])}",
                      body=body, agent=args.get("agent"))

    def task_patch(args):
        bad = need(args, "key", "if_version")
        if bad:
            return bad
        key, err = c.board_key(args.get("board"))
        if err:
            return err
        # One field patch, any subset:
        # absent keys stay untouched (pointer semantics on the wire);
        # an empty string clears reviewer/due/description. if_version is
        # the if_version law — the wire contract requires it.
        body = {"version": args["if_version"]}
        for p in ("status", "note", "priority"):
            if args.get(p) is not None:
                body[p] = args[p]
        for p in ("reviewer", "due", "title", "description"):
            if args.get(p) is not None:
                body[p] = args[p]
        for p in ("labels", "paths", "artifacts"):
            if args.get(p) is not None:
                body[p] = args[p]
        return c.call("PATCH", f"/api/v1/boards/{_q(key)}/tasks/{_q(args['key'])}",
                      body=body, agent=args.get("agent"))

    def task_subtree_move(args):
        bad = need(args, "key", "to")
        if bad:
            return bad
        key, err = c.board_key(args.get("board"))
        if err:
            return err
        body = {"status": args["to"]}
        if args.get("note"):
            body["note"] = args["note"]
        return c.call("POST",
                      f"/api/v1/boards/{_q(key)}/tasks/{_q(args['key'])}/subtree/move",
                      body=body, agent=args.get("agent"))

    def task_unblock(args):
        bad = need(args, "key")
        if bad:
            return bad
        key, err = c.board_key(args.get("board"))
        if err:
            return err
        # The blocked row's re-arm (the unblock transition): the optional
        # note rides the event (why the row re-armed); an absent version
        # is "no concurrency check" by the engine.
        body = {}
        if args.get("note"):
            body["note"] = args["note"]
        if args.get("if_version") is not None:
            body["version"] = args["if_version"]
        return c.call("POST", f"/api/v1/boards/{_q(key)}/tasks/{_q(args['key'])}/unblock",
                      body=body, agent=args.get("agent"))

    def task_comment(args):
        bad = need(args, "key", "body")
        if bad:
            return bad
        key, err = c.board_key(args.get("board"))
        if err:
            return err
        body = {"body": args["body"]}
        if args.get("at"):
            body["at"] = args["at"]  # mention: emits a 'mentioned' event for that agent
        return c.call("POST", f"/api/v1/boards/{_q(key)}/tasks/{_q(args['key'])}/comments",
                      body=body, agent=args.get("agent"))

    def task_comments(args):
        bad = need(args, "key")
        if bad:
            return bad
        key, err = c.board_key(args.get("board"))
        if err:
            return err
        # The REST face's task read returns the bare task only — the comment
        # thread (the resume point) lives on its own endpoint.
        return c.call("GET", f"/api/v1/boards/{_q(key)}/tasks/{_q(args['key'])}/comments")

    def task_approve(args):
        bad = need(args, "key", "note")
        if bad:
            return bad
        return _review(args, "approve")

    def task_reject(args):
        bad = need(args, "key", "note")
        if bad:
            return bad
        return _review(args, "reject")

    def _review(args, verb):
        key, err = c.board_key(args.get("board"))
        if err:
            return err
        body = {"note": args["note"]}  # the reviewer's evidence / what to change
        if args.get("if_version") is not None:
            body["version"] = args["if_version"]
        return c.call("POST", f"/api/v1/boards/{_q(key)}/tasks/{_q(args['key'])}/{verb}",
                      body=body, agent=args.get("agent"))

    # ---- boards / observation ------------------------------------------------

    def board_list(args):
        return c.call("GET", "/api/v1/boards")

    def board_export(args):
        key, err = c.board_key(args.get("board"))
        if err:
            return err
        return c.call("GET", f"/api/v1/export?board={_q(key)}")

    def board_workflow(args):
        key, err = c.board_key(args.get("board"))
        if err:
            return err
        out = c.call("GET", f"/api/v1/boards/{_q(key)}")
        try:
            return json.dumps(json.loads(out)["workflow"])
        except (ValueError, KeyError, TypeError):
            return out  # already an error JSON string

    def board_stats(args):
        # Optional board selector (mirrors event_wait): present scopes
        # every field to the named board — an unknown board is the
        # server's NOT_FOUND refusal, never a silently dropped selector
        # returning the global payload; absent stays the global view.
        q = {}
        if args.get("board"):
            q["board"] = args["board"]
        path = "/api/v1/stats"
        if q:
            path += "?" + urllib.parse.urlencode(q)
        return c.call("GET", path)

    def event_wait(args):
        timeout_s = args.get("timeout_s", 30)
        try:
            timeout_s = int(timeout_s)
        except (TypeError, ValueError):
            return _err("timeout_s must be an integer (0..55; 0 = snapshot, no wait)")
        if not 0 <= timeout_s <= _MAX_TIMEOUT_S:
            return _err(f"timeout_s must be 0..{_MAX_TIMEOUT_S} (0 = no wait)")
        q = {"since": args.get("since", 0), "timeout": timeout_s}
        if args.get("board"):
            q["board"] = args["board"]
        if args.get("tail") is not None:
            try:
                tail = int(args["tail"])
            except (TypeError, ValueError):
                return _err("tail must be an integer (>= 0)")
            if tail < 0:
                return _err("tail must be non-negative")
            q["tail"] = tail
        # The client deadline runs past the server's wait (Go client parity):
        # a hung socket must not wedge the idle loop. (With a tail the
        # server returns immediately — the snapshot face ignores the
        # timeout — so the margin is never spent.)
        return c.call("GET", "/api/v1/events?" + urllib.parse.urlencode(q),
                      timeout=timeout_s + _WAIT_MARGIN_S)

    def who(args):
        return c.call("GET", "/api/v1/who")

    def attention(args):
        key, err = c.board_key(args.get("board"))
        if err:
            return err
        # The pending-decision window: pure read, paged
        # like the list verbs. actor absent = the actor-independent
        # reasons only.
        q = {}
        for p in ("actor", "limit", "cursor"):
            if args.get(p) is not None:
                q[p] = args[p]
        qs = ("?" + urllib.parse.urlencode(q)) if q else ""
        return c.call("GET", f"/api/v1/boards/{_q(key)}/attention{qs}")

    def summary(args):
        key, err = c.board_key(args.get("board"))
        if err:
            return err
        # The one-call board read: the actor's active
        # rows, the pending-decision window, the roster, the board's
        # counts. Pure read: no state change, no events. actor absent
        # = no me section (the actor-independent attention reasons
        # still surface).
        qs = (
            "?" + urllib.parse.urlencode({"actor": args["actor"]})
            if args.get("actor") is not None
            else ""
        )
        return c.call("GET", f"/api/v1/boards/{_q(key)}/summary{qs}")

    def ask(args):
        bad = need(args, "question")
        if bad:
            return bad
        key, err = c.board_key(args.get("board"))
        if err:
            return err
        # Natural-language question: the server runs the
        # deterministic intent rules first (no LLM — a matched question
        # runs the underlying READ call directly) and falls back to the
        # server's LLM only when no rule matches (an LLM-less server
        # answers the fail-closed envelope). agent scopes the actor
        # intents (my queue, attention) to the acting identity.
        return c.call("GET", f"/api/v1/boards/{_q(key)}/ask?" +
                      urllib.parse.urlencode({"q": args["question"]}),
                      agent=args.get("agent"))

    return [
        ("task_claim",
         schema("Claim the best ready task, or the named row when key is given "
                "(keyed claim; the engine's fail-loud envelope passes through "
                "untouched). Idempotent: a held task is returned with its TTL "
                "refreshed — it doubles as your heartbeat. A keyed claim "
                "answers for the NAMED row: it heartbeats the row only when "
                "it is your own active hold, otherwise it claims that row — "
                "under cap pressure the refusal names the held rows and the "
                "cap, never another row. Returns task:null "
                "when nothing is ready (pool claim only), which is a success, "
                "not an error.",
                merge(BOARD, AGENT, {
                    "key": {"type": "string",
                            "description": "task key (e.g. abc-7); omit for the pool claim"}})),
         h(task_claim)),
        ("task_release",
         schema("Release a held task back to the ready pool: the assignee's voluntary "
                "release (the row is re-armed for any agent — assignee and claim TTL "
                "cleared). Active-role rows only — review rows exit via approve/reject, "
                "blocked rows via unblock. The note is optional; it rides the event.",
                merge(BOARD, AGENT, {
                    "key": {"type": "string", "description": "task key (e.g. abc-7)"},
                    "note": {"type": "string", "description": "release note (optional; rides the event)"},
                    "if_version": {"type": "integer", "description": "expected task version (optimistic concurrency; absent = no concurrency check)"}}),
                required=("key",)),
         h(task_release)),
        ("task_done",
         schema("Finish a task you hold, WITH an evidence note (required: what proves the work "
                "is done). Pass if_version from your last read for optimistic concurrency.",
                merge(BOARD, AGENT, {
                    "key": {"type": "string", "description": "task key (e.g. abc-7)"},
                    "note": {"type": "string", "description": "evidence note (required)"},
                    "if_version": {"type": "integer", "description": "expected task version (optimistic concurrency)"}}),
                required=("key", "note")),
         h(task_done)),
        ("task_create",
         schema("Create a task: imperative title; description = context + acceptance criteria + "
                "required evidence; labels for routing; priority 0..5 (default 2).",
                merge(BOARD, AGENT, {
                    "title": {"type": "string", "description": "task title (required, imperative)"},
                    "description": {"type": "string", "description": "markdown context + acceptance criteria"},
                    "priority": {"type": "integer", "description": "priority 0..5 (default 2)"},
                    "reviewer": {"type": "string", "description": "reviewer agent (enables the review gate)"},
                    "labels": {"type": "array", "items": {"type": "string"}, "description": "labels"},
                    "parent": {"type": "string", "description": "parent task key (same board)"},
                    "blocked_by": {"type": "array", "items": {"type": "string"}, "description": "blocker task keys (same board)"},
                    "status": {"type": "string", "description": "start status key (default: the board's start role; only start/ready roles)"}}),
                required=("title",)),
         h(task_create)),
        ("task_get",
         schema("Read a task (the board's current truth — re-read after any VERSION_CONFLICT).",
                merge(BOARD, {"key": {"type": "string", "description": "task key (e.g. abc-7)"}}),
                required=("key",)),
         h(task_get)),
        ("task_brief",
         schema("Read a task's deterministic briefing pack (the composed wake context): the "
                "task, its dependency summaries (each blocker and each blocked dependent), its "
                "recent events, and the board's law summary (claim config + review gate). No "
                "LLM — deterministic by law. Use it to resume a row's context.",
                merge(BOARD, {"key": {"type": "string", "description": "task key (e.g. abc-7)"}}),
                required=("key",)),
         h(task_brief)),
        ("task_list",
         schema("List tasks with filters (status, assignee, reviewer, label, parent) and "
                "pagination (limit default 50, cursor from next_cursor).",
                merge(BOARD, {
                    "status": {"type": "string", "description": "filter: status key"},
                    "assignee": {"type": "string", "description": "filter: assignee agent"},
                    "reviewer": {"type": "string", "description": "filter: reviewer agent"},
                    "label": {"type": "string", "description": "filter: label"},
                    "parent": {"type": "string", "description": "filter: parent task key"},
                    "limit": {"type": "integer", "description": "page size (default 50, max 200)"},
                    "cursor": {"type": "string", "description": "page cursor (integer offset from next_cursor)"}})),
         h(task_list)),
        ("task_search",
         schema("Full-text search over task titles, descriptions, and comment "
                "bodies: whitespace-separated terms, every term must match, ranked "
                "by BM25, ties by task id. Empty q = empty result. "
                "Cursor-paginated like task_list (limit default 50, max 200; "
                "cursor from next_cursor).",
                merge(BOARD, {
                    "q": {"type": "string", "description": "search text: whitespace-separated terms, all must match (each term is a phrase); empty = empty result"},
                    "limit": {"type": "integer", "description": "page size (default 50, max 200)"},
                    "cursor": {"type": "string", "description": "page cursor (integer offset from next_cursor)"}}),
                required=("q",)),
         h(task_search)),
        ("task_move",
         schema("Move a task to another status (the target keys come from board_workflow). "
                "if_version is the board's optimistic-concurrency guard: a move without it is "
                "refused. A note is required by the law for note-gated targets and blocking.",
                merge(BOARD, AGENT, {
                    "key": {"type": "string", "description": "task key"},
                    "to": {"type": "string", "description": "target status key (see board_workflow)"},
                    "note": {"type": "string", "description": "note (required by the law for note-gated targets and blocking)"},
                    "if_version": {"type": "integer", "description": "expected task version (optimistic concurrency)"}}),
                required=("key", "to")),
         h(task_move)),
        ("task_patch",
         schema("Patch a task's fields in one call — any subset: status (the full move law "
                "applies, including the note gate), note, priority (0..5), reviewer (empty "
                "string clears), labels (replaced whole), paths (the declared scope — "
                "assignee-only; empty list clears), artifacts (the PR wire — assignee-only; "
                "empty list clears), due (ISO-8601; empty string clears), title/description "
                "(the amend — only while the row is unclaimed and artifact-free). if_version "
                "is REQUIRED (optimistic concurrency: read the version from your last read, "
                "pass it back; on VERSION_CONFLICT re-read and retry).",
                merge(BOARD, AGENT, {
                    "key": {"type": "string", "description": "task key (e.g. abc-7)"},
                    "if_version": {"type": "integer", "description": "expected task version (REQUIRED — optimistic concurrency)"},
                    "status": {"type": "string", "description": "target status key (the full move law applies)"},
                    "note": {"type": "string", "description": "note: the evidence for a done move, the reason for a block"},
                    "priority": {"type": "integer", "description": "priority 0..5"},
                    "reviewer": {"type": "string", "description": "reviewer agent (no self-review; empty string clears)"},
                    "labels": {"type": "array", "items": {"type": "string"}, "description": "labels, replaced whole (absent = unchanged)"},
                    "paths": {"type": "array", "items": {"type": "string"}, "description": "declared scope, repo-relative path globs, replaced whole (assignee-only)"},
                    "artifacts": {"type": "array", "description": "deliverable references, replaced whole (assignee-only). kind pr: ref = the PR number, url optional"},
                    "due": {"type": "string", "description": "schedule, ISO-8601 (absent = unchanged; empty string clears)"},
                    "title": {"type": "string", "description": "title amend (unclaimed + artifact-free rows only)"},
                    "description": {"type": "string", "description": "description amend (unclaimed + artifact-free rows only; empty string clears)"}}),
                required=("key", "if_version")),
         h(task_patch)),
        ("task_subtree_move",
         schema("Move a task's WHOLE subtree (the root plus every descendant, "
                "children before parent) to a target status in one call. Each row "
                "rides the normal move law — its own event, terminal is final, "
                "note gate, assignee invariant — and a row the workflow refuses "
                "is reported with its code and message while the run continues. "
                "The result is the per-row report: rows plus the succeeded vs "
                "refused counts.",
                merge(BOARD, AGENT, {
                    "key": {"type": "string", "description": "root task key of the subtree (e.g. abc-7)"},
                    "to": {"type": "string", "description": "target status key (applied to every row: the root plus all descendants)"},
                    "note": {"type": "string", "description": "note (required by the law for note-gated targets; applied to every row)"}}),
                required=("key", "to")),
         h(task_subtree_move)),
        ("task_unblock",
         schema("Re-arm a blocked task: the unblock transition (the blocked row returns to "
                "the ready pool). The note is optional — why the row re-armed — and rides "
                "the transition event. if_version is the optimistic-concurrency guard "
                "(absent = no concurrency check).",
                merge(BOARD, AGENT, {
                    "key": {"type": "string", "description": "task key (must be in the blocked role)"},
                    "note": {"type": "string", "description": "note (why the row re-armed; rides the event)"},
                    "if_version": {"type": "integer", "description": "expected task version (optimistic concurrency; absent = no concurrency check)"}}),
                required=("key",)),
         h(task_unblock)),
        ("task_comment",
         schema("Comment on a task. End the body with @name (the 'at' parameter) to mention an "
                "agent — it emits a 'mentioned' event they should answer.",
                merge(BOARD, AGENT, {
                    "key": {"type": "string", "description": "task key"},
                    "body": {"type": "string", "description": "comment body (markdown)"},
                    "at": {"type": "string", "description": "mention an agent by name"}}),
                required=("key", "body")),
         h(task_comment)),
        ("task_comments",
         schema("Read a task's comment thread (the resume point). Comments "
                "come back newest first — the latest comment leads; read "
                "down to the oldest to resume. task_get on the REST face "
                "returns the bare task only.",
                merge(BOARD, {
                    "key": {"type": "string", "description": "task key"}}),
                required=("key",)),
         h(task_comments)),
        ("task_approve",
         schema("Approve a task in the review role (you must be its reviewer). The note carries "
                "the evidence that the acceptance criteria are met.",
                merge(BOARD, AGENT, {
                    "key": {"type": "string", "description": "task key (must be in the review role)"},
                    "note": {"type": "string", "description": "approval note (carries the evidence for the note-gated end)"},
                    "if_version": {"type": "integer", "description": "expected task version"}}),
                required=("key", "note")),
         h(task_approve)),
        ("task_reject",
         schema("Reject a task in the review role (you must be its reviewer), with a note saying "
                "what the assignee should change. A reject without a real note is noise — "
                "workers cannot act on it.",
                merge(BOARD, AGENT, {
                    "key": {"type": "string", "description": "task key (must be in the review role)"},
                    "note": {"type": "string", "description": "rejection note: what the assignee should change (required)"},
                    "if_version": {"type": "integer", "description": "expected task version"}}),
                required=("key", "note")),
         h(task_reject)),
        ("board_list",
         schema("List all boards on the server, each with its workflow (statuses + roles, claim "
                "config, review gate).", {}),
         h(board_list)),
        ("board_export",
         schema("Full board snapshot (the backup format): board, workflow, tasks, comments, agent "
                "roster, last_seq. Read-only.", BOARD),
         h(board_export)),
        ("board_workflow",
         schema("Read the board's workflow definition: statuses with their roles, claim "
                "(from/to/ttl), and review gate. Status keys are what task_move's 'to' takes.",
                BOARD),
         h(board_workflow)),
        ("board_stats",
         schema("Board monitoring: task counts by status, per-agent done/active flow, the oldest "
                "blocked task and its age, the last activity seq, and server uptime. Without "
                "board: the global view across all boards. With board: every field scoped to "
                "that board (an unknown board is a NOT_FOUND refusal).",
                {"board": {"type": "string",
                           "description": "board key to scope the stats to "
                                          "(default: absent = the global view across all boards)"}},
                ),
         h(board_stats)),
        ("attention",
         schema("The pending-decision window: the board's rows whose pending "
                "decision needs the actor's click — review-gate (the actor reviews a row in "
                "the review role), mention (@mentioned with no later comment by the actor), "
                "ops-block (blocked with the [ops] label), merge-gate (a PR artifact whose PR "
                "is open). A row matching several classes appears once, carrying every reason. "
                "actor is optional (absent = the actor-independent reasons only). "
                "Cursor-paginated like task_list. Pure read: no state change.",
                merge(BOARD, {
                    "actor": {"type": "string", "description": "whose click the window is for (absent = the actor-independent reasons only)"},
                    "limit": {"type": "integer", "description": "page size (default 50, max 200)"},
                    "cursor": {"type": "string", "description": "page cursor (integer offset from next_cursor)"}})),
         h(attention)),
        ("summary",
         schema("The one-call board read: the deterministic composition of the "
                "actor's active rows (me — the work queue, start..active roles; a held row "
                "carries awaiting_merge_since while it waits on the merge), the pending-"
                "decision window (attention, first page), the roster (who's alive, last "
                "touch, held row), and the board's counts (per-status + the waiting-on-"
                "merge block). Pure read: no state change, no events. actor is optional "
                "(absent = no me section; the actor-independent attention reasons still "
                "surface).",
                merge(BOARD, {
                    "actor": {"type": "string", "description": "whose rows the me section lists (absent = no me section)"}})),
         h(summary)),
        ("ask",
         schema("Natural-language question, deterministic answer: the question is "
                "matched against the versioned intent rules — what's blocked / what's ready / "
                "who's alive / status of <key> / what's in review / what's in my queue / what "
                "needs my attention (read the examples in the fail-closed answer for the exact "
                "phrasing). A matched question runs the underlying READ call directly: no LLM, "
                "no state, no events. A question that matches no rule falls back to the "
                "server's LLM when one is configured (an LLM-less server answers the "
                "fail-closed envelope). agent scopes the actor intents (my queue, attention) "
                "to the acting identity.",
                merge(BOARD, AGENT, {
                    "question": {"type": "string", "description": "the question (e.g. \"what's blocked\", \"status of abc-7\")"}}),
                required=("question",)),
         h(ask)),
        ("event_wait",
         schema("Long-poll the activity log: with a since cursor, returns every event with "
                "seq > since as soon as one exists, otherwise waits up to timeout_s (default 30, "
                "max 55; 0 = snapshot, no wait) and returns whatever appeared (possibly none) "
                "plus last_seq. A cursorless read (no since) is the TAIL of the log — the most "
                "recent 200 events; pass your last-seen seq to continue (and to page backwards, "
                "from the first seq returned). tail=N snapshots the last N events (no wait; "
                "mutually exclusive with since). This is the efficient way to wait for work or "
                "board changes — do not poll task_list.",
                {
                    "board": {"type": "string", "description": "board key to watch (default: the config's board, else all boards)"},
                    "since": {"type": "integer", "description": "only events with seq greater than this (default 0 = the tail — the most recent 200 events; pass your last-seen seq to continue)"},
                    "tail": {"type": "integer", "description": "snapshot the N most recent events of the log (no wait; mutually exclusive with since — a cursorless read is already the tail)"},
                    "timeout_s": {"type": "integer", "description": "max wait in seconds (default 30, max 55; 0 = snapshot, no wait)"}},
                ),
         h(event_wait)),
        ("who",
         schema("Agent roster: every known agent with liveness (alive = touched the board within "
                "5 minutes), first/last seen, and the task each holds.", {}),
         h(who)),
    ]


# ---- the watcher: the wake contract (docs/dispatcher-engagement.md §8) --------

_watcher_thread = None
_watcher_stop = None
_digest_thread = None
_digest_stop = None

# The daily-digest tick (DOC-3 §5): the digest rides its OWN clock — a slow
# digest (a network fetch + POST) must never delay the poll loop, and a
# digest is not a heartbeat (an empty day posts nothing). The day-marker
# file is the once-per-UTC-day gate; the tick only bounds the latency.
_DIGEST_INTERVAL_S = 600


def _receipts_row(cfg: dict) -> str:
    """The receipts row key (DOC-3 §5, LIA-997): the standing channel row
    the deployment sets (config ``receipts_row`` field, else the
    LIAISELY_RECEIPTS_ROW env). Empty = the carrier is INERT — the watchers
    stay quiet and the row stays untouched (zero behavior change)."""
    v = cfg.get("receipts_row")
    if v is None:
        v = os.environ.get("LIAISELY_RECEIPTS_ROW")
    return str(v).strip() if isinstance(v, str) else ""


def _receipts_state_dir(url: str, agent: str = "") -> str:
    """The buffer + day-marker home: a per-(board, agent) dir under the
    user's share dir. Keyed by the PAIR (PR #20 review): the state dir
    keys on ``sha1(url + "\\n" + agent)`` — the separator keeps the hash
    injective, and the agent in the key means two profiles on one host
    (different agents, same board) cannot share a buffer or a day
    marker. The TS adapters key on url alone; hermes carries the pair —
    the carrier is per-adapter in shape, and the reference deployment
    runs multiple watcher processes per host (see _start_watcher)."""
    import hashlib
    home = os.environ.get("LIAISELY_STATE_DIR") or os.path.join(
        os.path.expanduser("~"), ".local", "share", "liaisely-hermes")
    return os.path.join(home, hashlib.sha1(f"{url or ''}\n{agent}".encode()).hexdigest())


def _start_watcher(client: BoardClient, wake_filter: str = "off",
                   receipts_row: str = "", digest_interval_s: int = _DIGEST_INTERVAL_S,
                   state_dir: str = "") -> threading.Thread:
    """Start the watcher thread (idempotent while one is alive).

    The provider holds the long-poll for the life of the host process:
    on each batch, the wakes the board composed for THIS agent are
    handed to the host's session primitive (watcher.set_wake_deliverer;
    a bare import degrades to a logged receipt). The two-line contract:
    no board logic, no state beyond the cursor. ``wake_filter`` (LIA-978)
    is the opt-in session-boundary policy: "mention" delivers only wakes
    triggered by a mention on a real comment; the rest are logged and
    counted, never lost. ``receipts_row`` (DOC-3 §5, LIA-997) activates
    the receipt carrier: the watcher then emits a start receipt at start,
    a decision receipt at every decision point, and the daily digest
    posts from the local buffer — INERT (zero behavior change) when the
    row or the board key is unset. The 25-tool face is
    untouched — the watcher is a thread, not a tool."""
    global _watcher_thread, _watcher_stop, _digest_thread, _digest_stop
    if _watcher_thread is not None and _watcher_thread.is_alive():
        return _watcher_thread
    try:
        from . import watcher  # package load (hermes loader): sibling module
    except ImportError:
        import watcher  # top-level load (tests): plugin dir on sys.path
    stop = threading.Event()
    # The receipt carrier (DOC-3, LIA-997): inert unless a receipts row AND
    # a board key are set (the hot-reload law — an unknown row key never
    # posts to a guessed row). Every sink method is best-effort by
    # construction: a receipt fault never costs a wake.
    receipts = None
    if receipts_row and client.board:
        try:
            from . import receipts as receipts_mod
        except ImportError:
            import receipts as receipts_mod
        sdir = state_dir or _receipts_state_dir(client.url, client.agent)
        receipts = receipts_mod.ReceiptSink(
            client=client, board=client.board, row=receipts_row,
            agent=client.agent,
            build=receipts_mod.resolve_build_id("hermes-watcher"),
            instance=receipts_mod.new_instance(),
            wake_filter=wake_filter,
            state_dir=sdir)
    w = watcher.WakeWatcher(client, agent=client.agent, stop=stop.is_set,
                            wake_filter=wake_filter, receipts=receipts)
    t = threading.Thread(target=w.run, name="liaisely-watcher", daemon=True)
    t.start()
    _watcher_thread, _watcher_stop = t, stop
    # The daily digest (DOC-3 §5): the gate is the ATOMIC day claim in
    # receipts.py (O_EXCL per-day file), NOT a premise about process
    # count — the reference host runs TWO watcher processes for this
    # agent (gateway-default + the dashboard service, confirmed
    # 2026-12-14; both logs carry "liaisely watcher: ON"), sharing one
    # config and one state dir. What that costs and what covers it:
    #   - duplicate start receipts per restart: inherent to two starts
    #     (§4 mints one per watcher start — each process DID start);
    #     the digest folds the LATEST start build, so the count is honest.
    #   - the day-marker read-check-post race: CLOSED by the O_EXCL claim
    #     (receipts.py _claim_day) — one process posts, the other skips.
    #   - the buffer truncation race: CLOSED by the subtractive clear —
    #     a decision appended during the fold+post window survives.
    #   - double-counted verdicts if both pollers see the same wake: a
    #     WATCHER-level fan-out question (hermes carries no fan-out lock —
    #     the contract's lock law; recorded divergence, not a receipts
    #     concern). The receipts module counts what this process decided.
    # The tick rides its own clock (a slow digest never delays the poll).
    if receipts is not None:
        dstop = threading.Event()

        def _digest_tick():
            while not dstop.wait(max(1, digest_interval_s)):
                if stop.is_set():
                    return
                try:
                    receipts.maybe_digest(True)
                except Exception as exc:  # best-effort: the next tick retries
                    logger.warning("liaisely: digest tick failed (%s)", exc)

        dt = threading.Thread(target=_digest_tick, name="liaisely-receipts-digest",
                              daemon=True)
        dt.start()
        _digest_thread, _digest_stop = dt, dstop
    return t


def shutdown() -> None:
    """Stop the watcher thread (gateway teardown; the tests)."""
    global _watcher_thread, _watcher_stop, _digest_thread, _digest_stop
    t, stop, _watcher_thread, _watcher_stop = _watcher_thread, _watcher_stop, None, None
    dt, dstop, _digest_thread, _digest_stop = _digest_thread, _digest_stop, None, None
    if dstop is not None:
        dstop.set()
    if dt is not None:
        dt.join(timeout=2)
    if stop is not None:
        stop.set()
    if t is not None:
        t.join(timeout=5)


def register(ctx=None, config: dict | None = None) -> None:
    """Hermes plugin entry: register the 25 board tools.

    ``ctx`` is accepted for plugin-system compatibility; the documented
    contract is tools.registry.register(name, toolset, schema, handler,
    check_fn, requires_env). ``config`` overrides the hermes config lookup
    (tests, or a caller that already holds the profile config)."""
    from tools.registry import registry  # the ToolRegistry instance

    # ctx.register_tool() lets the plugin manager track tool names for toolset
    # projection (get_plugin_toolsets); fall back to the raw registry when the
    # plugin is instantiated without a manager context (tests, direct import).
    register_tool = getattr(ctx, "register_tool", None) or registry.register

    cfg = config if config is not None else _load_plugin_config()
    client = BoardClient.from_config(cfg)
    # The token was read at register time; a server-side rotation
    # leaves the process holding a stale copy. Wire the same source back in
    # so a 401 can re-read it (config field, env fallback) and retry once
    # without a gateway restart.
    client.token_reload = lambda: _config_token(
        config if config is not None else _load_plugin_config())
    tools = build_tools(client)
    for name, schema, handler in tools:
        register_tool(
            name,
            TOOLSET,
            schema,
            handler,
            check_fn=client.check_fn,
            requires_env=client.requires_env(),
        )
    logger.info("liaisely plugin: registered %d tools (toolset '%s', url %s)",
                len(tools), TOOLSET, client.url or "<unconfigured>")
    if client.configured():
        if _watch_enabled(cfg):
            _start_watcher(client, wake_filter=_wake_filter_mode(cfg),
                           receipts_row=_receipts_row(cfg))
            logger.info("liaisely watcher: ON — holding the board long-poll; wakes for this agent are injected into sessions")
        else:
            logger.info("liaisely watcher: off (opt-in) — set watch:true under plugins.liaisely (or LIAISELY_WATCH=1) to receive push wakes; running context-only")
