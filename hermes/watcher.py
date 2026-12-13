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

The deliverer is a seam: ``set_wake_deliverer(fn)`` wires the host's
session primitive (the gateway wires its own). A bare import degrades to
a logged receipt — degrade, never silence.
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


class WakeWatcher:
    """Holds the long-poll and delivers the wakes addressed to its agent."""

    def __init__(self, client, agent: str, deliver=None,
                 poll_timeout_s: int = 30, backoff_s=(0.5, 1, 2, 5, 10),
                 stop=None):
        self.client = client
        self.agent = agent
        self.deliver = deliver if deliver is not None else _deliver_now
        self.poll_timeout_s = poll_timeout_s
        self.backoff_s = tuple(backoff_s)
        self.stop = stop
        self.cursor = 0

    def _stopped(self) -> bool:
        return bool(self.stop and self.stop())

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
                    try:
                        self.deliver(pack)
                    except Exception:
                        logger.exception(
                            "watcher: delivery failed (seq %s); the board's ack "
                            "already counted receipt, so no re-injection",
                            ev.get("seq"))
