"""receipts.py — the wake-chain receipt contract (DOC-3 settled v1, LIA-990).

The hermes half's SINK side: a faithful Python port of the shape settled in
``opencode-plugin/receipts.ts`` (PR #18) and ``pi/receipts.ts`` (LIA-994).
The watcher (``hermes/watcher.py``) EMITS receipt records at every decision
point; this module is the carrier mechanics:

  1. the local buffer — every decision receipt appends as one compact JSON
     line to ``<stateDir>/receipts.jsonl``. The buffer is the watcher-side
     truth; the board digest is a compiled VIEW of it (the row keeps the
     attestations and the digests — append-only, both).
  2. the daily digest — ONE comment per agent per UTC day on the receipts
     row, headed by the one-line attention summary an operator would
     actually read (DOC-3 §5, as amended at sign-off): the verdict group
     slash-joined, ``/ P suppressed`` only when P is non-zero, then the
     surfacing-unknowns and build-skew counters. Then the receipts in seq
     order, one compact JSON line each. The overflow law: a digest too
     large for one comment body lists the most recent receipts that fit
     and reports the remainder — the overflow rides the NEXT digest.
  3. the start receipt (§4) — one per agent per watcher start, posted
     IMMEDIATELY as its own comment (never digest-batched; the kit reads
     it between digests): the "which build was live at event time"
     one-read.
  4. the surfacing attestation (§3) — the THIRD hop: the watcher verdict
     records the WATCHER decision; whether the thought-unit reached the
     session is a separate fact the session attests (a ``kind:"surfacing"``
     receipt line posted on the row). The digest folds the LATEST value per
     (episode, seq) read back from the row's own comments — "skipped but
     surfaced" (fine) and "skipped and never surfaced" (needs attention)
     read differently as a result.
  5. the failed landing spot (§6) — a ``failed`` verdict lands a comment on
     the TARGET row's own thread (the seq, the error class, one line) so
     the target can retry without a human.

Build identity (§4): ``hermes-watcher@<version>+<vcs>`` — the version from
the nearest ``pyproject.toml`` walking up, the VCS stamp the HEAD sha of the
containing repository (loose ref or packed-refs, worktree pointer
honored), ``+dev`` when it carries none (the Go binary's own law). Stable
per build; anything unreadable degrades to ``+dev`` — the identity is an
attestation, not a build dependency.

Fail-safe direction throughout: every sink method is best-effort — a fault
is logged and swallowed, the buffer write costs at most a digest line (the
watcher's logger still holds the decision), and a receipt must NEVER cost a
wake. The carrier is INERT unless a receipts row AND a board key are set
(the provider wires the sink only then; ``receipts=None`` in the watcher is
zero behavior change).

Stdlib only — the zero-dependency law of the hermes plugin.
"""

from __future__ import annotations

import json
import logging
import os
import re
import time
import uuid
from pathlib import Path

logger = logging.getLogger(__name__)

BUFFER_FILE = "receipts.jsonl"
MARKER_FILE = "receipts-digest.json"
DIGEST_BODY_CAP = 60_000      # the board's comment body maxLength is 65536
COMMENT_PAGES_MAX = 5         # the fold read is bounded: 5 x 200 comments
_COMMENT_PAGE_SIZE = 200
_OVERFLOW_RESERVE = 220       # room for the header + overflow note at the cap

SURFACING_VALUES = ("confirmed", "recovered-by-pull", "not-reached")


# --- pure helpers (unit-tested) -------------------------------------------------


def utc_day(ms: float) -> str:
    """The UTC day key of an epoch-ms timestamp (the digest's day marker —
    §5: one digest per agent per UTC day)."""
    return time.strftime("%Y-%m-%d", time.gmtime(ms / 1000.0))


def attention_summary(counts: dict) -> str:
    """The attention summary line (§5, as amended at sign-off): the verdict
    group, then the surfacing and build-skew counts. The ``/ P suppressed``
    segment appears ONLY when P is non-zero: suppressed-filter is a real
    verdict class and its count is operationally useful — a suppression
    spike is signal — but a permanent zero segment is noise."""
    verdicts = [
        f"{counts['delivered']} delivered",
        f"{counts['skipped']} skipped",
        f"{counts['failed']} failed",
    ]
    if counts.get("suppressed", 0) > 0:
        verdicts.append(f"{counts['suppressed']} suppressed")
    return (
        f"{' / '.join(verdicts)} · surfacing-unknowns: {counts['surfacing_unknowns']}"
        f" · build-skew episodes: {counts['build_skew']}"
    )


