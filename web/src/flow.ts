// flow.ts — the Flow view (LIA-910): the board's workflow state machine
// drawn live — the status nodes, the legal transition edges, and the
// board's rules in one visual. RENDERING ONLY: everything reads the
// page's own state.workflow and state.tasks (no fetch, no engine
// change); the admin workflow editor stays the write surface, Flow is
// the read.
//
// The pure helpers carry the laws (the nodes from the workflow array,
// the edges from the drag law, the rules from the conf structs) so the
// emitted-dist pins hold; the DOM layer is thin, like the timeline's.

import type { Task, Workflow } from "./api.js";
import { moveTargets } from "./moves.js";

export interface FlowNode {
  key: string;
  label: string;
  role: string;
  count: number;
  holders: string[]; // distinct assignees sitting in the status (the dots)
  badges: string[]; // the status's rules: note / artifact / gate
}

export interface FlowEdge {
  from: string;
  to: string;
  claim: boolean; // the edge is the claim verb's entry (a ready-role row)
}

// flowNodes — one node per workflow status, in the array's order (the
// array IS the state machine, not a reading order). The count is the
// live row count; the holders are the distinct assignees in the status;
// the badges name the status's rules (the done gate's evidence half and
// the pre-end command gate ride here).
export function flowNodes(wf: Workflow | null | undefined, tasks: Task[]): FlowNode[] {
  const out: FlowNode[] = [];
  if (!wf) return out;
  for (const st of wf.statuses) {
    const rows = tasks.filter((t) => t.status === st.key);
    const holders: string[] = [];
    for (const t of rows) {
      const a = (t.assignee || "").trim();
      if (a && !holders.includes(a)) holders.push(a);
    }
    const badges: string[] = [];
    if (st.requires_note) badges.push("note");
    if (st.requires_artifact) badges.push("artifact");
    if (st.gate) badges.push("gate");
    out.push({
      key: st.key,
      label: st.label,
      role: st.role,
      count: rows.length,
      holders,
      badges,
    });
  }
  return out;
}

// flowEdges — the legal transition edges, derived from the SAME law the
// drag-and-drop uses (moveTargets — one source of truth): a hypothetical
// row in each status offers its targets, and every offer is an edge. The
// engine remains the referee on the wire; these are the page's offers,
// never a second legality the page invents.
export function flowEdges(wf: Workflow | null | undefined): FlowEdge[] {
  const out: FlowEdge[] = [];
  if (!wf) return out;
  for (const st of wf.statuses) {
    // moveTargets reads the row's status and nothing else.
    const ghost = { status: st.key } as Task;
    for (const tg of moveTargets(ghost, wf)) {
      if (out.some((e) => e.from === st.key && e.to === tg.to)) continue;
      out.push({ from: st.key, to: tg.to, claim: tg.kind === "claim" });
    }
  }
  return out;
}

// flowRules — the conf structs as plain text, straight from the page's
// workflow object: the claim law, the review routing, the attention
// staleness bounds, and the auto-merge proof mode. An absent value says
// the engine default (the api.ts conf comments are the defaults' source).
export function flowRules(wf: Workflow | null | undefined): string[] {
  const out: string[] = [];
  if (!wf) return out;
  const c = wf.claim;
  let claim = `claim: ${c.from} → ${c.to} · TTL ${c.ttl_min}m`;
  if (c.max_held) claim += ` · max ${c.max_held} held per agent`;
  if (c.max_attempts) claim += ` · max ${c.max_attempts} attempts per row`;
  out.push(claim);
  out.push(
    `review: gated by ${wf.review && wf.review.gated_by ? wf.review.gated_by : "the engine default"}`,
  );
  const a = wf.attention || {};
  out.push(
    `attention: active stale ${a.active_stale_min ?? 240}m · blocked stale ${a.blocked_stale_min ?? 720}m · ` +
      `review stale ${a.review_stale_min ?? 720}m · reviewer idle ${
        a.reviewer_stale_days ?? "engine default"
      }d` +
      (a.due_overdue ? " · due overdue on" : ""),
  );
  out.push(
    `auto-merge: proof ${wf.auto_merge && wf.auto_merge.proof ? wf.auto_merge.proof : "server default"}`,
  );
  return out;
}

/* ---- the drawing (pure: markup strings, unit-testable) ---------------- */

const escXml = (s: string) =>
  s.replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;").replace(/"/g, "&quot;");

// The wide layout: the nodes in a row (workflow order), the forward
// edges arcing above the chain, the backward (reopen) edges below. The
// narrow layout stacks the nodes (the mobile degradation, the 888 wrap
// law): forward edges bulge right, backward edges left.
const W_NODE_W = 108;
const W_NODE_H = 78;
const W_GAP = 26;
const W_MARGIN = 16;
const W_TOP = 92; // the chain's top edge (the nodes' rect y)
const W_BOT = W_TOP + W_NODE_H;
const W_H = 244;

