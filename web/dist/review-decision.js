export function reviewDecision(t) {
    const rd = t.review_decision;
    if (!rd)
        return null;
    // No gate, no line (LIA-863): class none means the board recorded
    // that no review is required — rendering it on every card is noise
    // that drowns the agent/human cases that carry a named approver.
    if (rd.class === "none")
        return null;
    const line = "review: " + rd.class + (rd.reviewer ? " (" + rd.reviewer + ")" : "") + " — " + rd.reason;
    const tip = [
        rd.rule ? "rule: " + rd.rule : "",
        "by " + rd.decided_by + " @ " + rd.decided_at,
    ]
        .filter(Boolean)
        .join(" · ");
    return { line, tip };
}