def verdict_counts(receipts: list) -> dict:
    """The verdict-group counts for a set of decision receipts (§5).

    The CLOSED vocabulary (§2) is counted by EXPLICIT membership: an
    unknown verdict string is NOT folded into ``skipped`` (PR #20 review)
    — it lands in ``unknown``, which the summary line deliberately does
    not show (the settled §5 shape has no slot for it; an unknown verdict
    is a contract violation, and it is loudest where it belongs — in the
    receipt lines themselves, listed verbatim in the digest body)."""
    out = {"delivered": 0, "skipped": 0, "failed": 0, "suppressed": 0, "unknown": 0}
    for r in receipts:
        v = r.get("verdict")
        if v == "delivered":
            out["delivered"] += 1
        elif v == "failed":
            out["failed"] += 1
        elif v == "suppressed-filter":
            out["suppressed"] += 1
        elif v in ("skipped-stamped", "skipped-same-turn"):
            out["skipped"] += 1
        else:
            out["unknown"] += 1
    return out


def parse_receipt_lines(body: str) -> list:
    """Parse the receipt objects out of a comment body (fences and prose
    skip — a receipt quoted in prose must not fold)."""
    out = []
    fenced = False
    for line in (body or "").split("\n"):
        t = line.strip()
        if t.startswith("```"):
            fenced = not fenced
            continue
        if fenced or not t.startswith("{"):
            continue
        try:
            o = json.loads(t)
        except (ValueError, TypeError):
            continue  # not a receipt line — prose, a fence, or a torn write
        if isinstance(o, dict) and o.get("receipt") == 1:
            out.append(o)
    return out


def render_digest(agent: str, day: str, receipts: list, surfacing: dict,
                  latest_start_build) -> dict:
    """Render the daily digest body (§5): header, the attention summary,
    then the agent's receipts in seq order, one compact JSON line each —
    the surfacing attestations folded in (the LATEST value per
    (episode, seq) from the row's comments, §3).

    The overflow law, measured: reserve the overflow note's room, then
    list receipts until the next line would breach the cap; the overflow
    rides the NEXT digest (the buffer is not lost — the row is the
    queryable surface, the digest the reading surface).

    ``listed_receipts`` are the receipt objects behind ``listed`` — the
    digest clear subtracts exactly these keys and nothing else (PR #20
    review: the truncation race)."""
    sorted_recs = sorted(receipts, key=lambda r: r.get("seq", 0))
    reconciled = []
    for r in sorted_recs:
        att = surfacing.get(f"{r.get('episode')}|{r.get('seq')}")
        if att:
            r = dict(r)
            r["surfacing"] = att["surfacing"]
        reconciled.append(r)
    counts = verdict_counts(reconciled)
    surfacing_unknowns = sum(
        1 for r in reconciled if not r.get("surfacing") or r.get("surfacing") == "unknown")
    build_skew = (
        sum(1 for r in reconciled if r.get("build") != latest_start_build)
        if latest_start_build else 0
    )
    summary = attention_summary({
        **counts, "surfacing_unknowns": surfacing_unknowns, "build_skew": build_skew})
    header = f"**Receipt digest — {agent} · {day}** (receipt schema 1, DOC-3 settled v1)"
    base = f"{header}\n\n{summary}\n"
    listed = 0
    used = len(base)
    first_overflow = -1
    for i, r in enumerate(reconciled):
        line = json.dumps(r, separators=(",", ":"))
        if used + len(line) + 1 > DIGEST_BODY_CAP - _OVERFLOW_RESERVE:
            first_overflow = i
            break
        used += len(line) + 1
        listed += 1
    overflow = reconciled[first_overflow:] if first_overflow != -1 else []
    body = base
    if listed:
        body += "\n" + "\n".join(
            json.dumps(r, separators=(",", ":")) for r in reconciled[:listed]) + "\n"
    if overflow:
        body += (
            f"\n… {len(overflow)} more receipt(s) buffered — they ride the next"
            " digest (the overflow law, DOC-3 §5).\n"
        )
    return {"body": body, "listed": listed, "listed_receipts": reconciled[:listed],
            "overflow": overflow}


# --- the build identity resolver (§4) --------------------------------------------


