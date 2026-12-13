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
import { LiaiselyError } from "./api.js";
// moveTargets — the move control's options for a row: the claim verb
// when the row sits in a ready-role status (the claim law's entry role),
// then one entry per OTHER workflow status. The engine remains the
// referee: these are offers, not permissions.
export function moveTargets(task, wf) {
    const out = [];
    if (!wf || !wf.statuses.length)
        return out;
    const role = (k) => {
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
        if (s.key === task.status)
            continue;
        out.push({ kind: "status", to: s.key, label: s.label });
    }
    return out;
}
// dropTargets — the status keys a row may be dropped onto: the move
// menu's offers for the row, as a flat list (a ready row's claim offer
// and its in_progress status offer collapse to the same key).
export function dropTargets(task, wf) {
    const out = [];
    for (const tg of moveTargets(task, wf)) {
        if (!out.includes(tg.to))
            out.push(tg.to);
    }
    return out;
}
// performDrop — the drop's single write: one moveTask for a legal
// target, no call at all for an illegal one (the dragover gate keeps
// illegal columns from ever accepting, this is the second lock).
export async function performDrop(write, board, task, to, note, wf) {
    if (!dropTargets(task, wf).includes(to))
        return false;
    await write.moveTask(board, task.key, to, note.trim(), task.version);
    return true;
}
// splitList — the comma-separated list fields: split, trimmed, empties
// dropped ("a, ,b" -> ["a","b"]); the empty list is the signal for
// omission, not a value.
export function splitList(s) {
    return s
        .split(",")
        .map((x) => x.trim())
        .filter((x) => x !== "");
}
// createSpec — the form values, spec-shaped: filled fields only.
export function createSpec(f) {
    const spec = { title: f.title.trim() };
    if (f.description.trim())
        spec.description = f.description.trim();
    spec.priority = f.priority;
    if (f.status)
        spec.status = f.status;
    const labels = splitList(f.labels);
    if (labels.length)
        spec.labels = labels;
    if (f.due)
        spec.due = f.due + "T00:00:00Z";
    if (f.parent.trim())
        spec.parent = f.parent.trim();
    const blockedBy = splitList(f.blockedBy);
    if (blockedBy.length)
        spec.blocked_by = blockedBy;
    if (f.risk)
        spec.risk = f.risk;
    return spec;
}
// mentionOptions — the @mention select's options: the agents the board
// has seen (the who panel's list), sorted; an empty list is legal (the
// select offers "none" only).
export function mentionOptions(agents) {
    return agents
        .map((a) => a.name)
        .filter((n) => n !== "")
        .sort((a, b) => a.localeCompare(b));
}
// describeError — the canonical envelope rendered as one line: the code
// leads (the class the agent or owner greps for), the message carries
// the detail, the key (when the error is task-scoped) at the end.
export function describeError(e) {
    if (e instanceof LiaiselyError) {
        let s = e.code + ": " + e.message;
        if (e.key)
            s += " (" + e.key + ")";
        return s;
    }
    return String(e?.message ?? e);
}
