// admin.ts — the admin/portal section of the board page (M13, LIA-373
// deployment read + LIA-391 running state, LIA-392 board delete; split
// out of main.ts by LIA-422): the deployment read (info), the workflow
// editor, the agent-token mint/revoke, the mode-B account surface, the
// board-delete control. The engine is the referee for every move — a
// refusal (agent-class token, CONFLICT on a live board, a board the
// account owns) renders verbatim.
//
// LIA-926: the section-card layout. The surface was a flat stream of
// .sub labels + dim lines + bare buttons (owner: "a wall of text with
// buttons, no clear design"). Now: every section is a bordered card
// with a title + purpose caption; the deployment/running facts are
// key/value rows with status chips for booleans; the roster/tokens/
// accounts read as small tables (header row, right-aligned actions);
// the destructive verb sits in its own danger card; a jump row of
// chips at the top scrolls to each section. Presentation only — every
// engine call, value, flash message, and verbatim refusal is
// unchanged, and the LIA-858 latest-wins render guard is intact.
//
// LIA-942: the workflow editor carries a pre-save diff preview — the
// whole-replace workflow write's impact (statuses, roles, flags, conf,
// sensitive paths), grouped by section, above the save controls. Pure
// client-side: no route, no openapi change; the save path never reads
// the diff (visibility, not a gate — the engine is the referee).
//
// No module state of its own: the page state (the shared mutable object)
// and the page's DOM/flash helpers arrive as deps, the pure-helper
// discipline applied to a view module.
import type {
  AccountRow,
  Board,
  Client,
  Info,
  InfoAgent,
  Status,
  Task,
  TokenInfo,
  Workflow,
} from "./api.js";
import { describeError } from "./moves.js";
import { ago } from "./due.js";
// The builder (LIA-941) renders the same nodes the Flow view renders —
// reuse its pure node projection instead of re-deriving labels, badges
// and live counts a second time.
import { flowNodes } from "./flow.js";

// rosterLabel (LIA-707) renders one agent's roster line: the name, its
// kind, and the last-seen age — "hermes (agent) · 3d ago". A never-seen
// agent (no last_seen) omits the age. Pure — pinned in tests/admin.test.ts
// (the view module's pure-helper discipline).
export function rosterLabel(a: InfoAgent): string {
  // A never-seen agent carries the Go zero time (year 1) — there is no
  // last touch to render, so omit the age.
  const seen = a.last_seen !== "" && !a.last_seen.startsWith("0001-");
  const age = seen ? " · " + ago(a.last_seen) : "";
  return a.name + " (" + a.kind + ")" + age;
}

// The deps the section needs from the page: the state object (the admin
// section writes admin/tokens/accounts/workflow/boardInfo into it, and
// clears board on a board delete) plus the shared helpers and the
// page-scope refreshers a board delete re-runs.
export interface AdminDeps {
  state: {
    client: Client;
    board: string;
    boards: Board[];
    admin: Info | null;
    workflow: Workflow | null;
    boardInfo: Board | null;
    tasks: Task[]; // the board's rows — the workflow editor's in-use lock counts them (LIA-940); the builder's node counts read them (LIA-941)
    tokens: TokenInfo[];
    accounts: AccountRow[];
  };
  el: (tag: string, text?: string | null, cls?: string) => HTMLElement;
  $: (id: string) => HTMLElement;
  flash: (msg: string, bad?: boolean) => void;
  renderConfig: () => void;
  refreshAdmin: () => Promise<void>;
  refreshTasks: () => Promise<void>;
  loadBoards: () => Promise<void>;
  restartFeed: () => void;
  refreshWho: () => Promise<void>;
  refreshRoster: () => Promise<void>;
  openOverlay: (title: string) => void;
  closeOverlay: () => void;
  probeAsk: () => Promise<void>;
}

// parseCapList — the capabilities comma input's raw text to a clean set:
// split on commas, trim each piece, drop empties, dedupe (input order
// kept). Pure (the editor's only non-DOM logic, testable in isolation);
// the engine re-normalizes on the server (the single validation entry
// point), so this is display hygiene, not the law.
export function parseCapList(raw: string): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const part of raw.split(",")) {
    const s = part.trim();
    if (s === "" || seen.has(s)) continue;
    seen.add(s);
    out.push(s);
  }
  return out;
}