const N_NODE_W = 180;
const N_NODE_H = 64;
const N_GAP = 20;
const N_ARC_SPACE = 44; // room for the widest arc's bulge on each side
const N_PAD = 12; // top/bottom padding of the stacked layout

// edgePath — one legal transition as a quadratic arc with a computed
// arrowhead (no SVG marker ids: the styling rides classes, LIA-536).
// from/to are the attach points; ctrl the arc's control point.
function edgePath(x1: number, y1: number, x2: number, y2: number, cx: number, cy: number): string {
  const dx = x2 - cx;
  const dy = y2 - cy;
  const len = Math.hypot(dx, dy) || 1;
  const ux = dx / len;
  const uy = dy / len;
  // The barbs: 7px back from the tip, ±20° off the incoming ray.
  const cos = Math.cos(Math.PI / 9);
  const sin = Math.sin(Math.PI / 9);
  const b1x = x2 - 7 * (ux * cos - uy * sin);
  const b1y = y2 - 7 * (ux * sin + uy * cos);
  const b2x = x2 - 7 * (ux * cos + uy * sin);
  const b2y = y2 - 7 * (-ux * sin + uy * cos);
  return (
    `M ${x1} ${y1} Q ${cx} ${cy} ${x2} ${y2} ` +
    `M ${b1x.toFixed(1)} ${b1y.toFixed(1)} L ${x2} ${y2} L ${b2x.toFixed(1)} ${b2y.toFixed(1)}`
  );
}

// nodeSvg — one status node: the label (ellipsized by hand — SVG text
// has no ellipsis), the live count, the role, the rule badges, and the
// holder dots (a <title> per dot names the agent).
function nodeSvg(n: FlowNode, x: number, y: number, w: number, h: number): string {
  const label = n.label.length > 13 ? n.label.slice(0, 12) + "…" : n.label;
  const parts = [
    `<g class="flow-node" data-status="${escXml(n.key)}" role="button" tabindex="0" aria-label="${escXml(
      n.label + ": " + n.count + " rows",
    )}">`,
    `<rect class="flow-node-box" x="${x}" y="${y}" width="${w}" height="${h}" rx="8"/>`,
    `<text class="flow-node-label" x="${x + 9}" y="${y + 17}">${escXml(label)}</text>`,
    `<text class="flow-node-count" x="${x + w - 9}" y="${y + 17}" text-anchor="end">${n.count}</text>`,
    `<text class="flow-node-role" x="${x + 9}" y="${y + 32}">${escXml(n.role)}</text>`,
  ];
  if (n.badges.length) {
    parts.push(
      `<text class="flow-node-badges" x="${x + 9}" y="${y + 46}">${escXml(n.badges.join(" · "))}</text>`,
    );
  }
  // The holder dots along the node's bottom edge (both layouts): the
  // narrow node is wide enough for the same row.
  const shown = n.holders.slice(0, 8);
  shown.forEach((agent, k) => {
    parts.push(
      `<circle class="flow-holder" cx="${x + 11 + k * 10}" cy="${y + h - 11}" r="3.5"><title>${escXml(
        agent,
      )}</title></circle>`,
    );
  });
  if (n.holders.length > 8) {
    parts.push(
      `<text class="flow-node-more" x="${x + 11 + 8 * 10}" y="${y + h - 8}">+${n.holders.length - 8}</text>`,
    );
  }
  parts.push("</g>");
  return parts.join("");
}

