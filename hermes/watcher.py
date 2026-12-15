"""The hermes watcher: the wake contract in the resident provider host.

The two-line contract (docs/dispatcher-engagement.md §8):

1. **Hold the channel** — the unfiltered long-poll
   (``GET /api/v1/events?since=<cursor>``) for the life of the process.
   On any failure the watcher logs and reconnects with backoff: a board
   outage is invisible to the board, and nothing is lost (the durable
   log replays from the cursor).
2. **Deliver the payload** — on each batch, every wake the board composed
   for THIS agent (``wakes[<seq>].target == agent``) is handed to the
   host's session primitive (the deliverer).

No board logic: no decision, no routing, no state beyond the cursor and
this log. The cursor advances when a batch is RECEIVED — before delivery —
so a reconnect can never re-inject a wake (no duplicate) and an outage
can never lose one (no loss: everything published after the cursor is
replayed). A delivery failure is host-side: it is logged, never retried
(the board's ack counts receipt, never action — §10).

The wake filter (LIA-978, opt-in): with ``wake_filter="mention"``, only
wakes whose trigger is a mention on a REAL comment (``reason.kind ==
"mentioned"`` AND ``reason.data.comment_id`` positive) are delivered —
carrier mentions (``comment_id: 0`` — the review-assignment rung) and
every other decision-law rung (claim/move, review moves, terminal facts,
PR verdicts, fallback) are suppressed at the session boundary: logged,
counted (``WakeWatcher.suppressed``), never lost (the cursor has already
advanced — the pull-side tools still carry them) and never throttled
(this watcher has no episode state — a later mention wakes unimpeded).
``"off"`` (default) delivers every wake addressed to the agent. The
filter is a session-boundary policy, not board logic: the two-line
contract above is untouched, and the ambiguity direction is fail-OPEN —
the config layer (provider) resolves an unrecognized value to ``"off"``
with a warning, so a filter never silently swallows wakes.

The deliverer is a seam: ``set_wake_deliverer(fn)`` wires the host's
session primitive (the gateway wires its own). A bare import degrades to
a logged receipt — degrade, never silence.

The receipt contract (DOC-3 settled v1, LIA-990/LIA-997): an optional
``receipts`` sink (``receipts.ReceiptSink``) receives one compact receipt
per decision — ``delivered`` / ``suppressed-filter`` / ``failed`` (hermes
has no episode state, so the skip classes do not exist here — the
divergence registry, contract §9 D2) — plus the start receipt at watcher
start. The sink is INERT when unset (zero behavior change): the carrier
row + board key are the deployment's to set, and a receipt fault must
never cost a wake (every emission is best-effort by construction).
"""

from __future__ import annotations

import json
import logging
import time

logger = logging.getLogger(__name__)

# The deliverer seam: the host's session primitive (pack dict -> None).
_deliverer = None


def set_wake_deliverer(fn) -> None:
    """Wire the host's session primitive (the wake's injection point)."""
    global _deliverer
    _deliverer = fn


def _default_deliverer(pack: dict) -> None:
    # No primitive wired: the wake is received, logged, and never
    # silently dropped (the board's ack already counted receipt — §10).
    logger.info(
        "wake received (no session primitive wired): task=%s reason=%s",
        (pack.get("task") or {}).get("key"),
        (pack.get("reason") or {}).get("kind"))


def _deliver_now(pack: dict) -> None:
    """The watcher's default deliver: resolve the seam at call time, so a
    primitive wired after the watcher started is honored."""
    (_deliverer if _deliverer is not None else _default_deliverer)(pack)