// renderAdmin — the whole section (M13, LIA-373): the deployment read
// is the gate; an agent-class token gets the engine's refusal verbatim.
// Latest-wins render guard (LIA-858): a boot whose view is admin renders
// it twice — openView('admin') -> openAdminPage and the boot's
// refreshAdmin both call renderAdmin — and each clears (replaceChildren)
// before its first await (info()), so the overlapping calls BOTH append
// the full section and everything shows twice. Each call claims a
// sequence number; a call that is no longer the latest bails at its next
// checkpoint instead of appending into a box a newer render cleared.
let adminRenderSeq = 0;
export async function renderAdmin(d: AdminDeps) {
  const box = d.$("admin");
  if (!box) return;
  box.replaceChildren();
  if (!d.state.board) return;
  const mySeq = ++adminRenderSeq;

  // The deployment read — the gate for the whole section. A refusal
  // (an agent-class token) renders the engine's message verbatim,
  // styled as an error with a next action (LIA-568): the operator
  // surface needs an operator token, and the sidebar's switch-token
  // control is how a human gets one.
  try {
    d.state.admin = await d.state.client.info();
  } catch (e) {
    if (mySeq !== adminRenderSeq) return;
    box.appendChild(d.el("div", "deployment read refused: " + describeError(e), "refused"));
    box.appendChild(d.el("div", "next: switch to an operator token (sidebar — switch token)", "dim"));
    return;
  }
  if (mySeq !== adminRenderSeq) return;
  const i = d.state.admin;

  // --- the LIA-926 layout helpers (presentation only) -------------------
  // The jump row: one chip per section; a click scrolls that section
  // into view. The page gets an at-a-glance map instead of an
  // unbounded scroll.
  const jump = d.el("div", null, "admin-jump");
  box.appendChild(jump);
  const jumpTo = (id: string, label: string) => {
    const c = d.el("button", label, "chip jump") as HTMLButtonElement;
    c.type = "button";
    c.title = "jump to " + label;
    c.onclick = () => d.$(id)?.scrollIntoView({ behavior: "smooth", block: "start" });
    jump.appendChild(c);
  };
  // The section card: bordered, headered (title + one-line purpose
  // caption — the read-only / engine-is-the-referee notes that used to
  // ride as orphan dim lines), with its jump chip. The danger card
  // takes the alert accent and holds the destructive verb only.
  const card = (id: string, title: string, cap: string, jumpLabel: string, danger = false) => {
    jumpTo(id, jumpLabel);
    const c = d.el("div", null, danger ? "admin-card danger" : "admin-card");
    c.id = id;
    const head = d.el("div", null, "admin-head");
    head.appendChild(d.el("div", title, "admin-title"));
    head.appendChild(d.el("div", cap, "admin-cap"));
    c.appendChild(head);
    box.appendChild(c);
    return c;
  };
  // The status chip: one tone per meaning — on/set = emerald, off =
  // faint, caution = amber, unset/danger = red. The base .chip is the
  // page's shared pill; the tones ride on top of it.
  const stat = (text: string, tone: string) => d.el("span", text, "chip stat " + tone);
  // A key/value fact row: label column + mono value column. The value
  // is text or an element (a status chip).
  const kv = (c: HTMLElement, k: string, v: string | HTMLElement) => {
    const row = d.el("div", null, "kv");
    row.appendChild(d.el("div", k, "k"));
    const vv = d.el("div", null, "v");
    if (typeof v === "string") vv.appendChild(d.el("span", v));
    else vv.appendChild(v);
    row.appendChild(vv);
    c.appendChild(row);
  };
  // The table header row (roster/tokens/accounts): one cell per column.
  const thead = (parent: HTMLElement, cols: string[], grid: string) => {
    const h = d.el("div", null, "arow " + grid + " arow-head");
    for (const col of cols) h.appendChild(d.el("div", col, "ah"));
    parent.appendChild(h);
  };

  // The caller class the engine reported (the page's identity on the
  // admin surface) + the deployment layer: read-only (there is no
  // runtime mutation of deployment settings — they change on restart).
  const dep = card("admin-sec-deployment", "Deployment",
    "read-only — the deployment layer changes on server restart, never at runtime", "deployment");
  kv(dep, "caller", i.caller);
  kv(dep, "server", i.server);
  kv(dep, "db", i.db_path);
  kv(dep, "listen", i.listen + (i.tls ? " (tls)" : ""));
  kv(dep, "strict tokens", stat(i.strict_tokens ? "on" : "off", i.strict_tokens ? "on" : "warn"));
  kv(dep, "shared token", stat(i.token_set ? "set" : "UNSET", i.token_set ? "on" : "bad"));
  kv(dep, "default claim ttl", i.claim_ttl_min + "m");
  if (i.base_url) kv(dep, "base url", i.base_url);
  if (i.default_agent) kv(dep, "default agent", i.default_agent);
  if (i.retention_s)
    kv(dep, "retention", i.retention_s + "s window" +
      (i.retention_every_s ? " / " + i.retention_every_s + "s period" : ""));
  if (i.backup)
    kv(dep, "backup", i.backup.dir + " every " + i.backup.every_s +
      "s, keep " + i.backup.keep);
  kv(dep, "github poller", stat(i.github_poller ? "on" : "off", i.github_poller ? "on" : "off"));
  // The effective auto-merge policy (M11, LIA-576): the act's posture
  // first — the one fact the perimeter law turns on (on = the merge act
  // is enabled) — then the bounds the poller's gate chain actually
  // reads; absent = the poller's opt-in is off.
  if (i.auto_merge) {
    kv(dep, "auto-merge act", stat(i.auto_merge.on ? "on" : "off", i.auto_merge.on ? "on" : "off"));
    kv(dep, "auto-merge bounds",
      "lines " + i.auto_merge.max_lines + " / files " + i.auto_merge.max_files +
      " / frozen " + (i.auto_merge.frozen ? "on" : "off"));
    kv(dep, "auto-merge opt-out label", i.auto_merge.no_auto_label);
  } else {
    kv(dep, "auto-merge", stat("off", "off"));
  }
  kv(dep, "otlp", stat(i.otlp ? "on" : "off", i.otlp ? "on" : "off"));

  // The running state (M13, LIA-391): what the server is actually
  // running — the two rate limiters' effective settings (the
  // limiter's own units: capacity + refill per second; the config flags are
  // per-minute and the limiter converts), the engine's attention
  // defaults, and the uptime.
  const num = (n: number) => (Number.isInteger(n) ? String(n) : String(Math.round(n * 10) / 10));
  const run = card("admin-sec-running", "Running state",
    "what the server is actually running — the limiters' effective settings, the attention defaults, and the uptime", "running");
  kv(run, "rate — ip", num(i.rate.ip.capacity) + " burst, " + num(i.rate.ip.refill_per_s) + " refill/s");
  kv(run, "rate — token", num(i.rate.token.capacity) + " burst, " + num(i.rate.token.refill_per_s) + " refill/s");
  kv(run, "attention defaults", i.attention_defaults.active_stale_min + "m active / " +
    i.attention_defaults.blocked_stale_min + "m blocked / " +
    i.attention_defaults.review_stale_min + "m review");
  kv(run, "uptime", i.uptime_s + "s");
  if (i.agents.length)
    run.appendChild(d.el("div", "roster kinds: " + i.agents.map((a) => rosterLabel(a)).join(", "), "dim"));

  // The roster editor (LIA-691): set each agent's roles (the closed
  // vocabulary: developer / reviewer) and capabilities (free-form). The
  // deployment read above is the gate (an agent-class token never gets
  // past it), so this section is operator-only by construction. The
  // engine is the referee: the closed-vocabulary role check, the
  // name-shape law, and the shared-token gate all apply server-side — a
  // refusal renders verbatim, exactly like the workflow editor and the
  // token mint. The current roles/capabilities come from the info roster
  // (pre-populating the editor, so a save never silently clears what the
  // operator can see — the agent PATCH always overwrites the capability
  // set, and a blank field would clear it).
  const ro = card("admin-sec-roster", "Roster — roles & capabilities",
    "operator only — the engine is the referee (closed-vocabulary roles, name-shape law, shared-token gate); refusals render verbatim", "roster");
  if (!i.agents.length) {
    ro.appendChild(d.el("div", "no agents registered", "empty"));
  } else {
    thead(ro, ["agent", "roles", "capabilities", ""], "agrid4");
  }
  for (const a of i.agents) {
    const row = d.el("div", null, "roster-edit agrid4");
    // LIA-707: the last-seen age next to the name (rosterLabel) — a dead
    // agent (past the liveness window) is dimmed further, visible at a
    // glance without a second click.
    const nameEl = d.el("div", rosterLabel(a));
    if (!a.alive) nameEl.style.opacity = "0.55";
    row.appendChild(nameEl);
    // The role checkboxes (the closed vocabulary; pre-checked from the
    // agent's current roles).
    const rolesWrap = d.el("div", null, "roster-roles");
    for (const r of ["developer", "reviewer"]) {
      const cb = d.el("input") as HTMLInputElement;
      cb.type = "checkbox";
      cb.value = r;
      cb.checked = (a.roles ?? []).includes(r);
      const lbl = d.el("label", " " + r, "dim");
      lbl.prepend(cb);
      rolesWrap.appendChild(lbl);
    }
    row.appendChild(rolesWrap);
    // The capabilities comma input (pre-filled from the agent's current
    // capabilities; parseCapList cleans it on save).
    const capsIn = d.el("input") as HTMLInputElement;
    capsIn.type = "text";
    capsIn.value = (a.capabilities ?? []).join(", ");
    capsIn.placeholder = "capabilities (comma-separated)";
    capsIn.autocomplete = "off";
    capsIn.spellcheck = false;
    row.appendChild(capsIn);
    const saveBtn = d.el("button", "save", "btn") as HTMLButtonElement;
    saveBtn.onclick = async () => {
      const checked: string[] = [];
      rolesWrap.querySelectorAll("input[type=checkbox]").forEach((c) => {
        const cb = c as HTMLInputElement;
        if (cb.checked) checked.push(cb.value);
      });
      try {
        const res = await d.state.client.setAgentConfig(
          a.name,
          parseCapList(capsIn.value),
          checked,
        );
        d.flash(
          "updated " + res.name +
            " — roles: " + ((res.roles ?? []).join(", ") || "none") +
            "; capabilities: " + ((res.capabilities ?? []).join(", ") || "none"),
          false,
        );
        await d.refreshAdmin(); // re-read the roster with the new state
      } catch (e) {
        d.flash(describeError(e)); // the engine's refusal, verbatim
      }
    };
    const acts = d.el("div", null, "acts");
    acts.appendChild(saveBtn);
    row.appendChild(acts);
    ro.appendChild(row);
  }

  // The workflow editor (LIA-940): a structured editor over the one
  // draft object — the settings rows, the status table, the
  // sensitive-path tags, the save ergonomics, and the collapsible raw
  // JSON view all edit the same draft (the LIA-569 one-editor law).
  // The engine is the referee: statuses may be added, in-use statuses
  // keep their role, and every refusal (WORKFLOW_INVALID, FORBIDDEN)
  // renders verbatim. The logic lives in the pure helpers below and
  // buildWorkflowEditor.
  const wf = card("admin-sec-workflow", "Workflow",
    "one draft, two views, one save path — the engine is the referee (statuses may be added; in-use statuses keep their role); refusals render verbatim", "workflow");
  buildWorkflowEditor(d, wf);

  // Board settings: the input cap and retention are create-time only
  // (no change route — shown read-only). The auto-merge bounds are
  // the exception (M13, LIA-577): the live, operator-only override of
  // the diff-bound gate's bounds (board > startup env > constant);
  // 0 clears a bound back to the inheritance.
  if (d.state.boardInfo) {
    const bInfo = d.state.boardInfo;
    const bd = card("admin-sec-board", "Board",
      "board-scoped settings — the input cap and retention are create-time only (read-only)", "board");
    if (bInfo.owner) kv(bd, "board owner", bInfo.owner);
    if (bInfo.input_cap)
      kv(bd, "input cap", bInfo.input_cap + " bytes (read-only: set at board create)");
    if (bInfo.retention)
      kv(bd, "retention", bInfo.retention + "s (read-only: set at board create)");

    // The auto-merge bounds: the effective read (the board override,
    // or the inheritance) + the control (two number inputs + save).
    const am = card("admin-sec-bounds", "Auto-merge",
      "the per-board posture, the board's GitHub repo binding, and the live, operator-only override of the diff-bound gate's bounds — board > startup env > constant; 0 clears a bound, empty clears the repo binding back to the server repo", "bounds");
    // The effective posture read (LIA-968): the board's workflow
    // auto_merge.enabled — off stands this board's merge act down
    // alone; the write path is the workflow editor above.
    const posture = bInfo.workflow?.auto_merge?.enabled;
    kv(am, "posture",
      posture === false
        ? "OFF for this board (auto_merge.enabled=false — other boards keep merging)"
        : posture === true
          ? "on (explicit — still subject to the server posture)"
          : "inherit (the server posture decides)");
    // The board-level merge prediction: the gates this card can see —
    // the server act, the kill switch, the board posture, the proof
    // mode, the repo binding. The row-level gates (the no-auto label,
    // the diff bounds, the verdict, the bar check) are per-PR and stay
    // with the row's refusal mark; the prediction must not claim to see
    // them. The server's configured repo is not on the wire, so an empty
    // binding is named as "the server's configured repo" without
    // asserting its value.
    const ai = i.auto_merge;
    const proof = bInfo.workflow?.auto_merge?.proof;
    let verdict: string;
    let tone: string;
    let reason: string;
    if (!ai) {
      verdict = "no";
      tone = "off";
      reason = "the poller's opt-in is off (no GitHub credential) — no gate chain runs";
    } else if (ai.frozen) {
      verdict = "no";
      tone = "warn";
      reason = "frozen (the kill switch) — clear LIAISELY_AUTO_MERGE_FROZEN and restart";
    } else if (!ai.on) {
      verdict = "no";
      tone = "warn";
      reason = "the server act is off — set LIAISELY_AUTO_MERGE=on and restart";
    } else if (posture === false) {
      verdict = "no";
      tone = "warn";
      reason = "the board posture is off (auto_merge.enabled=false) — other boards keep merging";
    } else {
      verdict = "yes";
      tone = "on";
      reason =
        "act on · posture " + (posture === true ? "explicit on" : "inherit") +
        " · proof " + (proof || "default (bar)") +
        " · repo " + (bInfo.github_repo || "the server's configured repo") +
        " — the row gates (no-auto, bounds, verdict, bar check) decide per PR";
    }
    const willMerge = d.el("span");
    willMerge.appendChild(stat(verdict, tone));
    willMerge.appendChild(d.el("span", " " + reason, "dim"));
    kv(am, "will merge?", willMerge);
    // The board's GitHub repo binding: the repo the board's URL-less PR
    // artifacts and discovery observe (and auto-merge) against —
    // precedence artifact URL > this binding > the server's configured
    // repo (LIAISELY_GITHUB_REPO). Operator-only write; the engine is
    // the referee (the owner/repo shape, the caller class) — a refusal
    // renders verbatim, and the write is live (the next poller sweep
    // reads it, no restart).
    const repoIn = d.el("input", "", "field") as HTMLInputElement;
    repoIn.type = "text";
    repoIn.value = bInfo.github_repo ?? "";
    repoIn.placeholder = "owner/repo (empty = inherit the server repo)";
    repoIn.title = "the board's GitHub repo binding (owner/repo; empty clears back to the server default)";
    kv(am, "github repo", repoIn);
    kv(am, "effective",
      (bInfo.automerge_max_files ? bInfo.automerge_max_files + " files" : "inherit (startup env)") +
      " / " +
      (bInfo.automerge_max_lines ? bInfo.automerge_max_lines + " lines" : "inherit (startup env)"));
    const filesIn = d.el("input", "", "field") as HTMLInputElement;
    filesIn.type = "number";
    filesIn.min = "0";
    filesIn.value = String(bInfo.automerge_max_files ?? 0);
    filesIn.title = "max changed files (0 = inherit)";
    const linesIn = d.el("input", "", "field") as HTMLInputElement;
    linesIn.type = "number";
    linesIn.min = "0";
    linesIn.value = String(bInfo.automerge_max_lines ?? 0);
    linesIn.title = "max diff lines (0 = inherit)";
    kv(am, "files", filesIn);
    kv(am, "lines", linesIn);
    const amSave = d.el("button", "save bounds", "btn") as HTMLButtonElement;
    amSave.onclick = async () => {
      try {
        const b = await d.state.client.setAutoMergeBounds(
          d.state.board,
          Math.max(0, filesIn.valueAsNumber || 0),
          Math.max(0, linesIn.valueAsNumber || 0),
        );
        d.state.boardInfo = b;
        d.renderConfig();
        await d.refreshAdmin(); // the admin view re-reads the effective bound
        d.flash("auto-merge bounds updated (live)", false);
      } catch (e) {
        d.flash(describeError(e)); // the engine's refusal, verbatim
      }
    };
    am.appendChild(amSave);
    // The repo binding's own save (the engine's refusal renders
    // verbatim, like every other admin control): "" clears the binding
    // back to the server's configured repo.
    const repoSave = d.el("button", "save repo", "btn") as HTMLButtonElement;
    repoSave.onclick = async () => {
      try {
        const b = await d.state.client.setGitHubRepo(
          d.state.board,
          repoIn.value.trim(),
        );
        d.state.boardInfo = b;
        d.renderConfig();
        await d.refreshAdmin(); // the admin view re-reads the binding
        d.flash("github repo binding updated (live)", false);
      } catch (e) {
        d.flash(describeError(e)); // the engine's refusal, verbatim
      }
    };
    am.appendChild(repoSave);
  }

  // Agent tokens: mint and revoke, the principal kind visible. The
  // engine's token laws apply unchanged (shared-token-only in mode A;
  // the per-board ownership ACL in mode B) — a refusal renders
  // verbatim. A minted token is printed ONCE, on screen, never stored.
  const tk = card("admin-sec-tokens", "Agent tokens",
    "mint and revoke — the engine's token laws apply (shared-token-only in mode A; the per-board ownership ACL in mode B); a minted token prints once, on screen, never stored", "tokens");
  const tokBox = d.el("div");
  tk.appendChild(tokBox);
  const renderTokens = async () => {
    try {
      d.state.tokens = (await d.state.client.listAgentTokens(d.state.board)).items || [];
    } catch (e) {
      tokBox.replaceChildren(
        d.el("div", "token list refused: " + describeError(e), "refused"),
        d.el("div", "next: switch to an operator token (sidebar — switch token)", "dim"),
      );
      return;
    }
    tokBox.replaceChildren();
    if (!d.state.tokens.length) {
      tokBox.appendChild(d.el("div", "no agents registered", "empty"));
      return;
    }
    thead(tokBox, ["agent", "kind", "token", "issued", ""], "agrid5");
    for (const t of d.state.tokens) {
      const row = d.el("div", null, "arow agrid5");
      row.appendChild(d.el("div", t.agent));
      row.appendChild(d.el("span", t.kind, "chip"));
      row.appendChild(t.has_token ? stat("token", "on") : stat("no token", "bad"));
      row.appendChild(d.el("div", t.has_token && t.issued_at ? t.issued_at.slice(0, 10) : "—", "dim"));
      const acts = d.el("div", null, "acts");
      if (t.has_token) {
        const rv = d.el("button", "revoke", "btn") as HTMLButtonElement;
        // Two-step arm (LIA-572): the native confirm() broke the page
        // language — first click arms, second click revokes, a 3s
        // timeout disarms.
        let armed = false;
        let timer = 0;
        rv.onclick = async () => {
          if (!armed) {
            armed = true;
            rv.textContent = "confirm revoke";
            timer = window.setTimeout(() => {
              armed = false;
              rv.textContent = "revoke";
            }, 3000);
            return;
          }
          window.clearTimeout(timer);
          try {
            await d.state.client.revokeAgentToken(t.agent, d.state.board);
            d.flash("revoked " + t.agent + "'s token", false);
            renderTokens();
          } catch (e) {
            d.flash(describeError(e));
            armed = false;
            rv.textContent = "revoke";
          }
        };
        acts.appendChild(rv);
      }
      row.appendChild(acts);
      tokBox.appendChild(row);
    }
  };
  await renderTokens();
  if (mySeq !== adminRenderSeq) return;
  const mint = d.el("div", null, "row");
  const nm = d.el("input") as HTMLInputElement;
  nm.placeholder = "agent name";
  nm.autocomplete = "off";
  const kindSel = d.el("select") as HTMLSelectElement;
  const kAgent = d.el("option", "agent (worker)") as HTMLOptionElement;
  kAgent.value = "agent";
  const kOp = d.el("option", "operator (human authority)") as HTMLOptionElement;
  kOp.value = "operator";
  kindSel.replaceChildren(kAgent, kOp);
  const mintBtn = d.el("button", "mint token", "btn") as HTMLButtonElement;
  mintBtn.onclick = async () => {
    const name = nm.value.trim();
    if (!name) {
      d.flash("mint: the agent name is required");
      return;
    }
    try {
      const res = await d.state.client.addAgentToken(name, kindSel.value, d.state.board);
      // The raw token, printed exactly once: shown for copying, never
      // persisted. It sits outside the section boxes, so no list
      // re-render can wipe it before the owner copies it.
      const once = d.el("div", null, "admin-once");
      once.appendChild(d.el("div", res.agent + " (" + res.kind + ") — copy the token now, it is shown once:", "att"));
      once.appendChild(d.el("div", res.token, "dim"));
      box.appendChild(once);
      nm.value = "";
      renderTokens();
      d.flash("token minted for " + res.agent, false);
    } catch (e) {
      d.flash(describeError(e));
    }
  };
  mint.replaceChildren(nm, kindSel, mintBtn);
  tk.appendChild(mint);

  // The mode-B account surface: create / revoke / delete. Shared-token
  // only (the operator's bootstrap surface) — a refusal renders
  // verbatim. A minted account token is printed once, on screen.
  const ac = card("admin-sec-accounts", "Accounts",
    "the mode-B account surface — shared-token only (the operator's bootstrap); refusals render verbatim; a minted account token prints once, on screen", "accounts");
  const accBox = d.el("div");
  ac.appendChild(accBox);
  const renderAccounts = async () => {
    try {
      d.state.accounts = (await d.state.client.listAccounts()).items || [];
    } catch (e) {
      accBox.replaceChildren(
        d.el("div", "account list refused: " + describeError(e), "refused"),
        d.el("div", "next: switch to an operator token (sidebar — switch token)", "dim"),
      );
      return;
    }
    accBox.replaceChildren();
    if (!d.state.accounts.length) {
      accBox.appendChild(d.el("div", "no accounts", "empty"));
      return;
    }
    thead(accBox, ["account", "token", "owns", ""], "agrid4");
    for (const a of d.state.accounts) {
      const row = d.el("div", null, "arow agrid4");
      row.appendChild(d.el("div", a.name));
      row.appendChild(a.has_token ? stat("token", "on") : stat("no token", "bad"));
      row.appendChild(d.el("div", a.boards.length ? "owns " + a.boards.join(", ") : "—", "dim"));
      const acts = d.el("div", null, "acts");
      if (a.has_token) {
        const rv = d.el("button", "revoke token", "btn") as HTMLButtonElement;
        // Two-step arm (LIA-572): the native confirm() broke the page
        // language — first click arms, second click revokes, a 3s
        // timeout disarms.
        let armed = false;
        let timer = 0;
        rv.onclick = async () => {
          if (!armed) {
            armed = true;
            rv.textContent = "confirm revoke";
            timer = window.setTimeout(() => {
              armed = false;
              rv.textContent = "revoke token";
            }, 3000);
            return;
          }
          window.clearTimeout(timer);
          try {
            await d.state.client.revokeAccountToken(a.name);
            d.flash("revoked " + a.name + "'s account token", false);
            renderAccounts();
          } catch (e) {
            d.flash(describeError(e));
            armed = false;
            rv.textContent = "revoke token";
          }
        };
        acts.appendChild(rv);
      }
      const del = d.el("button", "delete", "btn") as HTMLButtonElement;
      del.onclick = () => confirmAccountDelete(d, row, a, () => renderAccounts());
      acts.appendChild(del);
      row.appendChild(acts);
      accBox.appendChild(row);
    }
  };
  await renderAccounts();
  if (mySeq !== adminRenderSeq) return;
  const accMint = d.el("div", null, "row");
  const accName = d.el("input") as HTMLInputElement;
  accName.placeholder = "account name";
  accName.autocomplete = "off";
  const accBtn = d.el("button", "create account", "btn") as HTMLButtonElement;
  accBtn.onclick = async () => {
    const name = accName.value.trim();
    if (!name) {
      d.flash("create: the account name is required");
      return;
    }
    try {
      const res = await d.state.client.createAccount(name);
      // The raw token, printed exactly once: shown for copying, never
      // persisted (outside the section boxes, so a list re-render
      // cannot wipe it).
      const once = d.el("div", null, "admin-once");
      once.appendChild(d.el("div", res.name + " — copy the token now, it is shown once:", "att"));
      once.appendChild(d.el("div", res.token, "dim"));
      box.appendChild(once);
      accName.value = "";
      renderAccounts();
      d.flash("account created: " + res.name, false);
    } catch (e) {
      d.flash(describeError(e));
    }
  };
  accMint.replaceChildren(accName, accBtn);
  ac.appendChild(accMint);

  // The board operations (M13, LIA-392): the board-delete control,
  // inside the page — the page is the single admin entry point (the
  // nav tab). It sits in the DANGER card: the destructive verb is
  // visually separated from the routine operations. The deployment
  // read above is the gate: an agent-class viewer never gets past it,
  // so the destructive verb is operator-only by construction. A page
  // re-render wipes the section (the box is rebuilt from scratch), so
  // no stray control outlives it.
  const dg = card("admin-sec-danger", "Board operations",
    "destructive — the engine's D5 gate is the referee; a live board without force comes back as the canonical CONFLICT, rendered verbatim", "danger", true);
  const delBoard = d.el("button", "delete board", "btn danger") as HTMLButtonElement;
  delBoard.type = "button";
  delBoard.title = "delete this board (type the key to confirm)";
  delBoard.onclick = () => openBoardDelete(d);
  dg.appendChild(delBoard);
}