// flowSvg — one hand-rolled SVG of the state machine (the rollups/why
// idiom: markup strings from escaped data only). vertical picks the
// stacked layout. The edges are flowEdges — the drag law's own offers.
export function flowSvg(wf: Workflow | null | undefined, nodes: FlowNode[], vertical: boolean): string {
  const edges = flowEdges(wf);
  const idx: Record<string, number> = {};
  nodes.forEach((n, i) => (idx[n.key] = i));
  const parts: string[] = [];
  if (vertical) {
    const xNode = N_ARC_SPACE;
    const w = xNode * 2 + N_NODE_W;
    const h = N_PAD * 2 + nodes.length * (N_NODE_H + N_GAP) - N_GAP;
    parts.push(
      `<svg viewBox="0 0 ${w} ${h}" width="${w}" height="${h}" role="img" aria-label="the workflow state machine" class="flow-svg-narrow">`,
    );
    const yTop = (i: number) => N_PAD + i * (N_NODE_H + N_GAP);
    const yc = (i: number) => yTop(i) + N_NODE_H / 2;
    for (const e of edges) {
      const fi = idx[e.from];
      const ti = idx[e.to];
      if (fi === undefined || ti === undefined) continue;
      const span = ti - fi;
      const cls = "flow-edge" + (e.claim ? " flow-edge-claim" : "");
      if (span > 0) {
        // Forward (downward): the arc bulges right, wider the longer the span.
        const cx = xNode + N_NODE_W + 8 + 5 * span;
        parts.push(
          `<path class="${cls}" d="${edgePath(xNode + N_NODE_W, yc(fi), xNode + N_NODE_W, yc(ti), cx, (yc(fi) + yc(ti)) / 2)}"/>`,
        );
      } else if (span < 0) {
        // Backward (reopen): the arc bulges left.
        const cx = xNode - 8 - 5 * -span;
        parts.push(
          `<path class="${cls}" d="${edgePath(xNode, yc(fi), xNode, yc(ti), cx, (yc(fi) + yc(ti)) / 2)}"/>`,
        );
      }
    }
    nodes.forEach((n, i) => parts.push(nodeSvg(n, xNode, yTop(i), N_NODE_W, N_NODE_H)));
    parts.push("</svg>");
  } else {
    const w = W_MARGIN * 2 + nodes.length * W_NODE_W + (nodes.length - 1) * W_GAP;
    parts.push(
      `<svg viewBox="0 0 ${w} ${W_H}" width="${w}" height="${W_H}" role="img" aria-label="the workflow state machine" class="flow-svg-wide">`,
    );
    const xc = (i: number) => W_MARGIN + i * (W_NODE_W + W_GAP) + W_NODE_W / 2;
    for (const e of edges) {
      const fi = idx[e.from];
      const ti = idx[e.to];
      if (fi === undefined || ti === undefined) continue;
      const span = ti - fi;
      const cls = "flow-edge" + (e.claim ? " flow-edge-claim" : "");
      if (span > 0) {
        parts.push(
          `<path class="${cls}" d="${edgePath(xc(fi), W_TOP, xc(ti), W_TOP, (xc(fi) + xc(ti)) / 2, W_TOP - 24 - 6 * span)}"/>`,
        );
      } else if (span < 0) {
        parts.push(
          `<path class="${cls}" d="${edgePath(xc(fi), W_BOT, xc(ti), W_BOT, (xc(fi) + xc(ti)) / 2, W_BOT + 24 + 6 * -span)}"/>`,
        );
      }
    }
    nodes.forEach((n, i) =>
      parts.push(nodeSvg(n, W_MARGIN + i * (W_NODE_W + W_GAP), W_TOP, W_NODE_W, W_NODE_H)),
    );
    parts.push("</svg>");
  }
  return parts.join("");
}

/* ---- the page (DOM, thin) --------------------------------------------- */

export interface FlowDeps {
  el: (tag: string, text?: string | null, cls?: string) => HTMLElement;
  $: (id: string) => HTMLElement;
  // A node's click: the board's own column focus (the mobile tab bar's
  // active column) + the view switch — main.ts wires it; the page makes
  // no data call of its own.
  onNode: (status: string) => void;
}

// renderFlow — the Flow view's body: the two SVG layouts (CSS picks
// wide/narrow at the 640px line — the mobile degradation needs no
// matchMedia timing), then the rules panel. Everything reads the
// caller's loaded state; the refresh path re-renders the open page.
export function renderFlow(d: FlowDeps, wf: Workflow | null | undefined, tasks: Task[]): void {
  const body = d.$("flow-body");
  body.replaceChildren();
  const nodes = flowNodes(wf, tasks);
  if (!nodes.length) {
    body.appendChild(d.el("div", "no workflow on this board", "empty"));
    return;
  }
  // The SVG strings are built from escaped data only (the rollups law).
  for (const vertical of [false, true]) {
    const holder = d.el("div", null, "flow-chart " + (vertical ? "flow-chart-narrow" : "flow-chart-wide"));
    holder.innerHTML = flowSvg(wf, nodes, vertical);
    holder.querySelectorAll<SVGGElement>("g.flow-node").forEach((g) => {
      const key = g.dataset.status || "";
      g.addEventListener("click", () => d.onNode(key));
      g.addEventListener("keydown", (ev) => {
        if (ev.key === "Enter" || ev.key === " ") {
          ev.preventDefault();
          d.onNode(key);
        }
      });
    });
    body.appendChild(holder);
  }
  const rules = d.el("div", null, "flow-rules");
  rules.appendChild(d.el("div", "the board's rules", "sub"));
  for (const line of flowRules(wf)) rules.appendChild(d.el("div", line, "flow-rule"));
  body.appendChild(rules);
}