def wake_passes_filter(pack: dict, mode: str) -> bool:
    """The wake filter's verdict on one wake pack (LIA-978, opt-in).

    ``"mention"``: a wake is delivered ONLY when its trigger is a mention
    on a REAL comment — ``reason.kind == "mentioned"`` AND
    ``reason.data.comment_id`` is a positive number (a float FAILS OPEN —
    delivered, mirrored across adapters; a non-numeric id fails). The engine
    carries TWO mention shapes: comment mentions (``{at, comment_id:
    <non-zero>}``, the comment path) and CARRIER mentions (``{at,
    comment_id: 0}`` — no comment exists; written for review assignment and
    reviewer re-pick). Carrier mentions FAIL: they are the decision law's
    review rung, which the owner's ask suppresses — a bare kind check would
    let them through and wake the reviewer on review assignment anyway.
    Comment mentions survive (cross-review requests, stale-escalation
    re-pings, moot exits). Every other rung (claim/move, review moves,
    terminal facts, PR verdicts, fallback) fails.

    ``"off"`` (the default): every wake passes (the historical behavior).
    Ambiguity is fail-OPEN at the config layer (provider resolves an
    unrecognized value to "off" with a warning): a filter must never
    silently swallow wakes. Pure and module-level so the tests pin the
    two-shape distinction without a board."""
    if mode != "mention":
        return True
    reason = pack.get("reason") or {}
    if reason.get("kind") != "mentioned":
        return False
    cid = (reason.get("data") or {}).get("comment_id")
    # Fail-open for a numeric id the predicate does not understand: a float
    # comment_id (malformed, but numeric and positive) is DELIVERED, not
    # suppressed — mirrored across adapters (pi: typeof number && > 0;
    # opencode-plugin: the same). A non-numeric id ("7") fails.
    return isinstance(cid, (int, float)) and not isinstance(cid, bool) and cid > 0