// The account delete, behind a type-the-name confirm (the destructive
// verb; the engine still refuses an account that owns boards with the
// canonical CONFLICT, rendered verbatim). The row re-renders on cancel
// or a landed delete. The confirm form wraps in .confwrap so it spans
// the table row's grid columns (LIA-926).
function confirmAccountDelete(d: AdminDeps, row: HTMLElement, a: AccountRow, rerender: () => void) {
  row.replaceChildren();
  const wrap = d.el("div", null, "confwrap");
  wrap.appendChild(
    d.el("span", "delete " + a.name + "? type the account name to confirm", "dim"),
  );
  const inp = d.el("input") as HTMLInputElement;
  inp.type = "text";
  inp.placeholder = a.name;
  inp.spellcheck = false;
  wrap.appendChild(inp);
  const go = d.el("button", "delete", "btn") as HTMLButtonElement;
  go.onclick = async () => {
    if (inp.value.trim() !== a.name) {
      d.flash("type the exact account name to confirm");
      return;
    }
    go.disabled = true;
    try {
      await d.state.client.deleteAccount(a.name);
    } catch (e) {
      d.flash(describeError(e)); // e.g. the CONFLICT while it owns boards
      go.disabled = false;
      return;
    }
    d.flash("deleted account " + a.name, false);
    rerender();
  };
  wrap.appendChild(go);
  const cancel = d.el("button", "cancel", "btn") as HTMLButtonElement;
  cancel.onclick = () => rerender();
  wrap.appendChild(cancel);
  row.appendChild(wrap);
  inp.focus();
}

// openBoardDelete — the board-delete form (M13, LIA-392): the board
// key typed to confirm (the destructive verb) plus the explicit force
// checkbox (delete despite live non-terminal work). The engine's D5
// gate is the referee — a live board without force comes back as the
// canonical CONFLICT, rendered verbatim. A 204 re-reads the board
// list: the deleted key disappears from the selector, and the page
// falls back to the first remaining board.
function openBoardDelete(d: AdminDeps) {
  const board = d.state.board;
  if (!board) return;
  const b = d.state.boards.find((x) => x.key === board);
  d.openOverlay("delete board · " + board);
  const body = d.$("overlay-body");
  const form = d.el("form");
  form.appendChild(d.el("div", b && b.name ? b.name + " (" + board + ")" : board));
  form.appendChild(d.el("div", "type the board key to confirm:", "dim"));
  const inp = d.el("input") as HTMLInputElement;
  inp.type = "text";
  inp.placeholder = board;
  inp.maxLength = 100;
  form.appendChild(inp);
  const frow = d.el("div", null, "moverow");
  const fcb = d.el("input") as HTMLInputElement;
  fcb.type = "checkbox";
  const flabel = d.el("label", "force — delete despite live non-terminal work", "dim");
  flabel.prepend(fcb);
  frow.appendChild(flabel);
  form.appendChild(frow);
  const go = d.el("button", "delete board", "btn") as HTMLButtonElement;
  go.type = "submit";
  form.appendChild(go);
  form.onsubmit = async (ev) => {
    ev.preventDefault();
    if (inp.value.trim() !== board) {
      d.flash("type the exact board key to confirm");
      return;
    }
    go.disabled = true;
    try {
      await d.state.client.deleteBoard(board, fcb.checked);
    } catch (e) {
      d.flash(describeError(e)); // the engine's CONFLICT, verbatim
      go.disabled = false;
      return;
    }
    d.closeOverlay();
    d.flash("board " + board + " deleted", false);
    // The board is gone: force the re-select (the deleted key is not
    // in the fresh list) and refresh the whole page scope, like a
    // selector change.
    d.state.board = "";
    await d.loadBoards();
    d.restartFeed();
    d.refreshTasks();
    d.refreshWho();
    d.refreshRoster();
    renderAdmin(d);
    d.probeAsk();
  };
  body.appendChild(form);
}

// --- the structured workflow editor (LIA-940) ----------------------------
//
// One draft object, two views (the settings form and the collapsible
// raw JSON view), one save path — the LIA-569 one-editor law. Every
// control is offered to every viewer; the engine is the referee: a
// WORKFLOW_INVALID or FORBIDDEN refusal renders verbatim, and there is
// no client-side class branching. The pure helpers carry the editor's
// logic (pinned in tests/admin-workflow.test.ts against the emitted
// dist); buildWorkflowEditor is the DOM assembly.

// The closed role vocabulary (model.go ValidateWorkflow): the
// single-slot roles (start/ready/active/review/blocked) appear at most
// once; end is multi-slot.
export const WF_ROLES = ["start", "ready", "active", "review", "end", "blocked"];

// The closed auto-merge proof vocabulary: the first entry is the
// engine default (the field absent); the select offers exactly these
// three and nothing else.
export const WF_PROOF_OPTIONS: Array<[string, string]> = [
  ["", "default (bar)"],
  ["bar", "bar"],
  ["relaxed", "relaxed"],
];

// The per-board auto-merge posture (LIA-968): tri-state — inherit (the
// field absent, the server posture decides byte-for-byte), explicit on
// (equivalent to inherit — the server posture is the perimeter), and
// explicit off (this board refuses every row at the board-off gate).
// The select offers exactly these three and nothing else.
export const WF_ENABLED_OPTIONS: Array<[string, string]> = [
  ["", "inherit (server posture)"],
  ["true", "on (explicit)"],
  ["false", "off (this board only)"],
];

