import { readFileSync } from "node:fs";

export interface LiaiselyConfig {
  /** Board server base URL, trailing slashes stripped. */
  url: string;
  /** Board key. Optional: auto-resolved when the server holds exactly one board. */
  board?: string;
  /** Agent identity. Optional: scopes the actor on attention/summary reads. */
  agent?: string;
  /** The personal (locked-identity) bearer token. */
  token: string;
  /** Opt-in: run the resident watcher (push wakes). Default OFF — the watcher
   *  holds a long-poll and injects into the live session, so it starts only on
   *  an explicit watch:true (config) or a truthy LIAISELY_WATCH. */
  watch: boolean;
}

/** Shape of the optional JSON config file (LIAISELY_CONFIG). */
export interface ConfigSource {
  url?: string;
  board?: string;
  agent?: string;
  /** Token value inline. */
  token?: string;
  /** Path to a file containing the token (the recommended secret home). */
  tokenFile?: string;
  /** Opt-in the resident watcher (see LiaiselyConfig.watch). */
  watch?: boolean;
}

/**
 * Parse the LIAISELY_WATCH env value into a decision. Recognized truthy:
 * 1/true/on/yes; recognized falsy: 0/false/off/no (case-insensitive). Unset or
 * unrecognized returns undefined — "no decision from the env," so the config
 * file's `watch` (or the off default) decides. Fail-closed: the watcher never
 * starts on an ambiguous value.
 */
export function parseWatchFlag(v: string | undefined): boolean | undefined {
  const s = (v || "").trim().toLowerCase();
  if (!s) return undefined;
  if (s === "1" || s === "true" || s === "on" || s === "yes") return true;
  if (s === "0" || s === "false" || s === "off" || s === "no") return false;
  return undefined;
}

/**
 * Resolve the board client config from environment variables and an optional
 * JSON config file. There are NO defaults anywhere: every value must come
 * from the environment (`LIAISELY_*`) or the config file (`LIAISELY_CONFIG`),
 * and a missing value is a fail-closed error that names the key.
 *
 * Precedence, per key: environment variable > config file.
 *
 *   LIAISELY_URL         board server base URL (required)
 *   LIAISELY_TOKEN       token value
 *   LIAISELY_TOKEN_FILE  path to a file containing the token
 *   LIAISELY_BOARD       board key (optional; single-board servers auto-resolve)
 *   LIAISELY_AGENT       agent identity (optional)
 *   LIAISELY_WATCH       opt-in the resident watcher: "1"/"true"/"on"/"yes"
 *                        (default OFF — the watcher holds a long-poll and
 *                        injects into your live session; it must be asked for)
 *   LIAISELY_CONFIG      path to a JSON file: {url, board, agent, token, tokenFile, watch}
 *
 * `readText` is injectable so the resolver is unit-testable without a disk.
 */
export function resolveConfig(
  env: Record<string, string | undefined> = process.env,
  readText: (path: string) => string = (p) => readFileSync(p, "utf8"),
): LiaiselyConfig {
  let file: ConfigSource = {};
  const fileSource = (env.LIAISELY_CONFIG || "").trim();
  if (fileSource) {
    try {
      file = JSON.parse(readText(fileSource)) as ConfigSource;
    } catch (err) {
      throw new Error(
        `LIAISELY_CONFIG (${fileSource}) is not valid JSON: ${(err as Error).message}`,
      );
    }
  }

  const pick = (e: string | undefined, f?: string): string | undefined => {
    const a = (e || "").trim();
    if (a) return a;
    const b = (f || "").trim();
    return b || undefined;
  };

  const url = pick(env.LIAISELY_URL, file.url);
  if (!url) {
    throw new Error(
      "LIAISELY_URL is not set — set the env var (or `url` in the LIAISELY_CONFIG file) " +
        "to the board server base URL, e.g. http://<board-host>:8790.",
    );
  }

  let token = pick(env.LIAISELY_TOKEN, file.token);
  const tokenFile = pick(env.LIAISELY_TOKEN_FILE, file.tokenFile);
  if (!token && tokenFile) {
    try {
      const t = readText(tokenFile).trim();
      if (t) token = t;
    } catch {
      throw new Error(
        `LIAISELY_TOKEN_FILE (${tokenFile}) is not readable — write the personal token there, or set LIAISELY_TOKEN.`,
      );
    }
  }
  if (!token) {
    throw new Error(
      "No board token — set LIAISELY_TOKEN, or LIAISELY_TOKEN_FILE to a file containing the " +
        "personal token (or `token` / `tokenFile` in the LIAISELY_CONFIG file).",
    );
  }

  // watch: opt-in, off by default. Precedence matches the other keys — the env
  // var wins when it carries a decision; else the config file's `watch`; else
  // off. The watcher injects into the live session, so an absent or ambiguous
  // value never starts it.
  const watchEnv = parseWatchFlag(env.LIAISELY_WATCH);
  const watch = watchEnv !== undefined ? watchEnv : file.watch === true;

  return {
    url: url.replace(/\/+$/, ""),
    board: pick(env.LIAISELY_BOARD, file.board),
    agent: pick(env.LIAISELY_AGENT, file.agent),
    token,
    watch,
  };
}
