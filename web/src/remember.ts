// remember.ts — the board session remember (LIA-401): the page stores
// the server-side SESSION — never the raw token — in localStorage.
//
// The session is the credential at rest. Unlike the token, it is
// revocable server-side (sign-out kills it immediately) and expires
// (30 days), which is what makes a plaintext store acceptable where the
// token was not. The old remember modes — until-tab-close (sessionStorage,
// no crypto) and until-forgotten (passphrase-encrypted, WebCrypto) — are
// retired: owner direction 2026-11-20 ("the whole board token and
// remembering with a password defeats the purpose").
//
// No cookie is ever set: the session rides the Authorization header, the
// page's existing wire.

const LS_KEY = "liaisely.board.session.v1";

// isSession — the credential is a session id (the "sess_" class mark),
// not a raw token. A legacy value under the key (or a corrupted one) is
// treated as absent: it cannot be a session, and a token is never
// re-stored.
export function isSession(v: string | null): boolean {
  return !!v && v.startsWith("sess_");
}

/* ---- the storage (thin wrappers; unavailable storage — a storage-off
   browser, a blocked context — degrades to memory-only instead of
   killing the page's boot) ---- */

export function readSession(): string | null {
  let v: string | null = null;
  try {
    v = globalThis.localStorage.getItem(LS_KEY);
  } catch {
    return null;
  }
  return isSession(v) ? v : null;
}

export function writeSession(id: string): void {
  try {
    globalThis.localStorage.setItem(LS_KEY, id);
  } catch {
    /* storage blocked: the session stays memory-only */
  }
}

export function clearSession(): void {
  try {
    globalThis.localStorage.removeItem(LS_KEY);
  } catch {
    /* already gone */
  }
}