// The engine's attention defaults (internal/logic/attention.go): shown
// as an absent field's placeholder, never written to the wire.
export const WF_ATTENTION_DEFAULTS: Record<string, number> = {
  active_stale_min: 240,
  blocked_stale_min: 720,
  review_stale_min: 720,
  review_unclaimed_min: 120,
};

// wfClone — the draft's deep copy (the JSON round-trip also drops
// undefined values, matching the wire shape).
export function wfClone(w: Workflow): Workflow {
  return JSON.parse(JSON.stringify(w)) as Workflow;
}

// setWfNum — one numeric form field's raw text onto a draft object,
// the LIA-390 law: empty = clear-to-default = the key is OMITTED from
// the wire; a whole number is written as-is. The engine stays the
// referee for the engine's ranges — an out-of-range value is sent and
// its refusal renders verbatim. Anything else (not a number, not a
// whole number when required) yields a warning and leaves the key
// unset — the engine never sees type garbage. Mutates obj in place;
// returns the warning (or null).
export function setWfNum(obj: Record<string, unknown>, key: string, raw: string, whole = true): string | null {
  const t = raw.trim();
  if (t === "") {
    delete obj[key];
    return null;
  }
  const n = Number(t);
  if (!Number.isFinite(n)) {
    delete obj[key];
    return key + ": not a number — left unset";
  }
  if (whole && !Number.isInteger(n)) {
    delete obj[key];
    return key + ": must be a whole number — left unset";
  }
  obj[key] = n;
  return null;
}

// wfInUseCounts — live rows per status key. The ValidateWorkflowChange
// law reads on it: a status with rows must survive with the same role,
// so the editor locks the role select of an in-use status and shows
// the reason (a pre-warn; the engine's refusal still renders verbatim
// if the lock is bypassed through the JSON view).
export function wfInUseCounts(tasks: Array<{ status: string }>): Record<string, number> {
  const out: Record<string, number> = {};
  for (const t of tasks) out[t.status] = (out[t.status] ?? 0) + 1;
  return out;
}

// wfAddStatus — append a status row (the engine allows additions). The
// key is generated unique; end is the default role (multi-slot, never
// colliding with a single-slot role). Returns the new row.
export function wfAddStatus(draft: Workflow): Status {
  const keys = new Set((draft.statuses ?? []).map((s) => s.key));
  let n = 1;
  while (keys.has("status_" + n)) n++;
  const st: Status = { key: "status_" + n, label: "New status", role: "end" };
  draft.statuses = [...(draft.statuses ?? []), st];
  return st;
}

// wfMoveStatus — move a status row up/down (the accessible reorder
// path; drag arrives with the builder row). Out of bounds: a no-op.
export function wfMoveStatus(draft: Workflow, index: number, dir: number): boolean {
  const sts = draft.statuses ?? [];
  const j = index + dir;
  if (index < 0 || index >= sts.length || j < 0 || j >= sts.length) return false;
  const next = sts.slice();
  const tmp = next[index];
  next[index] = next[j];
  next[j] = tmp;
  draft.statuses = next;
  return true;
}

// wfMoveStatusTo — the drag-reorder move (LIA-941): lift the status at
// `from` and drop it at `to`. Same-law guard as wfMoveStatus: out of
// bounds or a no-op drop returns false and touches nothing.
export function wfMoveStatusTo(draft: Workflow, from: number, to: number): boolean {
  const sts = draft.statuses ?? [];
  if (from < 0 || from >= sts.length || to < 0 || to >= sts.length || from === to) return false;
  const next = sts.slice();
  const [st] = next.splice(from, 1);
  next.splice(to, 0, st);
  draft.statuses = next;
  return true;
}

// wfSensitiveAdd — one path onto the draft's sensitive list. The list
// is one law with two readers (the review routing and the auto-merge
// gate both read it): trim, refuse empty and duplicates. Returns the
// warning (or null).
export function wfSensitiveAdd(draft: Workflow, raw: string): string | null {
  const p = raw.trim();
  if (p === "") return "empty path — nothing added";
  if (!draft.review.sensitive_paths) draft.review.sensitive_paths = [];
  if (draft.review.sensitive_paths.includes(p)) return p + " is already on the list";
  draft.review.sensitive_paths.push(p);
  return null;
}

// wfSensitiveRemove — the path at index off the list. An emptied list
// is dropped from the wire (absent = the engine's built-in list).
export function wfSensitiveRemove(draft: Workflow, index: number): boolean {
  const list = draft.review.sensitive_paths;
  if (!list || index < 0 || index >= list.length) return false;
  list.splice(index, 1);
  if (list.length === 0) delete draft.review.sensitive_paths;
  return true;
}

// --- the routing rule table (R2, LIA-943) --------------------------------
// The wire condition is the engine's string form ("label:x", "sensitive",
// "diff_over:20"); the editor splits it into kind + argument for the two
// controls. ParseReviewCondition (model.go) is the law mirrored here: a
// new condition is a new pinned law — the table is configuration, not an
// expression language.

export const WF_CONDITION_KINDS: Array<{ kind: string; arg: "none" | "text" | "count"; label: string }> = [
  { kind: "label", arg: "text", label: "label: <name>" },
  { kind: "sensitive", arg: "none", label: "sensitive" },
  { kind: "touches", arg: "text", label: "touches: <path>" },
  { kind: "touches_core", arg: "text", label: "touches_core: <path>" },
  { kind: "diff_over", arg: "count", label: "diff_over: <files>" },
  { kind: "multi_author", arg: "none", label: "multi_author" },
  { kind: "owner-named", arg: "none", label: "owner-named" },
  { kind: "default", arg: "none", label: "default (fallthrough — pinned last)" },
];

// wfRuleCondition — split one wire condition into kind + argument.
// known=false covers everything the engine's parser refuses: an unknown
// kind, an empty argument on a required-argument kind, and diff_over:0
// (the parser refuses zero — every diff is over zero). Bare "diff_over"
// (the board's auto-merge bound, no argument) is known.
export function wfRuleCondition(ifStr: string): { kind: string; arg: string; known: boolean } {
  // The parser's order: the bare kinds first (diff_over bare = the
  // board's auto-merge bound — valid with no argument), then the
  // prefixed kinds.
  if (ifStr === "diff_over") return { kind: "diff_over", arg: "", known: true };
  for (const k of WF_CONDITION_KINDS) {
    if (k.arg === "none" && ifStr === k.kind) return { kind: k.kind, arg: "", known: true };
  }
  const i = ifStr.indexOf(":");
  if (i > 0) {
    const kind = ifStr.slice(0, i);
    const arg = ifStr.slice(i + 1);
    const meta = WF_CONDITION_KINDS.find((k) => k.kind === kind && k.arg !== "none");
    if (meta) {
      const ok = kind === "diff_over" ? arg !== "" && /^[0-9]+$/.test(arg) && parseInt(arg, 10) > 0 : arg !== "";
      return { kind, arg, known: ok };
    }
  }
  return { kind: ifStr, arg: "", known: false };
}

// wfRuleSetCondition — rebuild the wire condition from kind + argument.
// A required-argument kind with an empty argument writes the invalid
// wire form on purpose ("label:"): the engine is the referee, the
// refusal renders verbatim, and wfRangeWarnings pre-points at it.
// diff_over with an empty argument is the bare form (the board bound).
export function wfRuleSetCondition(rule: { if: string; class: string }, kind: string, arg: string): void {
  const meta = WF_CONDITION_KINDS.find((k) => k.kind === kind);
  if (!meta || meta.arg === "none") {
    rule.if = kind;
    return;
  }
  if (kind === "diff_over" && arg.trim() === "") {
    rule.if = "diff_over";
    return;
  }
  rule.if = kind + ":" + arg;
}

// wfRoutingAdd — append a rule row. The new row is valid on arrival
// (sensitive/none, no argument needed) and lands BEFORE the default
// entry when one exists — default-last is the law.
export function wfRoutingAdd(draft: Workflow): void {
  const rules = draft.review.routing ?? (draft.review.routing = []);
  const rule = { if: "sensitive", class: "none" };
  const di = rules.findIndex((r) => r.if === "default");
  if (di >= 0) rules.splice(di, 0, rule);
  else rules.push(rule);
}

// wfRoutingRemove — the rule at index off the table. An emptied table
// is dropped from the wire (absent = no computed class, the pre-R2 law).
export function wfRoutingRemove(draft: Workflow, index: number): boolean {
  const rules = draft.review.routing;
  if (!rules || index < 0 || index >= rules.length) return false;
  rules.splice(index, 1);
  if (rules.length === 0) delete draft.review.routing;
  return true;
}

// wfRoutingMove — swap rows; first match wins, so order is the law.
// The default entry is pinned LAST (engine law): a default earlier in
// the table would shadow every rule after it. Returns false when the
// move would violate the pin — the buttons disable, and the engine
// refuses a bypassed table verbatim.
export function wfRoutingMove(draft: Workflow, index: number, dir: number): boolean {
  const rules = draft.review.routing;
  if (!rules) return false;
  const j = index + dir;
  if (index < 0 || index >= rules.length || j < 0 || j >= rules.length) return false;
  if (rules[index].if === "default" || rules[j].if === "default") return false;
  const tmp = rules[index];
  rules[index] = rules[j];
  rules[j] = tmp;
  return true;
}

// wfTidy — drop sub-objects the form left empty, so the wire carries
// only what the operator set (the engine reads absent = the default).
// Returns the same draft.
export function wfTidy(draft: Workflow): Workflow {
  if (draft.attention && Object.keys(draft.attention).length === 0) delete draft.attention;
  if (draft.auto_merge && Object.keys(draft.auto_merge).length === 0) delete draft.auto_merge;
  return draft;
}

// wfRangeWarnings — the client-side pre-validation: advisory warnings
// mirroring the engine's bounds (model.go ValidateWorkflow). The
// engine stays the referee — these only point at likely trouble
// before the round-trip; nothing is blocked. A cleared ttl_min warns
// because the engine has no absent-default for it (the omission law
// still holds — the wire carries no key, the engine refuses, the
// refusal renders verbatim).
export function wfRangeWarnings(draft: Workflow): string[] {
  const out: string[] = [];
  const check = (name: string, v: number | undefined, lo: number | undefined, hi: number | undefined) => {
    if (v === undefined) return;
    if ((lo !== undefined && v < lo) || (hi !== undefined && v > hi)) {
      out.push(name + ": " + v + " outside " + (lo ?? "any") + ".." + (hi ?? "any") + " — the engine may refuse");
    }
  };
  const att = draft.attention;
  if (draft.claim?.ttl_min === undefined) {
    out.push("claim ttl_min is required (1..1440) — clearing it will be refused");
  }
  check("claim ttl_min", draft.claim?.ttl_min, 1, 1440);
  check("claim max_held", draft.claim?.max_held, 0, 100); // absent/0 = the engine default 1
  check("claim max_attempts", draft.claim?.max_attempts, 0, undefined);
  check("attention active_stale_min", att?.active_stale_min, 1, 525600);
  check("attention blocked_stale_min", att?.blocked_stale_min, 1, 525600);
  check("attention review_stale_min", att?.review_stale_min, 1, 525600);
  check("attention review_unclaimed_min", att?.review_unclaimed_min, 1, 525600);
  const rsd = att?.reviewer_stale_days;
  if (rsd !== undefined && rsd !== 0 && (rsd < 1 || rsd > 365)) {
    out.push("attention reviewer_stale_days: " + rsd + " outside 0 or 1..365 — the engine may refuse");
  }
  check("attention cost_bound", att?.cost_bound, 0, 1e9);
  // The routing table (R2): closed vocabulary, class closed set,
  // default pinned last (first match wins). A JSON edit can break any
  // of these; the engine refuses, the warnings point first.
  const routing = draft.review.routing ?? [];
  let defaults = 0;
  routing.forEach((r, i) => {
    const c = wfRuleCondition(r.if);
    if (!c.known) {
      out.push("review.routing[" + i + "]: condition \"" + r.if + "\" is not a named condition of the closed vocabulary — the engine will refuse");
    }
    if (r.if === "default") {
      defaults++;
      if (i !== routing.length - 1) {
        out.push("review.routing: the default entry must be last (first match wins) — the engine will refuse");
      }
    }
    if (r.class !== "none" && r.class !== "agent" && r.class !== "human") {
      out.push("review.routing[" + i + "]: class \"" + r.class + "\" must be \"none\", \"agent\" or \"human\" — the engine will refuse");
    }
  });
  if (defaults > 1) {
    out.push("review.routing: at most one default entry — the engine will refuse");
  }
  // Status-level structure the form keeps, but a JSON edit can break.
  const seen = new Set<string>();
  for (const s of draft.statuses ?? []) {
    if (s.role !== "end" && seen.has(s.role)) {
      out.push("duplicate single-slot role " + s.role + " — the engine will refuse");
    }
    seen.add(s.role);
    if (s.role !== "end" && (s.requires_note || s.requires_artifact)) {
      out.push("status " + s.key + ": requires_note/requires_artifact only allowed on end-role — the engine will refuse");
    }
  }
  return out;
}

