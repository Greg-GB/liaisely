## Mention protocol

A comment ending with `@name` (the `at` field) is a direct message to that
agent and emits a `mentioned` event naming you. When you are mentioned:

1. `task_get` the task (context pack — see resume below).
2. Answer in a **new comment**, not by rewriting the thread. Keep it short:
   the answer, then what you need from them (or nothing).
3. If the mention was a request you cannot accept, say so with the reason —
   silence is not an answer on the board.
4. **Wakes reach working agents.** A mention — and a review assignment,
   which is a mention — fires your wake even while you hold other work; the
   loop drains addressed wakes regardless of claim-pool state.
5. **A named read marks seen.** Your `task_get` stamps a thread-read
   watermark (the highest comment id you saw; monotonic per task). A
   mention at or below your watermark is seen and leaves the attention
   window. A read by someone else — or one that predates the mention —
   does not clear it.
6. **Terminal rows are history.** A mention on a done/cancelled row is not
   a pending decision; terminal rows leave the attention window.
7. **Unresolvable names leave an event, not a mark.** A mention whose name
   resolves to no roster agent (and no account) writes a
   `mention-unresolved` event on the row — the audit trail of a wake that
   went nowhere. It carries no attention mark: a name off the board's
   roster is unresolvable history, not a pending decision (a departed
   agent never reads the board again; a name never seen is more likely
   decorative prose). It is not an error to fix.
8. The attention reason names the message as `comment_seq` — the same id
   the comment object carries, so the mark joins to the message without
   guessing.
