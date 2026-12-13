/** due-chip logic (LIA-299): pure — unit-tested against the emitted dist/.
    The engine parses the schedule at the edge (logic.ParseDue); the client
    only formats what it already holds. No clock, no DOM: the renderers
    pass `nowMs` so the tests can pin instants. */
/** Parse the schedule's wire form (ISO-8601). null = absent or
    unparseable — the chip renders nothing rather than garbage. */
export function parseDue(dueIso) {
    if (!dueIso)
        return null;
    const t = Date.parse(dueIso);
    return Number.isNaN(t) ? null : t;
}
/** The UTC calendar date of an instant (the schedule is a UTC instant). */
export function dueDate(t) {
    return new Date(t).toISOString().slice(0, 10);
}
/** The chip's verdict. `active` = the row sits in an in-flight column
    (an active or review role); rows in end-role columns keep their due
    date but are never marked overdue — the clock stopped when the work
    stopped. */
export function dueView(dueIso, active, nowMs) {
    const t = parseDue(dueIso);
    if (t === null)
        return null;
    return { date: dueDate(t), overdue: active && nowMs > t };
}
/** A relative time ("3m ago"); the absolute instant rides the tooltip
    (LIA-299). A future instant reads as a future ("in 5m"), not as the
    past: the old zero-clamp rendered "0s ago" for an instant that had
    not arrived yet (a claim expiry — LIA-402). */
export function ago(iso) {
    const t = Date.parse(iso);
    if (Number.isNaN(t))
        return iso;
    const s = (Date.now() - t) / 1000;
    const a = Math.abs(s);
    const q = s >= 0 ? "ago" : "in";
    if (a < 90)
        return Math.round(a) + "s " + q;
    if (a < 5400)
        return Math.round(a / 60) + "m " + q;
    if (a < 172800)
        return Math.round(a / 3600) + "h " + q;
    return Math.round(a / 86400) + "d " + q;
}