class WakeWatcher:
    """Holds the long-poll and delivers the wakes addressed to its agent."""

    def __init__(self, client, agent: str, deliver=None,
                 poll_timeout_s: int = 30, backoff_s=(0.5, 1, 2, 5, 10),
                 stop=None, wake_filter: str = "off", receipts=None):
        self.client = client
        self.agent = agent
        self.deliver = deliver if deliver is not None else _deliver_now
        self.poll_timeout_s = poll_timeout_s
        self.backoff_s = tuple(backoff_s)
        self.stop = stop
        self.cursor = 0
        # The receipt sink (DOC-3, LIA-997): None = inert (zero behavior
        # change — the carrier row + board key are the deployment's to
        # set). Every emission is best-effort: the sink swallows its own
        # faults, and the decision path never inspects a receipt outcome.
        self.receipts = receipts
        # The wake filter (LIA-978, opt-in): "mention" delivers only wakes
        # triggered by a mention on a real comment; the rest are suppressed
        # (logged + counted, never lost — the pull-side backstop carries
        # them). Any value other than exactly "mention" is "off" (the
        # config layer warns on an unrecognized value; this normalization
        # is the second, defensive gate). The suppression counter is the
        # accounting surface (hermes has no session hook to render a count
        # into — the logger + the pull tools are the visibility surface).
        self.wake_filter = wake_filter if wake_filter == "mention" else "off"
        self.suppressed = 0

    def _stopped(self) -> bool:
        return bool(self.stop and self.stop())

    def _episode(self, pack: dict) -> str:
        """The episode key (§2): ``<target>|<row-key>`` — the same shape
        the TS adapters stamp."""
        return "{}|{}".format(self.agent, (pack.get("task") or {}).get("key", ""))

    def _emit(self, pack: dict, seq, verdict: str, completed: bool,
              session, reason: str) -> None:
        """One decision receipt (§1 field order lives in the sink). The
        session field is as far as the deliverer seam carries it (a wired
        primitive may return a session id; the default returns None)."""
        if self.receipts is None:
            return
        try:
            self.receipts.emit_decision(
                episode=self._episode(pack), seq=seq, verdict=verdict,
                completed=completed, session=session, reason=reason)
        except Exception as exc:  # best-effort: a receipt fault never costs a wake
            logger.warning("watcher: receipt emission failed (%s): %s", verdict, exc)

    def _backoff_step(self, i: int) -> float:
        return self.backoff_s[min(i, len(self.backoff_s) - 1)]

    def _sleep(self, s: float) -> None:
        # Short slices so stop() is honored promptly.
        end = time.time() + s
        while not self._stopped() and time.time() < end:
            time.sleep(0.05)

    def _prime(self) -> None:
        # A snapshot to the board's current last seq: wakes from history
        # are stale and are never re-injected at (re)start.
        out = self.client.call("GET", "/api/v1/events?since=0&timeout=0")
        page = json.loads(out)
        if page.get("error"):
            raise RuntimeError("watcher prime failed: " + str(page["error"]))
        self.cursor = int(page.get("last_seq", 0))

    def _poll(self) -> dict:
        q = "since=%d&timeout=%d" % (self.cursor, self.poll_timeout_s)
        out = self.client.call(
            "GET", "/api/v1/events?" + q,
            timeout=self.poll_timeout_s + 10)
        return json.loads(out)

    def run(self) -> None:
        # The start receipt (§4): one per agent per watcher start, posted
        # IMMEDIATELY (never digest-batched — the kit reads it between
        # digests). Inert when no sink is wired.
        if self.receipts is not None:
            try:
                self.receipts.emit_start()
            except Exception as exc:  # best-effort: the wake chain stands alone
                logger.warning("watcher: start receipt failed: %s", exc)
        backoff_i = 0
        while not self._stopped():
            try:
                self._prime()
            except Exception as exc:
                logger.warning("watcher: board unreachable at start (%s); backoff", exc)
                self._sleep(self._backoff_step(backoff_i))
                backoff_i += 1
                continue
            backoff_i = 0
            while not self._stopped():
                try:
                    page = self._poll()
                except Exception as exc:
                    logger.warning("watcher: long-poll failed (%s); backoff", exc)
                    self._sleep(self._backoff_step(backoff_i))
                    backoff_i += 1
                    continue
                if page.get("error"):
                    logger.warning("watcher: board error %s; backoff", page["error"])
                    self._sleep(self._backoff_step(backoff_i))
                    backoff_i += 1
                    continue
                backoff_i = 0
                # The cursor advances on receipt, before delivery: no
                # duplicate on reconnect, no loss across an outage.
                last = int(page.get("last_seq", 0))
                if last > self.cursor:
                    self.cursor = last
                wakes = page.get("wakes") or {}
                for ev in page.get("items", []):
                    pack = wakes.get(str(ev.get("seq")))
                    if pack is None or pack.get("target") != self.agent:
                        continue  # not addressed to this agent: not our wake
                    if not wake_passes_filter(pack, self.wake_filter):
                        # The wake filter (LIA-978, opt-in): suppressed at
                        # the session boundary — NOT lost. The cursor has
                        # already advanced (a suppression is a processed
                        # event; the pull-side backstop — the event_wait /
                        # attention tools — still carries it), the logger
                        # records it (hermes has no session hook to render
                        # a count into; the logger IS its observability
                        # surface), and nothing is stamped or throttled
                        # (this watcher has no episode state — a later
                        # mention for the same row wakes unimpeded).
                        self.suppressed += 1
                        logger.info(
                            "wake filtered (wake_filter=mention; #%d "
                            "suppressed since start): task=%s reason=%s",
                            self.suppressed,
                            (pack.get("task") or {}).get("key"),
                            (pack.get("reason") or {}).get("kind"))
                        self._emit(
                            pack, ev.get("seq"), "suppressed-filter", False, None,
                            'wake filter "{}" suppressed the event (kind: {})'.format(
                                self.wake_filter,
                                (pack.get("reason") or {}).get("kind", "?")))
                        continue
                    try:
                        session = self.deliver(pack)
                        if not isinstance(session, str):
                            session = None  # the seam carries no session id
                        self._emit(pack, ev.get("seq"), "delivered", True, session,
                                   "delivery resolved (session started)")
                    except Exception as exc:
                        logger.exception(
                            "watcher: delivery failed (seq %s); the board's ack "
                            "already counted receipt, so no re-injection",
                            ev.get("seq"))
                        # One attempt, no retry storm: the failed verdict
                        # lands on the TARGET row's own thread (§6) so the
                        # target can retry without a human; the digest
                        # counts it too (§5).
                        self._emit(pack, ev.get("seq"), "failed", False, None,
                                   "delivery failed: {}".format(exc)[:400])
                        if self.receipts is not None:
                            try:
                                self.receipts.landing_spot(
                                    (pack.get("task") or {}).get("key", ""),
                                    self._episode(pack), ev.get("seq"), exc)
                            except Exception as land_exc:  # best-effort
                                logger.warning(
                                    "watcher: failed landing spot post failed: %s",
                                    land_exc)