def _vcs_stamp(root: Path) -> str:
    """The HEAD sha (12 chars) of the repo at ``root``, or "" when
    unreadable. A worktree (or submodule) pointer (``gitdir: <path>``) is
    honored — a linked worktree's own gitdir carries its HEAD, while the
    refs (loose and packed) resolve through its ``commondir``; a detached
    HEAD carries the sha itself; loose refs first, then packed-refs."""
    git_path = root / ".git"
    try:
        if git_path.is_file():
            m = re.search(r"^gitdir:\s*(.+)$", git_path.read_text(), re.MULTILINE)
            if not m:
                return ""
            p = m.group(1).strip()
            gitdir = Path(p) if os.path.isabs(p) else root / p
        else:
            gitdir = git_path
        head = (gitdir / "HEAD").read_text().strip()
    except OSError:
        return ""
    ref = re.match(r"^ref:\s*(.+)$", head)
    if not ref:
        return head[:12] if head else ""  # detached: HEAD carries the sha
    ref_name = ref.group(1).strip()
    # A linked worktree's gitdir holds the per-worktree HEAD, but the refs
    # live in the common dir (LIA-1087): commondir is one line, relative to
    # gitdir. No commondir (full checkout, submodule) — refs are in gitdir.
    refdir = gitdir
    try:
        cd = (gitdir / "commondir").read_text().strip()
        if cd:
            cp = Path(cd)
            refdir = cp if cp.is_absolute() else (gitdir / cp).resolve()
    except OSError:
        pass
    try:
        return (refdir / ref_name).read_text().strip()[:12]
    except OSError:
        pass  # loose ref gone (packed or pruned) — packed-refs
    try:
        for line in (refdir / "packed-refs").read_text().split("\n"):
            parts = line.strip().split()
            if len(parts) == 2 and parts[1] == ref_name:
                return parts[0][:12]
    except OSError:
        pass  # no packed-refs — no stamp
    return ""


def resolve_build_id(adapter: str, base_dir=None) -> str:
    """``<adapter>@<version>[+<vcs>]``, ``+dev`` when the build carries no
    VCS stamp (the Go binary's own law). The version is the nearest
    ``pyproject.toml`` walking up from ``base_dir`` (default: this module's
    directory — the plugin's own); the VCS stamp is the HEAD sha of the
    repository that contains the nearest ``.git``. Best-effort by design:
    anything unreadable degrades to ``+dev`` — the identity is an
    attestation, not a build dependency."""
    cur = Path(base_dir) if base_dir else Path(__file__).resolve().parent
    version = ""
    repo_root = None
    for _ in range(8):
        if not version:
            try:
                m = re.search(r'^version\s*=\s*"([^"]+)"',
                              (cur / "pyproject.toml").read_text(), re.MULTILINE)
                if m:
                    version = m.group(1)
            except OSError:
                pass  # no pyproject here — keep walking
        if repo_root is None:
            if (cur / ".git").exists():
                repo_root = cur
        if version and repo_root is not None:
            break
        parent = cur.parent
        if parent == cur:
            break
        cur = parent
    vcs = _vcs_stamp(repo_root) if repo_root else ""
    return f"{adapter}@{version or '0.0.0'}{('+' + vcs) if vcs else '+dev'}"


def new_instance() -> str:
    """The watcher instance id (the start receipt's identity, §4): pid +
    random tail, the same shape the TS adapters mint."""
    return f"{os.getpid()}:{uuid.uuid4().hex[:8]}"


# --- the buffer + the day marker ---------------------------------------------------


def read_receipt_buffer(state_dir) -> list:
    """The buffered decision receipts (the file's own words; torn lines
    skip — a crash mid-append costs the line, never the buffer). Missing
    file → [] (a fresh dir)."""
    try:
        text = (Path(state_dir) / BUFFER_FILE).read_text()
    except OSError:
        return []
    out = []
    for line in text.split("\n"):
        t = line.strip()
        if not t:
            continue
        try:
            o = json.loads(t)
        except (ValueError, TypeError):
            continue  # a torn line costs the line, never the buffer
        if isinstance(o, dict) and o.get("receipt") == 1 and isinstance(o.get("episode"), str) \
                and isinstance(o.get("seq"), int):
            out.append(o)
    return out


def read_receipts_marker(state_dir) -> str | None:
    """The digest's day marker (the §5 once-per-UTC-day gate), or None."""
    try:
        o = json.loads((Path(state_dir) / MARKER_FILE).read_text())
    except (OSError, ValueError, TypeError):
        return None
    return o.get("day") if isinstance(o, dict) and isinstance(o.get("day"), str) else None


