// board-window.ts — the board window's lens (LIA-635, lensed LIA-649):
// the pure half of the board view's timeframe. The window is a lens on
// the done ARCHIVE — the end-role columns (done, cancelled) list only
// the rows that reached the end role within the window, and the
// per-agent done counts read the same span. One law, two faces:
// lensedRows and timeline's windowedDone must agree on which rows the
// window keeps (tests/board-window.test.ts pins the parity). A
// present-tense row is never lensed — windowing it would misreport the
// board (the LIA-635 protection, now applied where it means something:
// a terminal row is archive, an active row is now).
//
// Pure: the clock and the window are the caller's; the input is not
// mutated. Deterministic.

import type { Task } from "./api.js";

// lensedRows — the rows a column lists under the board window
// (LIA-649): the end-role columns (the archive) list only the rows that
// reached the end role within the window — a terminal row's updated_at
// IS its completion instant, and windowedDone reads that same field, so
// the column lens and the per-agent count keep the same rows. A null
// window start ("all") and every present-tense role list the rows as
// they are. A row exactly at the window's start is kept (the window is
// inclusive of its edge). Pure: a new array comes back, the input is
// not mutated. Deterministic.
export function lensedRows<T extends Pick<Task, "status" | "updated_at">>(
  list: readonly T[],
  role: string,
  startMs: number | null,
): T[] {
  if (role !== "end" || startMs === null) return [...list];
  return list.filter((t) => Date.parse(t.updated_at) >= startMs);
}
