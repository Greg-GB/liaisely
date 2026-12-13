/**
 * The session remember (LIA-401): the page stores the server-side
 * SESSION — never the raw token — in localStorage. The old remember
 * modes (until-tab-close in sessionStorage, passphrase-encrypted via
 * WebCrypto) are retired: the session is revocable server-side and
 * 30-day-expiring, which is what the passphrase bought.
 *
 * Like the other web tests, this runs against the EMITTED dist/
 * (npm run build first): the pin is on the shipped bytes, not a source
 * copy. Node has no Web Storage, so the tests install a fake
 * localStorage and pin the storage contract: the write/read/clear
 * round-trip, non-session values reading as absent, and unavailable
 * storage degrading to memory-only (never throwing).
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import {
  clearSession,
  isSession,
  readSession,
  writeSession,
} from "../dist/remember.js";

// The emitted remember.js touches storage only inside try/catch, so a
// plain Map-backed fake stands in for the Web Storage API.
function fakeLocalStorage(): Storage {
  const m = new Map<string, string>();
  return {
    getItem: (k: string) => (m.has(k) ? m.get(k)! : null),
    setItem: (k: string, v: string) => void m.set(k, v),
    removeItem: (k: string) => void m.delete(k),
    clear: () => m.clear(),
    key: (i: number) => [...m.keys()][i] ?? null,
    get length() {
      return m.size;
    },
  } as unknown as Storage;
}

// The session store's key (the pin against key drift: a stored session
// is the user's data — a silent rename would strand every browser).
const KEY = "liaisely.board.session.v1";

function withStorage(run: () => void): void {
  const prev = (globalThis as { localStorage?: Storage }).localStorage;
  (globalThis as { localStorage?: Storage }).localStorage = fakeLocalStorage();
  try {
    run();
  } finally {
    if (prev === undefined) {
      delete (globalThis as { localStorage?: Storage }).localStorage;
    } else {
      (globalThis as { localStorage?: Storage }).localStorage = prev;
    }
  }
}

const SESS = "sess_abcd1234efgh5678ijkl9012mnop3456";

test("the session store round-trips", () => {
  withStorage(() => {
    assert.equal(readSession(), null);
    writeSession(SESS);
    assert.equal(readSession(), SESS);
    clearSession();
    assert.equal(readSession(), null);
  });
});

test("a stored value that is not a session reads as absent", () => {
  withStorage(() => {
    // The legacy token remember stored raw (or encrypted) tokens.
    // Anything under the session key that is not a sess_ id is dead
    // weight: readSession reports nothing, the page re-signs in, and a
    // token is never re-stored.
    globalThis.localStorage.setItem(KEY, "lia_deadbeef");
    assert.equal(readSession(), null);
    globalThis.localStorage.setItem(KEY, "v1|salt|iv|ct");
    assert.equal(readSession(), null);
  });
});

test("isSession marks the sess_ class and nothing else", () => {
  assert.ok(isSession(SESS));
  assert.ok(!isSession("lia_deadbeef"));
  assert.ok(!isSession("v1|salt|iv|ct"));
  assert.ok(!isSession(""));
  assert.ok(!isSession(null));
});

test("unavailable storage degrades to memory-only (never throws)", () => {
  // A storage-blocked browser: the Web Storage accessors throw. The
  // remember swallows it — the page keeps running, memory-only.
  const throwing = {
    getItem: () => {
      throw new Error("blocked");
    },
    setItem: () => {
      throw new Error("blocked");
    },
    removeItem: () => {
      throw new Error("blocked");
    },
  } as unknown as Storage;
  const prev = (globalThis as { localStorage?: Storage }).localStorage;
  (globalThis as { localStorage?: Storage }).localStorage = throwing;
  try {
    assert.equal(readSession(), null);
    writeSession(SESS); // must not throw
    clearSession(); // must not throw
  } finally {
    (globalThis as { localStorage?: Storage }).localStorage = prev;
  }
});