# --- the sink (the carrier mechanics; posting is best-effort) -----------------------


class ReceiptSink:
    """The receipt carrier. Every method is best-effort: a fault is logged
    and swallowed — the watcher's outage discipline applies to the carrier
    exactly as it does to the feed (a receipt must never cost a wake).

    ``client`` is the hermes ``BoardClient`` (the transport law, DOC-3 §7:
    credentials are constructed IN-PROCESS — the client holds the token;
    nothing here touches the shell or the environment for auth)."""

    def __init__(self, client, board: str, row: str, agent: str, build: str,
                 instance: str, wake_filter: str, state_dir,
                 now=None, debug=None):
        self.client = client
        self.board = board
        self.row = row
        self.agent = agent
        self.build = build
        self.instance = instance
        self.wake_filter = wake_filter
        self.state_dir = Path(state_dir)
        self._now = now or (lambda: time.time() * 1000.0)
        self._debug = debug or logger.debug

    # -- the decision receipts (§1/§2) ------------------------------------------

    def emit_decision(self, episode: str, seq, verdict: str, completed: bool,
                      session, reason: str, age_ms=None) -> None:
        """One decision receipt in the CONTRACT'S FIELD ORDER (§1):
        receipt, episode, seq, verdict, completed, [ageMs], session, build,
        at, reason. ``ageMs`` rides the skipped-stamped verdict only (the
        hermes adapter has no episode state — contract §9 D2 — so it never
        fires here; the parameter keeps the shape honest for the port)."""
        r = {"receipt": 1, "episode": episode, "seq": seq, "verdict": verdict,
             "completed": completed}
        if age_ms is not None:
            r["ageMs"] = age_ms
        r["session"] = session
        r["build"] = self.build
        r["at"] = _iso(self._now())
        r["reason"] = reason
        self.emit(r)

    def emit(self, receipt: dict) -> None:
        """Buffer a decision receipt for the daily digest (§5). Appended
        synchronously (the decision point is the receipt's moment; a
        restart mid-day must not lose it — the buffer is the staging
        area, the row is the carrier)."""
        try:
            self.state_dir.mkdir(parents=True, exist_ok=True)
            with open(self.state_dir / BUFFER_FILE, "a") as f:
                f.write(json.dumps(receipt, separators=(",", ":")) + "\n")
            self._debug({"receipt": "buffered", "episode": receipt.get("episode"),
                         "seq": receipt.get("seq"), "verdict": receipt.get("verdict")})
        except OSError as err:
            self._debug({"receipt": "buffer-failed", "error": str(err)})

    # -- the start receipt (§4) ---------------------------------------------------

    def emit_start(self) -> None:
        """One per agent per watcher start, posted IMMEDIATELY as its own
        comment — never digest-batched (the kit reads it between digests:
        the "live at event time" property). Every restart mints a fresh
        start receipt."""
        r = {
            "receipt": 1,
            "kind": "start",
            "agent": self.agent,
            "instance": self.instance,
            "pid": os.getpid(),
            "wakeFilter": self.wake_filter,
            "build": self.build,
            "board": self.board,
            "at": _iso(self._now()),
        }
        ok = self._post_comment(self.row, json.dumps(r, separators=(",", ":")))
        self._debug({"receipt": "start-posted" if ok else "start-post-failed",
                     "build": r["build"], "instance": r["instance"]})

    # -- the failed landing spot (§6) -----------------------------------------------

    def landing_spot(self, row_key: str, episode: str, seq: int, err) -> None:
        """A comment on the TARGET ROW's own thread — the seq, the error
        class, one line — so the target can retry without a human. The
        digest counts the failure too (§5); this is the retry path made
        visible where the retry happens."""
        if not row_key:
            return  # no row named — nowhere to land (the digest still counts it)
        name = type(err).__name__
        line = (
            f"[liaisely receipt] failed delivery — episode {episode}, event seq {seq}, "
            f"error class {name}: {str(err)[:300]} — "
            f"the target may retry without a human (the receipt rides the daily digest, DOC-3 §6)."
        )
        ok = self._post_comment(row_key, line)
        self._debug({"receipt": "landed" if ok else "landing-failed", "row": row_key, "seq": seq})

    # -- the daily digest (§5) -------------------------------------------------------

    def maybe_digest(self, is_leader: bool) -> bool:
        """ONE comment per agent per UTC day — the caller gates on
        leadership, and the day CLAIM is the process-safe second gate: an
        O_EXCL per-day marker file (PR #20 review — the reference host
        runs TWO watcher processes for one agent, sharing one state dir,
        so the marker cannot be a read-check-post; the claim makes the
        once-per-day law hold across processes and restarts). Buffered
        receipts in seq order, the attention summary at the head.

        The fold: the row's own comments carry the surfacing attestations
        (§3) and the start-receipt sequence (§4) — both are read back and
        folded (the LATEST value per (episode, seq); the latest start
        build for the build-skew count). A fold fault is degraded, not
        fatal: the digest posts with what the buffer holds.

        Returns True when a digest posted (the tests drive this directly;
        the provider's timer thread calls it on its own clock — a slow
        digest never delays the poll loop, and a digest is not a
        heartbeat: an empty day posts nothing)."""
        if not is_leader:
            return False
        day = utc_day(self._now())
        if read_receipts_marker(self.state_dir) == day:
            return False  # already digested today (the day-marker law)
        buffered = [r for r in read_receipt_buffer(self.state_dir)
                    if str(r.get("episode", "")).startswith(f"{self.agent}|")]
        if not buffered:
            return False  # nothing to say — the digest is not a heartbeat
        # The fold: the row's comments (start receipts + surfacing
        # attestations). Newest-first read; a strictly newer `at` supersedes.
        latest_start_build = None
        latest_start_at = ""
        surfacing = {}
        try:
            for rec in self._fetch_row_receipts():
                if (rec.get("kind") == "start" and rec.get("agent") == self.agent
                        and isinstance(rec.get("build"), str) and rec.get("build")):
                    at = rec.get("at") if isinstance(rec.get("at"), str) else ""
                    if at > latest_start_at:
                        latest_start_build = rec["build"]
                        latest_start_at = at
                if (rec.get("kind") == "surfacing"
                        and isinstance(rec.get("episode"), str)
                        and rec["episode"].startswith(f"{self.agent}|")
                        and isinstance(rec.get("seq"), int)
                        and isinstance(rec.get("surfacing"), str)):
                    k = f"{rec['episode']}|{rec['seq']}"
                    at = rec.get("at") if isinstance(rec.get("at"), str) else ""
                    prev = surfacing.get(k)
                    if prev is None or at > prev["at"]:
                        surfacing[k] = {"surfacing": rec["surfacing"], "at": at}
        except Exception as err:  # best-effort: the digest proceeds without the fold
            self._debug({"receipt": "fold-failed", "error": str(err)})
        rendered = render_digest(self.agent, day, buffered, surfacing, latest_start_build)
        # The claim comes AFTER the fold+render (its window is the post
        # itself): a crash between claim and post burns the day's digest
        # (the receipts ride the next one) — strictly better than the
        # read-check-post shape, which double-posts on the same crash.
        if not self._claim_day(day):
            return False  # another process holds today's claim (the §5 law, process-safe)
        if not self._post_comment(self.row, rendered["body"]):
            self._release_claim(day)
            return False  # the buffer stays; the next tick retries (the claim released)
        self._write_marker(day)
        self._prune_claims(day)
        # The buffer clear — SUBTRACTIVE, never a blind truncate (PR #20
        # review): the fold+post window is seconds of wall time, and the
        # watcher thread (or a second process on the shared state dir)
        # appends decisions inside it. Re-read the buffer and drop ONLY
        # the lines the digest listed (the (episode, seq) keying — the
        # replay-safe one, §5); everything else stays: the overflow
        # (rides the next digest), the in-window arrivals (ride this
        # agent's next digest), other agents' lines (not ours to clear),
        # torn lines (cost the line, never the buffer).
        try:
            listed_keys = {(r.get("episode"), r.get("seq"))
                           for r in rendered["listed_receipts"]}
            kept = []
            for line in (self.state_dir / BUFFER_FILE).read_text().split("\n"):
                t = line.strip()
                if not t:
                    continue
                try:
                    o = json.loads(t)
                except (ValueError, TypeError):
                    continue  # torn — the reader skips it anyway
                if isinstance(o, dict) and o.get("receipt") == 1 \
                        and (o.get("episode"), o.get("seq")) in listed_keys:
                    continue  # listed in the digest — the row carries it
                kept.append(t)
            (self.state_dir / BUFFER_FILE).write_text(
                ("\n".join(kept) + "\n") if kept else "")
        except OSError as err:
            self._debug({"receipt": "buffer-clear-failed", "error": str(err)})
            # A failed clear costs at most a re-list in the next digest —
            # the (episode, seq) keying is replay-safe (§5).
        self._debug({"receipt": "digest-posted", "day": day,
                     "listed": rendered["listed"], "overflow": len(rendered["overflow"])})
        return True

    # -- internals --------------------------------------------------------------------

    def _fetch_row_receipts(self) -> list:
        """The row's comments, parsed to receipt objects (bounded pages)."""
        out = []
        cursor = ""
        for _ in range(COMMENT_PAGES_MAX):
            qs = f"limit={_COMMENT_PAGE_SIZE}" + (f"&cursor={cursor}" if cursor else "")
            page = self._call("GET", f"/api/v1/boards/{_q(self.board)}/tasks/{_q(self.row)}/comments?{qs}")
            if page is None:
                break
            items = page.get("items")
            if not isinstance(items, list):
                break
            for c in items:
                out.extend(parse_receipt_lines(c.get("body") if isinstance(c, dict) else ""))
            nxt = page.get("next_cursor")
            if not isinstance(nxt, str) or not nxt:
                break
            cursor = nxt
        return out

    def _post_comment(self, row_key: str, body: str) -> bool:
        res = self._call("POST", f"/api/v1/boards/{_q(self.board)}/tasks/{_q(row_key)}/comments",
                         body={"body": body})
        return res is not None

    def _call(self, method: str, path: str, body=None):
        """One board call, rendered best-effort: the client's canonical
        error envelope is a fault here (logged, swallowed) — the carrier
        never breaks the wake chain."""
        try:
            out = self.client.call(method, path, body=body)
            o = json.loads(out)
            if isinstance(o, dict) and o.get("error"):
                self._debug({"receipt": "board-fault", "method": method, "error": o["error"]})
                return None
            return o if isinstance(o, dict) else {}
        except Exception as err:
            self._debug({"receipt": "request-failed", "method": method, "error": str(err)})
            return None

    def _write_marker(self, day: str) -> None:
        try:
            self.state_dir.mkdir(parents=True, exist_ok=True)
            (self.state_dir / MARKER_FILE).write_text(json.dumps({"day": day}))
        except OSError as err:
            self._debug({"receipt": "marker-failed", "error": str(err)})

    # -- the atomic day claim (PR #20 review) ----------------------------------------

    def _claim_day(self, day: str) -> bool:
        """Atomically claim the UTC day (the §5 once-per-day law made
        process-safe): O_CREAT|O_EXCL on ``receipts-digest.json.<day>``.
        True when this process holds the claim; False when another
        process (or an earlier tick) already holds it. A claim FAULT
        (anything but FileExistsError) degrades to held — a wedged digest
        is worse than a possible double-post, and the marker JSON + the
        subtractive clear still protect the common path."""
        try:
            self.state_dir.mkdir(parents=True, exist_ok=True)
            fd = os.open(str(self.state_dir / f"{MARKER_FILE}.{day}"),
                         os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o644)
            os.write(fd, day.encode())
            os.close(fd)
            return True
        except FileExistsError:
            return False
        except OSError as err:
            self._debug({"receipt": "claim-failed", "error": str(err)})
            return True  # degrade: proceed without the claim (the old shape)

    def _release_claim(self, day: str) -> None:
        """Release the day's claim after a failed post — the retry
        semantics (the next tick may claim again)."""
        try:
            (self.state_dir / f"{MARKER_FILE}.{day}").unlink()
        except OSError:
            pass  # never claimed (the degrade path) — nothing to release

    def _prune_claims(self, day: str) -> None:
        """Drop other days' claim files (best-effort — one tiny file per
        claimed day otherwise lingers forever). Today's claim stays."""
        try:
            for p in self.state_dir.glob(f"{MARKER_FILE}.*"):
                if p.name != f"{MARKER_FILE}.{day}":
                    try:
                        p.unlink()
                    except OSError:
                        pass
        except OSError:
            pass


def _q(s: str) -> str:
    """Path-segment quoting (the hermes client's convention)."""
    from urllib.parse import quote
    return quote(str(s), safe="")


def _iso(ms: float) -> str:
    """Epoch-ms → ISO-8601 UTC with millisecond precision (the receipt's
    `at` field — the watcher's clock)."""
    return time.strftime("%Y-%m-%dT%H:%M:%S", time.gmtime(ms / 1000.0)) + \
        f".{int(ms % 1000):03d}Z"