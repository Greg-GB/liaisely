// moves.ts — the pure helpers of the page's write surface (M12,
// LIA-154): which move targets a card offers, the @mention option list,
// and the canonical error text. No DOM, no network — unit-tested in
// web/tests/moves.test.ts.
//
// The workflow-legal-move law the surface carries: the page offers a
// target per workflow status (plus the claim verb on a ready-role row)
// and NEVER decides legality itself — the engine applies the full
// transition law on the wire, and a refusal comes back as the canonical
// error, which describeError renders. A move the engine refuses is a
// move the page does not make.

import type { Agent, Task, TaskSpec, Workflow } from "./api.js";
import { LiaiselyError } from "./api.js";

export interface MoveTarget {
  kind: "claim" | "status";
  to: string; // the status key the target moves into
  label: string;
}

// moveTargets — the move control's options for a row: the claim verb
// when the row sits in a ready-role status (the claim law's entry role),
// then one entry per OTHER workflow status. The engine remains the
// referee: these are offers, not permissions.
export function moveTargets(task: Task, wf: Workflow | null | undefined): MoveTarget[] {
  const out: MoveTarget[] = [];
  if (!wf || !wf.statuses.length) return out;
  const role = (k: string) => {
    const s = wf.statuses.find((x) => x.key === k);
    return s ? s.role : "";
  };
  if (role(task.status) === "ready") {
    out.push({
      kind: "claim",
      to: wf.claim && wf.claim.to ? wf.claim.to : task.status,
      label: "claim (in_progress)",
    });
  }
  for (const s of wf.statuses) {
    if (s.key === task.status) continue;
    out.push({ kind: "status", to: s.key, label: s.label });
  }
  return out;
}

/* The DnD drop's write law (M13, LIA-376): the drop path is EXACTLY ONE
   move verb for a legal target, and NO write for an illegal one. The
   legality is the move menu's own (moveTargets: the same offers) — the
   engine stays the referee on the wire, and a refusal is its canonical
   error. The verb is always the move verb (never claim): the drop
   carries the confirmation note the move verb's law wants. `write` is
   injected so the client suite can pin the call count without a DOM. */

export interface DropWrite {
  moveTask(
    board: string,
    key: string,
    status: string,
    note: string,
    version: number,
  ): Promise<unknown>;
}

// dropTargets — the status keys a row may be dropped onto: the move
// menu's offers for the row, as a flat list (a ready row's claim offer
// and its in_progress status offer collapse to the same key).
export function dropTargets(
  task: Task,
  wf: Workflow | null | undefined,
): string[] {
  const out: string[] = [];
  for (const tg of moveTargets(task, wf)) {
    if (!out.includes(tg.to)) out.push(tg.to);
  }
  return out;
}

// performDrop — the drop's single write: one moveTask for a legal
// target, no call at all for an illegal one (the dragover gate keeps
// illegal columns from ever accepting, this is the second lock).
export async function performDrop(
  write: DropWrite,
  board: string,
  task: Task,
  to: string,
  note: string,
  wf: Workflow | null | undefined,
): Promise<boolean> {
  if (!dropTargets(task, wf).includes(to)) return false;
  await write.moveTask(board, task.key, to, note.trim(), task.version);
  return true;
}

/* The new-task form's spec law (M13, LIA-377): the create request
   carries the FILLED fields only — an empty field is omitted (the
   engine's defaults apply), never sent as an empty array or empty
   string. The due field carries the wire form (an RFC3339 instant,
   the engine's ParseDue is the law): the date input's YYYY-MM-DD is
   folded to midnight UTC of that date. Reviewer stays out of the
   create form (the self-review law makes a self-referential default
   worse than useless — it is set in the detail view after create). */

export interface CreateForm {
  title: string;
  description: string;
  priority: number;
  status: string;
  labels: string; // comma-separated
  due: string; // the date input's YYYY-MM-DD, or ""
  parent: string; // a task key, or ""
  blockedBy: string; // comma-separated task keys, or ""
  risk: string; // "low" | "medium" | "high", or "" (absent = the low behavior)
}

// splitList — the comma-separated list fields: split, trimmed, empties
// dropped ("a, ,b" -> ["a","b"]); the empty list is the signal for
// omission, not a value.
export function splitList(s: string): string[] {
  return s
    .split(",")
    .map((x) => x.trim())
    .filter((x) => x !== "");
}

// createSpec — the form values, spec-shaped: filled fields only.
export function createSpec(f: CreateForm): TaskSpec {
  const spec: TaskSpec = { title: f.title.trim() };
  if (f.description.trim()) spec.description = f.description.trim();
  spec.priority = f.priority;
  if (f.status) spec.status = f.status;
  const labels = splitList(f.labels);
  if (labels.length) spec.labels = labels;
  if (f.due) spec.due = f.due + "T00:00:00Z";
  if (f.parent.trim()) spec.parent = f.parent.trim();
  const blockedBy = splitList(f.blockedBy);
  if (blockedBy.length) spec.blocked_by = blockedBy;
  if (f.risk) spec.risk = f.risk;
  return spec;
}

// mentionOptions — the @mention select's options: the agents the board
// has seen (the who panel's list), sorted; an empty list is legal (the
// select offers "none" only).
export function mentionOptions(agents: Agent[]): string[] {
  return agents
    .map((a) => a.name)
    .filter((n) => n !== "")
    .sort((a, b) => a.localeCompare(b));
}

// describeError — the canonical envelope rendered as one line: the code
// leads (the class the agent or owner greps for), the message carries
// the detail, the key (when the error is task-scoped) at the end.
export function describeError(e: unknown): string {
  if (e instanceof LiaiselyError) {
    let s = e.code + ": " + e.message;
    if (e.key) s += " (" + e.key + ")";
    return s;
  }
  return String((e as { message?: string })?.message ?? e);
}
