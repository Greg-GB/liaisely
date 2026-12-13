// board.ts — the board view's display laws: how the board page READS a
// board, as opposed to what the board IS. The workflow array is the
// state machine's definition (its order is data, not a reading order);
// the view supplies the reading order.
//
// Pure: the clocks and inputs are the caller's; nothing is mutated.
// Deterministic.

import type { Status, Task } from "./api.js";

// displayOrder — the board view's column order (LIA-650): the working
// board first — the non-end-role statuses (backlog, ready, in progress,
// review, blocked, …) in workflow order — then the archive: the
// end-role statuses (done, cancelled) in workflow order. Blocked is
// present-tense (the owner's action queue: the blocked [ops] rows, the
// "oldest blocked" stat) and reads ahead of done; the archive is where
// finished work goes, and it reads last. The law is a view concern —
// the stored workflow is the state machine and is not reordered, so
// every board reads work-first without a data change. Pure: a new
// array comes back, the input is not mutated. Deterministic.
export function displayOrder(statuses: readonly Status[]): Status[] {
  return [
    ...statuses.filter((s) => s.role !== "end"),
    ...statuses.filter((s) => s.role === "end"),
  ];
}

// filterByAssignee (LIA-700): the board's per-agent lens — the rows a
// given agent is working on. An empty assignee is the whole board (no
// filter). Pure (a new array, the input untouched) and deterministic.
export function filterByAssignee(
  tasks: readonly Task[],
  assignee: string,
): Task[] {
  if (!assignee) return [...tasks];
  return tasks.filter((t) => t.assignee === assignee);
}
