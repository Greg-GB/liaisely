/**
 * Design-token spec check (LIA-574): web/tokens.json is the single
 * source for the board page palette.
 *
 * Pins four places:
 *  1. every spec color is declared in board.html's :root block with the
 *     same value — the CSS cannot drift from the spec;
 *  2. the spacing/type/radius/motion scales (LIA-957) are declared in
 *     :root with the same values — the pure extraction stays pinned;
 *  3. the agent chip accents (AGENT_ACCENTS in main.ts) are exactly the
 *     spec's declared agent hues — chips cannot wear an undeclared color;
 *  4. WCAG AA (4.5:1) holds for every declared text/background pair,
 *     including the six chip pairs computed from the spec's chip mix law.
 *
 * File-based (no dist import): it reads the spec, the page, and the
 * chip source.
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));
const spec = JSON.parse(readFileSync(join(here, "..", "tokens.json"), "utf8")) as {
  colors: Record<string, string>;
  agentHues: string[];
  contrast: { standard: number; pairs: [string, string][] };
  spacing: Record<string, string>;
  type: Record<string, string>;
  radius: Record<string, string>;
  motion: Record<string, string>;
};
const boardHtml = readFileSync(join(here, "..", "..", "internal", "api", "board.html"), "utf8");
const mainTs = readFileSync(join(here, "..", "src", "main.ts"), "utf8");

/** The :root block's declarations, whitespace-normalized (leading-zero
 *  numerics restored: CSS .08 vs spec 0.08). */
function rootBlock(): string {
  const start = boardHtml.indexOf(":root {");
  assert.notEqual(start, -1, "board.html must declare a :root token block");
  let depth = 0;
  let end = -1;
  for (let i = boardHtml.indexOf("{", start); i < boardHtml.length; i++) {
    if (boardHtml[i] === "{") depth++;
    else if (boardHtml[i] === "}") {
      depth--;
      if (depth === 0) {
        end = i;
        break;
      }
    }
  }
  return boardHtml
    .slice(start, end + 1)
    .replace(/\/\*[\s\S]*?\*\//g, " ")
    .replace(/\s+/g, " ")
    .replace(/([,:]\s*)(\.\d+)/g, "$10$2");
}

function channel(v: string): number {
  const c = v.trim().replace(/^#/, "");
  return parseInt(c.slice(0, 2), 16);
}

function mix(a: number[], b: number[], p: number): number[] {
  return [a[0] * p + b[0] * (1 - p), a[1] * p + b[1] * (1 - p), a[2] * p + b[2] * (1 - p)];
}

function luminance(rgb: number[]): number {
  const f = (v: number) => {
    const c = v / 255;
    return c <= 0.04045 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4;
  };
  const [r, g, b] = [f(rgb[0]), f(rgb[1]), f(rgb[2])];
  return 0.2126 * r + 0.7152 * g + 0.0722 * b;
}

function contrast(fg: number[], bg: number[]): number {
  const l1 = luminance(fg);
  const l2 = luminance(bg);
  const hi = Math.max(l1, l2) + 0.05;
  const lo = Math.min(l1, l2) + 0.05;
  return hi / lo;
}

const rgbOf = (name: string): number[] => {
  const v = spec.colors[name];
  assert.ok(v && v.startsWith("#"), `spec color ${name} must be hex`);
  const c = v.slice(1);
  return [channel(c), channel(c.slice(2)), channel(c.slice(4))];
};

test("the spec colors are declared in the page :root with the same values", () => {
  const block = rootBlock();
  for (const [name, value] of Object.entries(spec.colors)) {
    assert.ok(block.includes(name + ": " + value), `board.html :root must declare ${name}: ${value}`);
  }
});

test("the spacing/type/radius/motion scales are declared in :root (LIA-957)", () => {
  const block = rootBlock();
  for (const name of ["spacing", "type", "radius", "motion"] as const) {
    const entries = Object.entries(spec[name]);
    assert.ok(entries.length > 0, `tokens.json ${name} block must not be empty`);
    for (const [varName, value] of entries) {
      assert.ok(
        block.includes(varName + ": " + value),
        `board.html :root must declare ${name} ${varName}: ${value}`,
      );
    }
  }
});

test("the agent chip accents are exactly the spec's declared hues", () => {
  const m = mainTs.match(/AGENT_ACCENTS\s*=\s*\[([^\]]+)\]/);
  assert.ok(m, "main.ts must declare the AGENT_ACCENTS array");
  const accents = m![1].split(",").map((s) => s.trim().replace(/["']/g, ""));
  assert.deepEqual([...accents].sort(), [...spec.agentHues].sort(), "accents must be the spec's agent hues");
  for (const a of accents) {
    assert.ok(spec.colors[a], `accent ${a} must be a declared spec color`);
  }
});

test("every declared pair clears the WCAG AA floor", () => {
  const ink = rgbOf("--ink");
  const panel = rgbOf("--panel-solid");
  for (const [fgName, bgName] of spec.contrast.pairs) {
    let fg: number[];
    let bg: number[];
    if (bgName === "chip") {
      assert.ok(fgName.startsWith("chip:"), "a chip background needs a chip: prefix foreground");
      const hue = rgbOf(fgName.slice("chip:".length));
      fg = mix(hue, ink, 0.55); // spec.chip.text
      bg = mix(hue, panel, 0.14); // spec.chip.fill over the panel surface
    } else {
      fg = rgbOf(fgName);
      bg = rgbOf(bgName);
    }
    const r = contrast(fg, bg);
    assert.ok(r >= spec.contrast.standard, `${fgName} on ${bgName} is ${r.toFixed(2)}:1, below the ${spec.contrast.standard}:1 AA floor`);
  }
});