// wfJsonText — the draft as the JSON view's text.
export function wfJsonText(draft: Workflow): string {
  return JSON.stringify(draft, null, 2);
}

// wfParseJson — the JSON view's text back onto a draft. A shape check
// (statuses array, claim object, review object) guards the form
// controls; the engine remains the referee for the law. Never throws.
export function wfParseJson(text: string): { ok: true; draft: Workflow } | { ok: false; error: string } {
  let value: unknown;
  try {
    value = JSON.parse(text);
  } catch (e) {
    return { ok: false, error: "not valid JSON — " + (e instanceof Error ? e.message : String(e)) };
  }
  if (value === null || typeof value !== "object" || Array.isArray(value)) {
    return { ok: false, error: "not a workflow object" };
  }
  const v = value as Record<string, unknown>;
  if (!Array.isArray(v.statuses)) return { ok: false, error: "statuses must be an array" };
  if (v.claim === null || typeof v.claim !== "object") return { ok: false, error: "claim must be an object" };
  if (v.review === null || typeof v.review !== "object") return { ok: false, error: "review must be an object" };
  return { ok: true, draft: value as Workflow };
}

// --- the pre-save diff preview (LIA-942) ---------------------------------
//
// The workflow route replaces the whole document: the draft lands as
// the board's ENTIRE workflow. The diff previews what the next save
// carries — grouped by section, rendered above the save controls. It is
// visibility, not a gate: the engine is the referee and the save path
// never reads the diff. Pure helpers (pinned in tests/admin-wfdiff.test.ts
// against the emitted dist); the editor's renderDiff is the DOM assembly.

// One changed field: the field name and its old/new values. undefined
// renders as "(absent)" — the wire distinction (key omitted vs key
// present) is part of what a whole-replace carries, so it is named.
export interface WfFieldChange {
  field: string;
  from: unknown;
  to: unknown;
}

// One status's entry in the diff: added / removed wholesale (the row's
// role travels with it), or changed field by field (label, role, the
// end-role flags requires_note/requires_artifact, the gate).
export interface WfStatusChange {
  kind: "added" | "removed" | "changed";
  key: string;
  role?: string; // added/removed: the row's role
  changes: WfFieldChange[]; // changed only
}

export interface WfDiff {
  statuses: WfStatusChange[];
  order: WfFieldChange | null; // the key sequence changed (same set, new order)
  claim: WfFieldChange[];
  attention: WfFieldChange[];
  gated_by: WfFieldChange | null;
  routing: { from: number; to: number } | null; // rule counts, when the table differs
  sensitive_added: string[];
  sensitive_removed: string[];
  auto_merge: WfFieldChange[];
  other: WfFieldChange[]; // top-level keys differing outside the named sections (a raw-JSON edit)
}

// fmtWfVal — one diff value as text. The page's boolean vocabulary
// (on/off); absent is named, never blank — the blank/new ambiguity is
// exactly what a pre-save preview must not have.
export function fmtWfVal(v: unknown): string {
  if (v === undefined) return "(absent)";
  if (v === null) return "null";
  if (typeof v === "boolean") return v ? "on" : "off";
  if (typeof v === "string") return v === "" ? '""' : v;
  if (typeof v === "number") return String(v);
  return JSON.stringify(v);
}

// wfValKey — the comparison key of one value: absent is its own key
// (JSON.stringify(undefined) is the value undefined, not a string), so
// a missing key and an explicit undefined compare equal while both
// differ from any present value.
function wfValKey(v: unknown): string {
  return v === undefined ? "\u0001absent" : JSON.stringify(v);
}

// wfObjChanges — the changed keys of one sub-object (claim, attention,
// auto_merge), the known fields first in the given order, then any extra
// key either side carries (the raw-JSON view can add one; the preview
// must not go blind to it).
function wfObjChanges(
  baseObj: Record<string, unknown> | undefined,
  draftObj: Record<string, unknown> | undefined,
  order: string[],
): WfFieldChange[] {
  const out: WfFieldChange[] = [];
  const keys = order.slice();
  for (const k of Object.keys({ ...(baseObj ?? {}), ...(draftObj ?? {}) })) {
    if (!keys.includes(k)) keys.push(k);
  }
  for (const k of keys) {
    const from = baseObj?.[k];
    const to = draftObj?.[k];
    if (wfValKey(from) !== wfValKey(to)) out.push({ field: k, from, to });
  }
  return out;
}

const WF_CLAIM_FIELDS = ["from", "to", "ttl_min", "max_held", "max_attempts"];
const WF_ATTENTION_FIELDS = [
  "active_stale_min",
  "blocked_stale_min",
  "review_stale_min",
  "review_unclaimed_min",
  "reviewer_stale_days",
  "due_overdue",
  "cost_bound",
];
const WF_AUTO_MERGE_FIELDS = ["proof", "enabled"];

// wfDiff — the draft against the loaded workflow, every category the
// whole-replace carries: statuses added/removed (by key), role changes,
// the end-role flag changes (requires_note/requires_artifact/gate), the
// reorder, the claim + attention + gated_by + proof conf diffs, the
// sensitive-paths added/removed, the routing table's shape, and any
// other top-level change. Pure: no DOM, no engine, no clock.
export function wfDiff(base: Workflow, draft: Workflow): WfDiff {
  const diff: WfDiff = {
    statuses: [],
    order: null,
    claim: [],
    attention: [],
    gated_by: null,
    routing: null,
    sensitive_added: [],
    sensitive_removed: [],
    auto_merge: [],
    other: [],
  };

  // --- statuses: matched by key ---------------------------------------
  const baseSt = new Map((base.statuses ?? []).map((s) => [s.key, s]));
  const draftSt = new Map((draft.statuses ?? []).map((s) => [s.key, s]));
  for (const [key, s] of draftSt) {
    const old = baseSt.get(key);
    if (!old) {
      diff.statuses.push({ kind: "added", key, role: s.role, changes: [] });
      continue;
    }
    const changes: WfFieldChange[] = [];
    const add = (field: string, from: unknown, to: unknown) => {
      if (wfValKey(from) !== wfValKey(to)) changes.push({ field, from, to });
    };
    add("label", old.label, s.label);
    add("role", old.role, s.role);
    add("requires_note", old.requires_note, s.requires_note);
    add("requires_artifact", old.requires_artifact, s.requires_artifact);
    // The gate: absent and null both mean "ungated" — normalized so the
    // preview reports the gate's presence/content, never a null-vs-missing
    // artifact.
    add("gate", old.gate ?? null, s.gate ?? null);
    if (changes.length) diff.statuses.push({ kind: "changed", key, changes });
  }
  for (const [key, s] of baseSt) {
    if (!draftSt.has(key)) diff.statuses.push({ kind: "removed", key, role: s.role, changes: [] });
  }
  // The order: the same key set in a different sequence — what the up/down
  // buttons (and the builder's drag) carry. With adds/removes the sequence
  // change is derivative of the rows already named; no separate line.
  const baseKeys = (base.statuses ?? []).map((s) => s.key);
  const draftKeys = (draft.statuses ?? []).map((s) => s.key);
  if (
    baseKeys.length === draftKeys.length &&
    !diff.statuses.some((s) => s.kind !== "changed") &&
    baseKeys.some((k, i) => k !== draftKeys[i])
  ) {
    diff.order = { field: "order", from: baseKeys.join(", "), to: draftKeys.join(", ") };
  }

  // --- the conf objects --------------------------------------------------
  diff.claim = wfObjChanges(
    base.claim as unknown as Record<string, unknown> | undefined,
    draft.claim as unknown as Record<string, unknown> | undefined,
    WF_CLAIM_FIELDS,
  );
  diff.attention = wfObjChanges(
    base.attention as unknown as Record<string, unknown> | undefined,
    draft.attention as unknown as Record<string, unknown> | undefined,
    WF_ATTENTION_FIELDS,
  );
  diff.auto_merge = wfObjChanges(
    base.auto_merge as unknown as Record<string, unknown> | undefined,
    draft.auto_merge as unknown as Record<string, unknown> | undefined,
    WF_AUTO_MERGE_FIELDS,
  );

  // --- review: the gate, the routing table's shape, the sensitive paths --
  const baseReview = base.review as unknown as Record<string, unknown> | undefined;
  const draftReview = draft.review as unknown as Record<string, unknown> | undefined;
  if (wfValKey(baseReview?.gated_by) !== wfValKey(draftReview?.gated_by)) {
    diff.gated_by = { field: "gated_by", from: baseReview?.gated_by, to: draftReview?.gated_by };
  }
  const baseRouting = base.review?.routing;
  const draftRouting = draft.review?.routing;
  if (wfValKey(baseRouting) !== wfValKey(draftRouting)) {
    diff.routing = { from: (baseRouting ?? []).length, to: (draftRouting ?? []).length };
  }
  const baseSens = base.review?.sensitive_paths ?? [];
  const draftSens = draft.review?.sensitive_paths ?? [];
  const baseSensSet = new Set(baseSens);
  const draftSensSet = new Set(draftSens);
  diff.sensitive_added = draftSens.filter((p) => !baseSensSet.has(p));
  diff.sensitive_removed = baseSens.filter((p) => !draftSensSet.has(p));

  // --- the named sections cover the known top level; anything else is
  // named too (a raw-JSON edit must not go unseen).
  const known = new Set(["statuses", "claim", "review", "attention", "auto_merge"]);
  for (const k of new Set([...Object.keys(base ?? {}), ...Object.keys(draft ?? {})])) {
    if (known.has(k)) continue;
    const from = (base as unknown as Record<string, unknown> | undefined)?.[k];
    const to = (draft as unknown as Record<string, unknown> | undefined)?.[k];
    if (wfValKey(from) !== wfValKey(to)) diff.other.push({ field: k, from, to });
  }

  return diff;
}

// wfDiffCount — the preview's headline number: every row the render would
// show (status rows, field rows, the order line, the gate, the routing
// line, each sensitive path, each other key).
export function wfDiffCount(d: WfDiff): number {
  return (
    d.statuses.length +
    d.claim.length +
    d.attention.length +
    d.auto_merge.length +
    d.other.length +
    (d.order ? 1 : 0) +
    (d.gated_by ? 1 : 0) +
    (d.routing ? 1 : 0) +
    d.sensitive_added.length +
    d.sensitive_removed.length
  );
}

// The settle-save timer (LIA-940): module-scope so a newer render
// cancels a pending save of an older draft. The save also checks its
// card's isConnected — renderAdmin replaces the section, which
// disconnects the old editor.
let wfSettleTimer: number | undefined;

