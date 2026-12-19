// events.ts — the board page's event-row formatting (split out of
// main.ts by LIA-422: the detail view's activity rows and the feed's
// rows both read the same extra-text for an event, so the formatter
// lives in one place, shared by web/src/detail.ts and the feed).
import type { EventItem } from "./api.js";

// evKindClass — the kind's semantic color class, shared by the feed's
// rows, the ticker, and the log's kind cell: the same kind gets the same
// hue in every view (LIA-537). An unknown kind gets no class.
export function evKindClass(kind: string): string {
  const k = kind.toLowerCase();
  if (k.includes("claim")) return "claim";
  if (k.includes("done") || k.includes("approved")) return "done";
  if (
    k.includes("fail") ||
    k.includes("reject") ||
    k.includes("refus") ||
    k.includes("release")
  )
    return "refuse";
  if (k.includes("block") || k.includes("wait")) return "block";
  if (k.includes("review")) return "review";
  if (k === "pr-fact" || k.includes("merge")) return "prfact";
  return "";
}

// evExtra — the one-line extra for an event row: the move's from -> to,
// the created row's title, a mention's target, the auto-merge failure's
// PR + class, the handover's note. The engine's event kinds are the
// vocabulary (an unknown kind reads as nothing).
export function evExtra(e: EventItem): string {
  const d = (e.data || {}) as Record<string, unknown>;
  switch (e.kind) {
    case "task-moved":
    case "claimed": // a claim is a move the engine logs under its own kind
      return String(d.from) + " -> " + String(d.to);
    case "task-created":
      return '"' + String(d.title || "") + '"';
    case "mentioned":
      return "@" + String(d.at || "");
    case "auto-merge-failed":
      return "pr " + String(d.pr || "?") + " " + String(d.class || "?");
    case "build-broken": // the post-merge build check found RED (LIA-1213)
      return "pr " + String(d.pr || "?") + " red at " + String(d.merge_commit || "?").slice(0, 7);
    case "build-clean":
      return "pr " + String(d.pr || "?") + " green at " + String(d.merge_commit || "?").slice(0, 7);
    case "task-handover": {
      const n = String(d.note || "").split("\n")[0].slice(0, 60);
      return (
        String(d.from || "?") + " -> " + String(d.to || "?") + (n ? '  "' + n + '"' : "")
      );
    }
    case "doc-created": // the board's document entity (LIA-677)
      return '"' + String(d.title || "") + " (" + String(d.owner || "?") + ")";
    case "doc-updated":
      return "v" + String(d.version || "?") + " " + String(d.sha || "").slice(0, 8);
    case "doc-transferred": {
      const n = String(d.note || "").split("\n")[0].slice(0, 60);
      return (
        String(d.from || "?") + " -> " + String(d.to || "?") + (n ? '  "' + n + '"' : "")
      );
    }
    case "doc-deleted":
      return (
        "v" +
        String(d.version || "?") +
        (d.note ? '  "' + String(d.note).split("\n")[0].slice(0, 60) + '"' : "")
      );
    default:
      return "";
  }
}

// docKeyOf — the document key a doc-* event references (doc-created /
// doc-updated / doc-transferred / doc-deleted all ride the key in data.doc,
// LIA-677/678), or null for any other kind (or a doc event with no key).
// The feed and the log share this to make a doc event row open its
// document (LIA-695).
export function docKeyOf(e: EventItem): string | null {
  const k = e.kind.toLowerCase();
  if (
    k !== "doc-created" &&
    k !== "doc-updated" &&
    k !== "doc-transferred" &&
    k !== "doc-deleted"
  ) {
    return null;
  }
  const d = (e.data || {}) as Record<string, unknown>;
  return typeof d.doc === "string" && d.doc ? d.doc : null;
}
