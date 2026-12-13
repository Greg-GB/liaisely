/** due-chip logic (LIA-299): pure — unit-tested against the emitted dist/.
    The engine parses the schedule at the edge (logic.ParseDue); the client
    only formats what it already holds. No clock, no DOM: the renderers
    pass `nowMs` so the tests can pin instants. */

export interface DueView {
  /** the UTC calendar date (YYYY-MM-DD) for the chip text */
  date: string;
  /** past due while the row is still in an in-flight column */
  overdue: boolean;
}

/** Parse the schedule's wire form (ISO-8601). null = absent or
    unparseable — the chip renders nothing rather than garbage. */
export function parseDue(dueIso: string | undefined): number | null {
  if (!dueIso) return null;
  const t = Date.parse(dueIso);
  return Number.isNaN(t) ? null : t;
}

/** The UTC calendar date of an instant (the schedule is a UTC instant). */
export function dueDate(t: number): string {
  return new Date(t).toISOString().slice(0, 10);
}

/** The chip's verdict. `active` = the row sits in an in-flight column
    (an active or review role); rows in end-role columns keep their due
    date but are never marked overdue — the clock stopped when the work
    stopped. */
export function dueView(
  dueIso: string | undefined,
  active: boolean,
  nowMs: number,
): DueView | null {
  const t = parseDue(dueIso);
  if (t === null) return null;
  return { date: dueDate(t), overdue: active && nowMs > t };
}

/** A relative time ("3m ago"); the absolute instant rides the tooltip
    (LIA-299). A future instant reads as a future ("in 5m"), not as the
    past: the old zero-clamp rendered "0s ago" for an instant that had
    not arrived yet (a claim expiry — LIA-402). */
export function ago(iso: string): string {
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return iso;
  const s = (Date.now() - t) / 1000;
  const a = Math.abs(s);
  const q = s >= 0 ? "ago" : "in";
  if (a < 90) return Math.round(a) + "s " + q;
  if (a < 5400) return Math.round(a / 60) + "m " + q;
  if (a < 172800) return Math.round(a / 3600) + "h " + q;
  return Math.round(a / 86400) + "d " + q;
}