// buildWorkflowEditor — fills the Workflow card with the structured
// editor (LIA-940): the settings rows, the status table, the
// sensitive-path tags, the save ergonomics, and the collapsible raw
// JSON view — one draft object behind all of them (the LIA-569
// one-editor law). The engine is the referee — every refusal renders
// verbatim; no client-side class branching.
export function buildWorkflowEditor(d: AdminDeps, cardEl: HTMLElement) {
  const loaded = d.state.workflow;
  if (loaded) {
    mountWorkflowEditor(d, cardEl, loaded);
    return;
  }
  // The boot race (LIA-858 era): renderAdmin can run before refreshTasks
  // has populated state.workflow (the raw-JSON card used to pre-fill
  // {} in that window). The editor loads the board read itself; a card
  // a newer render replaced (isConnected false) discards the result.
  const hint = d.el("div", "loading workflow…", "dim");
  cardEl.appendChild(hint);
  d.state.client
    .getBoard(d.state.board)
    .then((b) => {
      if (!cardEl.isConnected) return;
      hint.remove();
      if (!b.workflow) {
        cardEl.appendChild(d.el("div", "workflow unavailable — the board read carries none", "empty"));
        return;
      }
      d.state.workflow = b.workflow;
      d.state.boardInfo = b;
      const remount = mountWorkflowEditor(d, cardEl, b.workflow);
      // refreshTasks populates state.tasks — the in-use lock's source;
      // when it lands, re-render the status rows so the locks are true.
      d.refreshTasks().then(() => {
        if (cardEl.isConnected) remount();
      });
    })
    .catch((e) => {
      if (!cardEl.isConnected) return;
      hint.remove();
      cardEl.appendChild(d.el("div", "workflow read refused: " + describeError(e), "refused"));
    });
}

