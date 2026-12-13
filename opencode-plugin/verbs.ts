/**
 * verbs.ts — the mutating verbs and the one-retry VERSION_CONFLICT
 * policy (M13, LIA-349).
 *
 * Optimistic concurrency is an engine law (a mutation without its
 * version is refused), and it stays that way — no engine change, no
 * change to the law. The rough edge is client-side: every scripted
 * agent mutation is read-modify-write, and a stale version costs a
 * 409, a re-GET, a re-PATCH — per row, per call, per loop.
 *
 * The policy, whole: the mutating verbs catch VERSION_CONFLICT exactly
 * once — re-GET the task, re-apply the same mutation with the fresh
 * version, return the result. A second conflict surfaces verbatim (no
 * retry loops; one retry is the whole policy). The retry is
 * transparent in the return payload: a field (`retried: true`) tells
 * the caller the version moved under it, so an agent can decide
 * whether the world changed meaningfully.
 *
 * The verbs are exact about the code: only a 409 whose error envelope
 * carries code VERSION_CONFLICT triggers the re-read. Every other
 * refusal (FORBIDDEN_TRANSITION, CHILDREN_OPEN, ARTIFACT_REQUIRED, a
 * pre-end gate, ...) surfaces verbatim, untouched — a refused move is
 * not a moved row, and no retry would ever succeed against it.
 *
 * Wire: both verbs are the spec's patchTask operation (the move is a
 * patch that sets `status` — there is no separate move route), and the
 * re-read is the spec's getTask. The re-read is the ONE extra call of
 * the whole policy; a clean mutation costs exactly one call.
 */

// The board client the verbs take (the same credential shape as the
// context hook in index.ts): url + token always, X-Agent when set (a
// shared token names the identity; a per-agent token ignores it — the
// identity is locked to the token's owner).
export type VerbClient = {
  url: string;
  token: string;
  agent?: string;
  timeoutMs?: number;
};

// The engine's refusal, preserved verbatim. `body` is the raw response
// text (the error envelope, exactly as the engine wrote it — that is
// what "surfaces verbatim" pins), `code` the envelope's code when the
// body is an envelope, `message` (inherited from Error) the body text
// so `String(err)` and err.message read the same as the wire.
export class VerbError extends Error {
  readonly status: number;
  readonly code: string | null;
  readonly body: string;
  constructor(status: number, code: string | null, body: string) {
    super(body);
    this.status = status;
    this.code = code;
    this.body = body;
  }
}

// verbErrorText renders a verb failure for a tool result: the engine's
// envelope verbatim (a VerbError), or the string of any other failure
// (a network error, a timeout).
export function verbErrorText(err: unknown): string {
  if (err instanceof VerbError) return err.message;
  return String(err);
}

async function request(c: VerbClient, method: string, path: string, body?: unknown): Promise<any | null> {
  const headers: Record<string, string> = { Authorization: "Bearer " + c.token };
  if (c.agent) headers["X-Agent"] = c.agent;
  if (body !== undefined) headers["Content-Type"] = "application/json";
  const res = await fetch(c.url + path, {
    method,
    headers,
    body: body !== undefined ? JSON.stringify(body) : undefined,
    signal: AbortSignal.timeout(c.timeoutMs ?? 4_000),
  });
  const text = await res.text();
  if (!res.ok) {
    let code: string | null = null;
    try {
      const j = text ? JSON.parse(text) : null;
      if (j?.error?.code) code = String(j.error.code);
    } catch {
      /* not an envelope: the status line is the whole story */
    }
    throw new VerbError(res.status, code, text || `${res.status} ${res.statusText} for ${path}`);
  }
  return text ? JSON.parse(text) : null;
}

function taskPath(board: string, key: string): string {
  return `/api/v1/boards/${encodeURIComponent(board)}/tasks/${encodeURIComponent(key)}`;
}

// getTask — the spec's getTask operation: the re-read of the policy.
export async function getTask(c: VerbClient, board: string, key: string): Promise<any> {
  return request(c, "GET", taskPath(board, key));
}

// isVersionConflict — the exact-code law: a 409 whose envelope carries
// VERSION_CONFLICT. Any other refusal is NOT this (it surfaces
// verbatim, never retried).
export function isVersionConflict(err: unknown): boolean {
  return err instanceof VerbError && err.status === 409 && err.code === "VERSION_CONFLICT";
}

// mutateOnce — the one-retry policy, the whole law (M13, LIA-349):
// apply the mutation; on a VERSION_CONFLICT exactly once, re-GET the
// row and re-apply with the fresh version. The second conflict (or any
// other refusal, or an undeterminable re-read) surfaces the error
// verbatim — no retry loops. `retried: true` rides the result ONLY on
// the retried path; a clean result carries no such field (its absence
// is the "nothing moved under you" signal). The payload is the wire
// JSON (any, as in the context hook's getJSON): the engine's Task
// object, plus the retried field.
export async function mutateOnce(
  c: VerbClient,
  board: string,
  key: string,
  version: number,
  apply: (v: number) => Promise<any>,
): Promise<any> {
  try {
    return await apply(version);
  } catch (err) {
    if (!isVersionConflict(err)) throw err; // every other refusal: verbatim
    const fresh = await getTask(c, board, key); // the one extra GET
    if (typeof fresh?.version !== "number") throw err; // undeterminable: the original conflict, verbatim
    const result = await apply(fresh.version); // the second attempt — the last
    return { ...result, retried: true };
  }
}

// PatchFields — the spec's patchTask body minus `version` (the verbs
// own the version: the caller's on the first attempt, the re-read's on
// the retry). Absent fields are unchanged on the engine side.
export type PatchFields = {
  status?: string;
  note?: string;
  priority?: number;
  reviewer?: string;
  labels?: string[];
  paths?: string[];
  artifacts?: Array<{ kind: string; ref: string; url?: string; body?: string }>;
  due?: string;
};

// taskPatch — the patch-shaped call: one patchTask operation under the
// one-retry policy. The result is the engine's Task object, plus
// `retried: true` when the version moved under the caller.
export function taskPatch(c: VerbClient, board: string, key: string, fields: PatchFields, version: number): Promise<any> {
  return mutateOnce(c, board, key, version, (v) => request(c, "PATCH", taskPath(board, key), { ...fields, version: v }));
}

// taskMove — the move: a patch that sets `status` (the spec has no
// separate move route), same policy. `note` rides along for the
// note-gated targets (a done move's evidence, a block's reason).
export function taskMove(c: VerbClient, board: string, key: string, to: string, version: number, note?: string) {
  const fields: PatchFields = { status: to };
  if (note !== undefined) fields.note = note;
  return taskPatch(c, board, key, fields, version);
}