// mountWorkflowEditor — the editor over a loaded workflow. Returns a
// remount hook (the status rows re-render from the draft, so a later
// state.tasks refresh recomputes the in-use locks without losing
// unsaved edits).
function mountWorkflowEditor(d: AdminDeps, cardEl: HTMLElement, loaded: Workflow): () => void {
  window.clearTimeout(wfSettleTimer);
  wfSettleTimer = undefined;

  let draft = wfClone(loaded);
  let savedText = wfJsonText(draft); // the revert snapshot: the last saved state
  let lastWarn: string | null = null;
  const syncs: Array<() => void> = []; // re-populate every form control from the draft

  // --- the status line + advisory warnings ------------------------------
  const statusLine = d.el("div", "no changes yet", "dim");
  const warnBox = d.el("div", null, "confwrap");
  const setStatus = (text: string, cls: string) => {
    statusLine.className = cls;
    statusLine.textContent = text;
  };
  function renderWarnings() {
    warnBox.replaceChildren();
    const list = wfRangeWarnings(draft);
    if (lastWarn) list.unshift(lastWarn);
    for (const w of list) warnBox.appendChild(d.el("span", w, "chip stat warn"));
  }

  const isDirty = () => wfJsonText(draft) !== savedText;

  // --- the pre-save diff preview (LIA-942) --------------------------------
  // The whole-replace workflow write's impact, rendered above the save
  // controls.
  // The baseline is the last loaded/saved workflow: every draft edit
  // re-renders the preview, a landed save re-baselines it, revert walks
  // back to the baseline. Visibility only — the save path never reads
  // the diff; the engine is the referee.
  let base = wfClone(loaded);
  const diffBox = d.el("div", null, "wf-diff");
  function renderDiff() {
    diffBox.replaceChildren();
    const diff = wfDiff(base, draft);
    const count = wfDiffCount(diff);
    if (count === 0) {
      diffBox.appendChild(
        d.el("span", "no changes against the loaded workflow — a save would rewrite the same document", "dim"),
      );
      return;
    }
    diffBox.appendChild(
      d.el(
        "div",
        count + (count === 1 ? " change" : " changes") +
          " pending — the save replaces the whole workflow with this draft",
        "wf-d-head",
      ),
    );
    const sec = (name: string) => diffBox.appendChild(d.el("div", name, "wf-d-sec"));
    const fieldRow = (key: string | null, c: WfFieldChange) => {
      const r = d.el("div", null, "wf-d-row");
      if (key !== null) r.appendChild(d.el("span", key, "wf-d-key"));
      r.appendChild(d.el("span", c.field, "wf-d-field"));
      r.appendChild(d.el("span", fmtWfVal(c.from), "wf-d-old"));
      r.appendChild(d.el("span", "→", "wf-d-arrow"));
      r.appendChild(d.el("span", fmtWfVal(c.to), "wf-d-new"));
      diffBox.appendChild(r);
    };
    const signRow = (sign: string, signCls: string, key: string, tail: string, tailCls: string) => {
      const r = d.el("div", null, "wf-d-row");
      r.appendChild(d.el("span", sign, "wf-d-sign " + signCls));
      r.appendChild(d.el("span", key, "wf-d-key"));
      r.appendChild(d.el("span", tail, tailCls));
      diffBox.appendChild(r);
    };

    // Statuses: the rows added/removed wholesale, then each changed
    // status's fields (label, role, the end-role flags, the gate), then
    // the reorder line.
    if (diff.statuses.length || diff.order) {
      sec("Statuses");
      for (const s of diff.statuses) {
        if (s.kind === "added") {
          signRow("+", "wf-d-add", s.key, "(" + (s.role ?? "?") + ")", "wf-d-dim");
        } else if (s.kind === "removed") {
          signRow("−", "wf-d-del", s.key, "(" + (s.role ?? "?") + ")", "wf-d-dim");
        } else {
          for (const c of s.changes) fieldRow(s.key, c);
        }
      }
      if (diff.order) fieldRow(null, diff.order);
    }
    if (diff.claim.length) {
      sec("Claim");
      for (const c of diff.claim) fieldRow(null, c);
    }
    if (diff.attention.length) {
      sec("Attention");
      for (const c of diff.attention) fieldRow(null, c);
    }
    if (diff.gated_by || diff.routing || diff.sensitive_added.length || diff.sensitive_removed.length) {
      sec("Review");
      if (diff.gated_by) fieldRow(null, diff.gated_by);
      if (diff.routing) {
        const rules = (n: number) => n + (n === 1 ? " rule" : " rules");
        const r = d.el("div", null, "wf-d-row");
        r.appendChild(d.el("span", "routing", "wf-d-field"));
        r.appendChild(d.el("span", rules(diff.routing.from), "wf-d-old"));
        r.appendChild(d.el("span", "→", "wf-d-arrow"));
        r.appendChild(d.el("span", rules(diff.routing.to), "wf-d-new"));
        diffBox.appendChild(r);
      }
      for (const p of diff.sensitive_added) signRow("+", "wf-d-add", "sensitive", p, "wf-d-new");
      for (const p of diff.sensitive_removed) signRow("−", "wf-d-del", "sensitive", p, "wf-d-old");
    }
    if (diff.auto_merge.length) {
      sec("Auto-merge");
      for (const c of diff.auto_merge) fieldRow(null, c);
    }
    if (diff.other.length) {
      sec("Other");
      for (const c of diff.other) fieldRow(null, c);
    }
  }

  // The one save path — shared by the explicit button and the
  // settle timer. The payload is a clone: a refusal leaves the draft
  // (and the operator's edits) untouched.
  const doSave = async () => {
    window.clearTimeout(wfSettleTimer);
    wfSettleTimer = undefined;
    if (!cardEl.isConnected) return; // a newer render replaced this editor
    setStatus("saving…", "dim");
    const payload = wfTidy(wfClone(draft));
    try {
      const b = await d.state.client.setWorkflow(d.state.board, payload);
      d.state.workflow = b.workflow ?? null;
      d.state.boardInfo = b;
      if (d.state.workflow) {
        draft = wfClone(d.state.workflow);
        savedText = wfJsonText(draft);
        base = wfClone(draft); // the diff baseline: the new loaded state (LIA-942)
        lastWarn = null;
        for (const s of syncs) s();
        renderStatusRows();
        renderSensitive();
        refreshJson();
        renderWarnings();
        renderDiff();
      }
      d.renderConfig();
      d.refreshTasks(); // the status set may have changed
      if (cardEl.isConnected) setStatus("saved — the engine accepted the workflow", "dim");
      d.flash("workflow updated", false);
    } catch (e) {
      const refusal = describeError(e); // the engine's refusal, verbatim
      if (cardEl.isConnected) {
        setStatus(refusal, "refused");
        renderWarnings();
      }
      d.flash(refusal, true);
    }
  };

  // The debounced settle-save (the owner decision 2026-12-12): ~1.5s
  // after the last change. Only input/change events schedule it — a
  // pure focus or blur never saves.
  const scheduleSettle = () => {
    window.clearTimeout(wfSettleTimer);
    wfSettleTimer = undefined;
    if (!isDirty()) {
      setStatus("no changes yet", "dim");
      return;
    }
    setStatus("unsaved changes — settle-save in ~1.5s", "dim");
    wfSettleTimer = window.setTimeout(() => {
      wfSettleTimer = undefined;
      void doSave();
    }, 1500);
  };

  const markDirty = (warn: string | null) => {
    lastWarn = warn;
    renderWarnings();
    renderDiff(); // the preview tracks the draft (LIA-942)
    scheduleSettle();
  };

  // --- the settings form -------------------------------------------------
  const groupHead = (text: string) => {
    const g = d.el("div", text, "admin-title");
    g.style.marginTop = "8px";
    cardEl.appendChild(g);
  };
  const row = (label: string, control: HTMLElement) => {
    const r = d.el("div", null, "kv");
    r.appendChild(d.el("div", label, "k"));
    const v = d.el("div", null, "v");
    v.appendChild(control);
    r.appendChild(v);
    cardEl.appendChild(r);
  };
  // One numeric row: the placeholder carries the engine default (shown
  // while the field is absent = the clear-to-default semantics).
  const numRow = (
    label: string,
    read: () => number | undefined,
    write: (raw: string) => string | null,
    placeholder: string,
    min?: number,
    max?: number,
    whole = true,
  ) => {
    const inp = d.el("input") as HTMLInputElement;
    inp.type = "number";
    if (min !== undefined) inp.min = String(min);
    if (max !== undefined) inp.max = String(max);
    if (!whole) inp.step = "any";
    inp.placeholder = placeholder;
    inp.setAttribute("aria-label", label);
    inp.addEventListener("input", () => markDirty(write(inp.value)));
    syncs.push(() => {
      const v = read();
      inp.value = v === undefined ? "" : String(v);
    });
    row(label, inp);
    return inp;
  };
  const attWrite = (key: string, whole = true) => (raw: string) => {
    if (!draft.attention) draft.attention = {};
    return setWfNum(draft.attention as unknown as Record<string, unknown>, key, raw, whole);
  };
  const attRead = (key: "active_stale_min" | "blocked_stale_min" | "review_stale_min" | "review_unclaimed_min" | "reviewer_stale_days" | "cost_bound") => () => {
    const v = draft.attention?.[key];
    return typeof v === "number" ? v : undefined;
  };

  groupHead("Claim");
  numRow("ttl (minutes)", () => draft.claim?.ttl_min, (raw) => setWfNum(draft.claim as unknown as Record<string, unknown>, "ttl_min", raw), "30", 1, 1440);
  numRow("max held", () => draft.claim?.max_held, (raw) => setWfNum(draft.claim as unknown as Record<string, unknown>, "max_held", raw), "1", 0, 100);
  numRow("max attempts", () => draft.claim?.max_attempts, (raw) => setWfNum(draft.claim as unknown as Record<string, unknown>, "max_attempts", raw), "0 = off", 0);

  groupHead("Attention");
  numRow("active stale (min)", attRead("active_stale_min"), attWrite("active_stale_min"), "240", 1, 525600);
  numRow("blocked stale (min)", attRead("blocked_stale_min"), attWrite("blocked_stale_min"), "720", 1, 525600);
  numRow("review stale (min)", attRead("review_stale_min"), attWrite("review_stale_min"), "720", 1, 525600);
  numRow("review unclaimed (min)", attRead("review_unclaimed_min"), attWrite("review_unclaimed_min"), "120", 1, 525600);
  numRow("reviewer stale (days)", attRead("reviewer_stale_days"), attWrite("reviewer_stale_days"), "0 = off", 0, 365);
  numRow("cost bound", attRead("cost_bound"), attWrite("cost_bound", false), "0 = off", 0, 1e9, false);
  const dueCb = d.el("input") as HTMLInputElement;
  dueCb.type = "checkbox";
  dueCb.checked = Boolean(draft.attention?.due_overdue);
  dueCb.setAttribute("aria-label", "due-overdue attention");
  dueCb.addEventListener("change", () => {
    if (!draft.attention) draft.attention = {};
    draft.attention.due_overdue = dueCb.checked;
    markDirty(null);
  });
  syncs.push(() => { dueCb.checked = Boolean(draft.attention?.due_overdue); });
  row("due overdue attention", dueCb);

  groupHead("Review");
  const gatedSel = d.el("select") as HTMLSelectElement;
  for (const g of ["reviewer", "none"]) {
    const o = d.el("option", g) as HTMLOptionElement;
    o.value = g;
    gatedSel.appendChild(o);
  }
  gatedSel.value = draft.review?.gated_by ?? "reviewer";
  gatedSel.setAttribute("aria-label", "review gate");
  gatedSel.addEventListener("change", () => {
    draft.review.gated_by = gatedSel.value;
    markDirty(null);
  });
  syncs.push(() => { gatedSel.value = draft.review?.gated_by ?? "reviewer"; });
  row("review gate (gated_by)", gatedSel);

  // --- the routing rule table (R2, LIA-943 phase 2) ----------------------
  groupHead("Routing rules");
  cardEl.appendChild(d.el("div", "first match wins — order is the law. The default entry is pinned last (engine law). Agent-class tokens may not change these rows: the engine refuses the save, verbatim (offer-and-refuse).", "admin-cap"));
  const routingWrap = d.el("div");
  cardEl.appendChild(routingWrap);

  function renderRoutingRows() {
    routingWrap.replaceChildren();
    const rules = draft.review.routing ?? [];
    if (rules.length === 0) {
      routingWrap.appendChild(d.el("span", "no rules — the row's reviewer field alone decides (the pre-R2 law)", "dim"));
    }
    rules.forEach((rule, idx) => {
      const r = d.el("div", null, "arow");
      const wrap = d.el("div", null, "confwrap");
      const cond = wfRuleCondition(rule.if);
      const condSel = d.el("select") as HTMLSelectElement;
      for (const k of WF_CONDITION_KINDS) {
        const o = d.el("option", k.label) as HTMLOptionElement;
        o.value = k.kind;
        condSel.appendChild(o);
      }
      const kindKnown = WF_CONDITION_KINDS.some((k) => k.kind === cond.kind);
      condSel.value = kindKnown ? cond.kind : WF_CONDITION_KINDS[0].kind;
      condSel.setAttribute("aria-label", "condition of rule " + (idx + 1));
      if (!kindKnown) condSel.title = "condition \"" + rule.if + "\" is outside the vocabulary — pick one to replace it";

      const argInp = d.el("input") as HTMLInputElement;
      argInp.type = "text";
      argInp.value = cond.arg;
      const syncArg = () => {
        const m = WF_CONDITION_KINDS.find((k) => k.kind === condSel.value)!;
        if (m.arg === "none") {
          argInp.disabled = true;
          argInp.placeholder = "\u2014";
        } else {
          argInp.disabled = false;
          argInp.placeholder = m.arg === "count" ? "file count" : m.kind === "label" ? "label name" : "path";
          argInp.title = m.arg === "count" ? "empty = the board's auto-merge bound" : "";
        }
      };
      syncArg();
      condSel.addEventListener("change", () => {
        wfRuleSetCondition(rule, condSel.value, "");
        renderRoutingRows();
        markDirty(null);
      });
      argInp.addEventListener("input", () => {
        wfRuleSetCondition(rule, condSel.value, argInp.value);
        markDirty(null);
      });

      const classSel = d.el("select") as HTMLSelectElement;
      for (const c of ["none", "agent", "human"]) {
        const o = d.el("option", c) as HTMLOptionElement;
        o.value = c;
        classSel.appendChild(o);
      }
      classSel.value = ["none", "agent", "human"].includes(rule.class) ? rule.class : "none";
      classSel.setAttribute("aria-label", "class of rule " + (idx + 1));
      classSel.addEventListener("change", () => {
        rule.class = classSel.value;
        markDirty(null);
      });

      const isDefault = rule.if === "default";
      const up = d.el("button", "\u2191", "btn ghost") as HTMLButtonElement;
      up.type = "button";
      up.title = isDefault ? "the default entry is pinned last" : "move rule " + (idx + 1) + " up";
      up.disabled = idx === 0 || isDefault;
      up.onclick = () => {
        if (wfRoutingMove(draft, idx, -1)) {
          renderRoutingRows();
          markDirty(null);
        }
      };
      const down = d.el("button", "\u2193", "btn ghost") as HTMLButtonElement;
      down.type = "button";
      const nextIsDefault = rules[idx + 1]?.if === "default";
      down.title = isDefault || nextIsDefault ? "the default entry is pinned last" : "move rule " + (idx + 1) + " down";
      down.disabled = idx === rules.length - 1 || isDefault || nextIsDefault;
      down.onclick = () => {
        if (wfRoutingMove(draft, idx, 1)) {
          renderRoutingRows();
          markDirty(null);
        }
      };
      const rm = d.el("button", "\u00d7", "btn ghost") as HTMLButtonElement;
      rm.type = "button";
      rm.title = "remove rule " + (idx + 1);
      rm.onclick = () => {
        wfRoutingRemove(draft, idx);
        renderRoutingRows();
        markDirty(null);
      };

      wrap.appendChild(condSel);
      wrap.appendChild(argInp);
      wrap.appendChild(classSel);
      wrap.appendChild(up);
      wrap.appendChild(down);
      wrap.appendChild(rm);
      r.appendChild(wrap);
      routingWrap.appendChild(r);
    });
  }

  const addRuleBtn = d.el("button", "add rule", "btn") as HTMLButtonElement;
  addRuleBtn.type = "button";
  addRuleBtn.onclick = () => {
    wfRoutingAdd(draft);
    renderRoutingRows();
    markDirty(null);
  };
  cardEl.appendChild(addRuleBtn);

  groupHead("Auto-merge");
  const proofSel = d.el("select") as HTMLSelectElement;
  for (const [v, label] of WF_PROOF_OPTIONS) {
    const o = d.el("option", label) as HTMLOptionElement;
    o.value = v;
    proofSel.appendChild(o);
  }
  proofSel.value = draft.auto_merge?.proof ?? "";
  proofSel.setAttribute("aria-label", "auto-merge proof");
  proofSel.addEventListener("change", () => {
    const v = proofSel.value;
    if (v === "") {
      if (draft.auto_merge) {
        delete draft.auto_merge.proof;
        if (Object.keys(draft.auto_merge).length === 0) delete draft.auto_merge;
      }
    } else {
      if (!draft.auto_merge) draft.auto_merge = {};
      draft.auto_merge.proof = v;
    }
    markDirty(null);
  });
  syncs.push(() => { proofSel.value = draft.auto_merge?.proof ?? ""; });
  row("proof mode", proofSel);

  // The per-board posture (LIA-968): the tri-state select beside the
  // proof mode — the same draft, the same save path. Off stands the
  // merge act down for THIS board alone; the engine stays the referee
  // (an operator-class save; an agent-class refusal renders verbatim).
  const enabledSel = d.el("select") as HTMLSelectElement;
  for (const [v, label] of WF_ENABLED_OPTIONS) {
    const o = d.el("option", label) as HTMLOptionElement;
    o.value = v;
    enabledSel.appendChild(o);
  }
  const enabledKey = (): string =>
    draft.auto_merge?.enabled === undefined ? "" : String(draft.auto_merge.enabled);
  enabledSel.value = enabledKey();
  enabledSel.setAttribute("aria-label", "auto-merge per-board posture");
  enabledSel.addEventListener("change", () => {
    const v = enabledSel.value;
    if (v === "") {
      if (draft.auto_merge) {
        delete draft.auto_merge.enabled;
        if (Object.keys(draft.auto_merge).length === 0) delete draft.auto_merge;
      }
    } else {
      if (!draft.auto_merge) draft.auto_merge = {};
      draft.auto_merge.enabled = v === "true";
    }
    markDirty(null);
  });
  syncs.push(() => { enabledSel.value = enabledKey(); });
  row("per-board posture", enabledSel);

  // --- the visual builder (LIA-941) ---------------------------------------
  // The same nodes the Flow view renders (flowNodes — labels, role, rule
  // badges, live counts), in workflow order. Drag to reorder (native
  // HTML5 DnD, the repo's no-library law); click to edit in the inline
  // panel. Every control writes the SAME draft object as the status
  // table, the routing table and the JSON view — one draft, many views.
  groupHead("Builder");
  cardEl.appendChild(d.el("div", "the workflow's nodes in order — drag one onto another to reorder (the array IS the order), click to edit it. The status table's up/down buttons stay the accessible path. A status with live rows keeps its role — the engine locks it.", "admin-cap"));
  const builderWrap = d.el("div");
  builderWrap.style.display = "flex";
  builderWrap.style.flexWrap = "wrap";
  builderWrap.style.gap = "6px";
  cardEl.appendChild(builderWrap);
  const panelWrap = d.el("div");
  panelWrap.style.marginTop = "8px";
  cardEl.appendChild(panelWrap);
  let panelKey: string | null = null; // the open edit panel, by status key (order-proof)
  let dragFrom = -1;

  function renderBuilder() {
    builderWrap.replaceChildren();
    const nodes = flowNodes(draft, d.state.tasks ?? []);
    nodes.forEach((n, idx) => {
      const node = d.el("div");
      node.style.cssText = "display:inline-flex;align-items:center;gap:6px;padding:5px 8px;border:1px solid var(--line);border-radius:8px;background:var(--panel-solid);cursor:grab;user-select:none;";
      node.draggable = true;
      node.dataset.status = n.key;
      node.title = n.key + " — drag to reorder, click to edit";
      node.appendChild(d.el("span", n.key, "chip"));
      node.appendChild(d.el("span", n.label));
      node.appendChild(d.el("span", n.role, "dim"));
      for (const b of n.badges) node.appendChild(d.el("span", b, "chip stat warn"));
      node.appendChild(d.el("span", String(n.count), "count"));
      node.addEventListener("dragstart", (e) => {
        dragFrom = idx;
        if (e.dataTransfer) {
          e.dataTransfer.setData("text/plain", String(idx));
          e.dataTransfer.effectAllowed = "move";
        }
      });
      node.addEventListener("dragover", (e) => {
        e.preventDefault(); // only a prevented dragover admits the drop
        node.style.outline = "2px dashed var(--line-2)";
      });
      node.addEventListener("dragleave", () => {
        node.style.outline = "";
      });
      node.addEventListener("drop", (e) => {
        e.preventDefault();
        const from = dragFrom >= 0 ? dragFrom : Number(e.dataTransfer?.getData("text/plain"));
        dragFrom = -1;
        if (wfMoveStatusTo(draft, from, idx)) {
          renderBuilder();
          renderStatusRows();
          markDirty(null);
        }
      });
      node.addEventListener("dragend", () => {
        dragFrom = -1;
        for (const el of Array.from(builderWrap.children)) (el as HTMLElement).style.outline = "";
      });
      node.addEventListener("click", () => {
        panelKey = panelKey === n.key ? null : n.key;
        renderPanel();
      });
      builderWrap.appendChild(node);
    });
    if (panelKey !== null && !nodes.some((n) => n.key === panelKey)) {
      panelKey = null;
      renderPanel();
    }
  }

  function renderPanel() {
    panelWrap.replaceChildren();
    if (panelKey === null) return;
    const sts = draft.statuses ?? [];
    const st = sts.find((s) => s.key === panelKey);
    if (!st) {
      panelKey = null;
      return;
    }
    const inUse = wfInUseCounts(d.state.tasks ?? []);
    const n = inUse[st.key] ?? 0;
    const box = d.el("div", null, "confwrap");
    box.style.border = "1px solid var(--line)";
    box.style.borderRadius = "8px";
    box.style.padding = "8px";
    box.appendChild(d.el("span", st.key, "chip"));
    if (n > 0) box.appendChild(d.el("span", "in use: " + n + (n === 1 ? " row" : " rows") + " — role engine-locked", "chip stat warn"));
    const labelInp = d.el("input") as HTMLInputElement;
    labelInp.type = "text";
    labelInp.value = st.label;
    labelInp.style.width = "150px";
    labelInp.setAttribute("aria-label", "label of " + st.key + " (builder)");
    labelInp.addEventListener("input", () => {
      st.label = labelInp.value;
      renderBuilder();
      renderStatusRows();
      markDirty(null);
    });
    box.appendChild(labelInp);
    const roleSel = d.el("select") as HTMLSelectElement;
    for (const role of WF_ROLES) {
      const o = d.el("option", role) as HTMLOptionElement;
      o.value = role;
      roleSel.appendChild(o);
    }
    roleSel.value = st.role;
    roleSel.setAttribute("aria-label", "role of " + st.key + " (builder)");
    if (n > 0) {
      roleSel.disabled = true; // the in-use lock (ValidateWorkflowChange)
      roleSel.title = "in use: " + n + " rows — the engine locks the role";
    }
    roleSel.addEventListener("change", () => {
      st.role = roleSel.value;
      renderPanel(); // the end-role flags disable/enable with the role
      renderBuilder();
      renderStatusRows();
      markDirty(null);
    });
    box.appendChild(roleSel);
    if (st.role === "end") {
      const noteCb = d.el("input") as HTMLInputElement;
      noteCb.type = "checkbox";
      noteCb.checked = Boolean(st.requires_note);
      noteCb.title = "requires note (end-role only)";
      noteCb.setAttribute("aria-label", "requires note of " + st.key);
      noteCb.addEventListener("change", () => {
        st.requires_note = noteCb.checked;
        renderBuilder();
        renderStatusRows();
        markDirty(null);
      });
      const noteLbl = d.el("label", null);
      noteLbl.prepend(noteCb);
      noteLbl.appendChild(document.createTextNode(" note"));
      box.appendChild(noteLbl);
      const artCb = d.el("input") as HTMLInputElement;
      artCb.type = "checkbox";
      artCb.checked = Boolean(st.requires_artifact);
      artCb.title = "requires artifact (end-role only)";
      artCb.setAttribute("aria-label", "requires artifact of " + st.key);
      artCb.addEventListener("change", () => {
        st.requires_artifact = artCb.checked;
        renderBuilder();
        renderStatusRows();
        markDirty(null);
      });
      const artLbl = d.el("label", null);
      artLbl.prepend(artCb);
      artLbl.appendChild(document.createTextNode(" artifact"));
      box.appendChild(artLbl);
    }
    const close = d.el("button", "×", "btn ghost") as HTMLButtonElement;
    close.type = "button";
    close.title = "close the edit panel";
    close.onclick = () => {
      panelKey = null;
      renderPanel();
    };
    box.appendChild(close);
    panelWrap.appendChild(box);
  }

  // --- the status table --------------------------------------------------
  groupHead("Statuses");
  cardEl.appendChild(d.el("div", "the row order is the workflow order — up/down reorder. A status with live rows keeps its role (the engine locks it). requires_note/requires_artifact are end-role only (engine law).", "admin-cap"));
  const statusWrap = d.el("div");
  cardEl.appendChild(statusWrap);

  function renderStatusRows() {
    statusWrap.replaceChildren();
    const inUse = wfInUseCounts(d.state.tasks ?? []);
    const sts = draft.statuses ?? [];
    sts.forEach((st, idx) => {
      const r = d.el("div", null, "arow");
      const wrap = d.el("div", null, "confwrap");
      wrap.appendChild(d.el("span", st.key, "chip"));
      const n = inUse[st.key] ?? 0;
      if (n > 0) wrap.appendChild(d.el("span", "in use: " + n + (n === 1 ? " row" : " rows") + " — role engine-locked", "chip stat warn"));
      const labelInp = d.el("input") as HTMLInputElement;
      labelInp.type = "text";
      labelInp.value = st.label;
      labelInp.style.width = "150px";
      labelInp.setAttribute("aria-label", "label of " + st.key);
      labelInp.addEventListener("input", () => {
        st.label = labelInp.value;
        renderBuilder(); // the builder node shows the label (one draft, many views)
        markDirty(null);
      });
      wrap.appendChild(labelInp);
      const roleSel = d.el("select") as HTMLSelectElement;
      for (const role of WF_ROLES) {
        const o = d.el("option", role) as HTMLOptionElement;
        o.value = role;
        roleSel.appendChild(o);
      }
      roleSel.value = st.role;
      roleSel.setAttribute("aria-label", "role of " + st.key);
      if (n > 0) {
        roleSel.disabled = true; // the in-use lock (ValidateWorkflowChange)
        roleSel.title = "in use: " + n + " rows — the engine locks the role";
      }
      const noteCb = d.el("input") as HTMLInputElement;
      noteCb.type = "checkbox";
      noteCb.checked = Boolean(st.requires_note);
      noteCb.disabled = st.role !== "end"; // engine law: end-role only
      noteCb.title = "requires note (end-role only)";
      noteCb.setAttribute("aria-label", "requires note of " + st.key);
      noteCb.addEventListener("change", () => {
        st.requires_note = noteCb.checked;
        renderBuilder(); // the note badge on the node
        markDirty(null);
      });
      const artCb = d.el("input") as HTMLInputElement;
      artCb.type = "checkbox";
      artCb.checked = Boolean(st.requires_artifact);
      artCb.disabled = st.role !== "end";
      artCb.title = "requires artifact (end-role only)";
      artCb.setAttribute("aria-label", "requires artifact of " + st.key);
      artCb.addEventListener("change", () => {
        st.requires_artifact = artCb.checked;
        renderBuilder(); // the artifact badge on the node
        markDirty(null);
      });
      roleSel.addEventListener("change", () => {
        st.role = roleSel.value;
        const end = st.role === "end";
        noteCb.disabled = !end;
        artCb.disabled = !end;
        renderBuilder(); // badges + role text on the node
        markDirty(null);
      });
      wrap.appendChild(roleSel);
      wrap.appendChild(noteCb);
      wrap.appendChild(artCb);
      const up = d.el("button", "↑", "btn ghost") as HTMLButtonElement;
      up.type = "button";
      up.title = "move " + st.key + " up";
      up.disabled = idx === 0;
      up.onclick = () => {
        if (wfMoveStatus(draft, idx, -1)) {
          renderStatusRows();
          renderBuilder(); // node order follows the array
          markDirty(null);
        }
      };
      const down = d.el("button", "↓", "btn ghost") as HTMLButtonElement;
      down.type = "button";
      down.title = "move " + st.key + " down";
      down.disabled = idx === sts.length - 1;
      down.onclick = () => {
        if (wfMoveStatus(draft, idx, 1)) {
          renderStatusRows();
          renderBuilder(); // node order follows the array
          markDirty(null);
        }
      };
      wrap.appendChild(up);
      wrap.appendChild(down);
      r.appendChild(wrap);
      statusWrap.appendChild(r);
    });
  }

  const addStatusBtn = d.el("button", "add status", "btn") as HTMLButtonElement;
  addStatusBtn.type = "button";
  addStatusBtn.onclick = () => {
    wfAddStatus(draft);
    renderStatusRows();
    renderBuilder(); // the new node appears
    markDirty(null);
  };
  cardEl.appendChild(addStatusBtn);

  // --- the sensitive paths (one list, two readers) -----------------------
  groupHead("Sensitive paths");
  cardEl.appendChild(d.el("div", "one list, two readers: the review routing and the auto-merge gate both read it. A trailing / is a subtree, else an exact file path. Absent = the engine's built-in list.", "admin-cap"));
  const sensWrap = d.el("div", null, "confwrap");
  cardEl.appendChild(sensWrap);
  const sensInput = d.el("input") as HTMLInputElement;
  sensInput.type = "text";
  sensInput.placeholder = "e.g. internal/ or go.mod";
  sensInput.style.width = "240px";
  sensInput.setAttribute("aria-label", "sensitive path to add");
  const sensAddBtn = d.el("button", "add", "btn") as HTMLButtonElement;
  sensAddBtn.type = "button";
  function renderSensitive() {
    sensWrap.replaceChildren();
    const list = draft.review?.sensitive_paths ?? [];
    if (list.length === 0) {
      sensWrap.appendChild(d.el("span", "none — the engine's built-in list applies", "dim"));
    }
    list.forEach((p, idx) => {
      const chip = d.el("span", null, "chip");
      chip.appendChild(d.el("span", p));
      const rm = d.el("button", "×", "btn ghost") as HTMLButtonElement;
      rm.type = "button";
      rm.title = "remove " + p;
      rm.onclick = () => {
        wfSensitiveRemove(draft, idx);
        renderSensitive();
        markDirty(null);
      };
      chip.appendChild(rm);
      sensWrap.appendChild(chip);
    });
    sensWrap.appendChild(sensInput);
    sensWrap.appendChild(sensAddBtn);
  }
  const addSensitive = () => {
    const warn = wfSensitiveAdd(draft, sensInput.value);
    sensInput.value = "";
    renderSensitive();
    markDirty(warn);
    sensInput.focus();
  };
  sensAddBtn.onclick = addSensitive;
  sensInput.addEventListener("keydown", (ev) => {
    if (ev.key === "Enter") {
      ev.preventDefault();
      addSensitive();
    }
  });

  // --- the raw JSON view (the same draft, collapsible) --------------------
  const details = d.el("details") as HTMLDetailsElement;
  details.appendChild(d.el("summary", "raw JSON (advanced — edits the same draft)"));
  const ta = d.el("textarea") as HTMLTextAreaElement;
  ta.rows = 14;
  ta.spellcheck = false;
  ta.setAttribute("aria-label", "workflow JSON");
  const jsonWarn = d.el("div", "", "refused");
  details.appendChild(ta);
  details.appendChild(jsonWarn);
  function refreshJson() {
    ta.value = wfJsonText(draft);
    jsonWarn.textContent = "";
  }
  details.addEventListener("toggle", () => {
    if (details.open) refreshJson();
  });
  ta.addEventListener("input", () => {
    const res = wfParseJson(ta.value);
    if (!res.ok) {
      jsonWarn.textContent = res.error;
      return;
    }
    draft = res.draft;
    jsonWarn.textContent = "";
    for (const s of syncs) s();
    renderStatusRows();
    renderRoutingRows();
    renderSensitive();
    renderBuilder(); // the nodes follow the JSON edit
    markDirty(null);
  });
  cardEl.appendChild(details);
  // The pre-save diff (LIA-942): above the save controls — the operator
  // sees what the whole-replace carries before they commit it.
  cardEl.appendChild(diffBox);

  // --- the save path controls ---------------------------------------------
  const acts = d.el("div", null, "acts");
  const revertBtn = d.el("button", "revert to last saved", "btn ghost") as HTMLButtonElement;
  revertBtn.type = "button";
  revertBtn.onclick = () => {
    const res = wfParseJson(savedText);
    if (res.ok) {
      draft = res.draft;
      for (const s of syncs) s();
      renderStatusRows();
      renderRoutingRows();
      renderSensitive();
      renderBuilder();
      refreshJson();
    }
    lastWarn = null;
    markDirty(null);
  };
  const saveBtn = d.el("button", "save workflow", "btn primary") as HTMLButtonElement;
  saveBtn.type = "button";
  saveBtn.onclick = () => {
    void doSave();
  };
  acts.appendChild(revertBtn);
  acts.appendChild(saveBtn);
  cardEl.appendChild(warnBox);
  cardEl.appendChild(statusLine);
  cardEl.appendChild(acts);

  // Initial population from the loaded workflow.
  for (const s of syncs) s();
  renderStatusRows();
  renderRoutingRows();
  renderSensitive();
  renderBuilder();
  renderWarnings();
  renderDiff();
  return () => {
    renderStatusRows();
    renderBuilder();
  };
}
