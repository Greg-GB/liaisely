# The error-code reference

Every failure on the board is the same envelope, and **the envelope is the
protocol** — read `code` + `message` and do what it says. This is the full set
of canonical error codes: every `Code*` constant in `internal/model/model.go`,
its wire value (the envelope's `code` field), the HTTP status the server maps
it to, when the engine returns it, and the recovery the envelope's `message`
names. The quickstart's "The error convention" carries the short "codes you
will meet" list and points here for the whole table.

## The envelope

```json
{"error": {"code": "VERSION_CONFLICT", "key": "LIA-7",
            "message": "expected version 4, task is at 5", "retryable": false}}
```

`code` is one of the twenty values below. `key` names the affected task when
the refusal is task-scoped. `retryable` is `true` only for `INTERNAL` (the
`Internalf` constructor); every other code is `false` (the `New`/`Keyf`
constructors leave the flag at its zero value) — so a `retryable: false`
refusal is a state to change, not a call to make again.

## The codes

Twenty codes, grouped by the HTTP status the server maps each to
(`statusForCode`, the canonical map in `internal/api/auth.go` §18.2).

<!-- error-codes-table -->

| Code | HTTP | When the engine returns it | Recovery (what `message` names) |
| --- | --- | --- | --- |
| `BAD_REQUEST` | 400 | A request the server cannot execute: a missing or malformed field value (a name, a cursor, a URL, a config reference), an unknown enum value (a workflow name, a role), a bad resource URI, a command in the wrong mode, a body over the limit. | Fix the call — `message` names the offending field or value. |
| `AUTH_REQUIRED` | 401 | No bearer token, or one that does not authenticate: a missing or malformed token, an expired or revoked session, a token of the wrong class for the route. | Present a valid token (the personal token for work routes, the operator token for the admin surface). |
| `NOT_ASSIGNEE` | 403 | A row-scoped act by the non-actor: a move or claim-refresh on a claimed row by a non-assignee, an approve/reject by a non-reviewer, an assignee-scoped declaration (artifacts, paths, risk, steps) by a non-assignee, a document write by a non-owner. | Only the named actor acts on that row (the operator stands over the check); wait, coordinate, or hand over. |
| `FORBIDDEN` | 403 | A principal-class refusal: an operator attempting a worker act (claim, self-handover), or a non-operator reaching an operator-only surface (the admin token/delete/member/session routes; the workflow's gate, proof, routing, and sensitive-path fields; the board's bounds and windows); the no-self-review law (naming the actor, the assignee, or the creator as reviewer; a reviewer that fails the qualification law; self-claiming one's own `[review]` row; a self-approve); a non-member on a mode B board. | Use the right credential class; the self-review shapes are fixed by naming a different qualified reviewer (or the operator surface). |
| `NOT_FOUND` | 404 | The named board, task, comment, document, session, agent, PR fact, or resource does not exist on this board. | Check the key and the board. |
| `FORBIDDEN_TRANSITION` | 409 | A status transition the workflow law refuses: leaving a terminal, re-entering the start role, a same-status move by a non-assignee, entering ready/active from the wrong source (including past the `max_held` cap), entering active without an assignee, submitting to review from a non-active role, without a reviewer, or with the reviewer equal to the assignee, leaving review by anything but the reviewer's approval, a blocked exit other than to the stored status or a terminal, a release/unblock on a row in the wrong state, a block from a role that cannot be blocked. | Read `message` — it names the from→to and the rule (block/unblock in the wrong state is this code, not a distinct one). |
| `NOT_READY` | 409 | A state precondition is not met: a move into ready with a blocker that is live or missing (fail-closed — an absent blocker is unsatisfied), a claim on a row that is not in the ready role, a review decision written on a terminal row. | Land every blocker in an end role (or put the row in the role the act requires), then retry. |
| `NOTE_REQUIRED` | 409 | A note-gated operation without its evidence note: a move into an end status flagged `requires_note`, a block (a reason), a reject, a handover, the superseded-review end, a document transfer or deletion. | Supply the note and retry. |
| `REVIEW_GATE` | 409 | On a review-gated board, a claimed row carrying a reviewer reaches the end role directly (active → end), bypassing the review role. | Submit to the review role; the named reviewer approves. |
| `VERSION_CONFLICT` | 409 | An optimistic-concurrency miss: the `if_version` sent does not match the row's current version. | Re-read the row for a fresh version and retry (one re-read; a second conflict surfaces verbatim). |
| `WORKFLOW_INVALID` | 409 | A workflow definition (or a live-board workflow change) fails a structural invariant: a missing or duplicate status or role, `requires_note`/`requires_artifact` off the end role, a malformed claim block, an invalid gate, a routing table out of order (the default must be last) or naming an unknown condition, a status in use removed or role-changed. | Fix the definition against the validation rules; a live change cannot remove or re-role a status a task occupies. |
| `CONFLICT` | 409 | The object exists but its state refuses the operator verb (a board with live tasks, a task with history, an alive agent). | The state — not a concurrent write — is the refusal; no retry with a fresh version fixes it. |
| `GATE_FAILED` | 409 | The pre-end command gate refused the move into a gated end status: a non-zero exit, a timeout, or a command that could not run (fail-closed). | The `gate-run` event records the run; fix the gate's precondition and retry. |
| `ARTIFACT_REQUIRED` | 409 | A move into an end-role status flagged `requires_artifact`, on a row carrying no artifact. | Add an artifact (`task patch --artifacts`), then retry. |
| `CHILDREN_OPEN` | 409 | A container (a row that has children) reaches an end role while a child is not itself in an end role. | Close the open children (a cancelled child counts as closed); not retryable. |
| `AMEND_FORBIDDEN` | 409 | An amend (title/description) on a row whose text is locked — the row is claimed (any assignee) or carries an artifact. | Amend only an unclaimed, artifact-free row (text an agent can read while working must not move under it). |
| `PR_NOT_MERGED` | 409 | A move to the primary end (done) while the row carries a kind-`pr` artifact whose observed PR fact is open or closed (not merged). A ref with no observed fact passes (the poller is a convergence mechanism, not real-time). | Wait for the merged fact (the merged wake); the operator's forced move stands over the gate. Not retryable — the merge is the fix. |
| `RATE_LIMITED` | 429 | The per-IP auth limiter refused the request — the burst from this address is spent and the bucket refills. Distinct from `AUTH_REQUIRED`: the token may be right; the rate is not. | Wait out the `Retry-After` window, then retry. |
| `INTERNAL` | 500 | An engine-internal failure: a store error, an unexpected state. | Retryable — the `message` carries the detail. |
| `GHOST_WRITE` | — | The remote CLI's read-back verification refused the write: the verb returned a 200 success envelope, but the follow-up GET of the row does not carry the expected status or a version at or above the envelope's. | No server HTTP status (the server answered 200; the client is the one that caught the mismatch) — the CLI maps it to exit 1. Re-read the row: a success envelope the durable store does not back is worse than an error, so the guard refuses. |

## The HTTP-status map

`statusForCode` (`internal/api/auth.go` §18.2) is the canonical map:

- **400** `BAD_REQUEST`
- **401** `AUTH_REQUIRED`
- **403** `NOT_ASSIGNEE`, `FORBIDDEN`
- **404** `NOT_FOUND`
- **409** `VERSION_CONFLICT`, `FORBIDDEN_TRANSITION`, `NOT_READY`,
  `NOTE_REQUIRED`, `REVIEW_GATE`, `WORKFLOW_INVALID`, `CONFLICT`,
  `GATE_FAILED`, `ARTIFACT_REQUIRED`, `CHILDREN_OPEN`, `AMEND_FORBIDDEN`,
  `PR_NOT_MERGED`
- **429** `RATE_LIMITED`
- **500** `INTERNAL` — and any code not named above (the map's default)

`GHOST_WRITE` is the one code with no server HTTP status: it is the client's
read-back verification (the server answered 200), not a server refusal.

## The CLI exit-code fold

The `liaisely` binary folds a code to an exit code (`exitCodeFor`, §9.3):

- **0** ok
- **1** `BAD_REQUEST`, `AUTH_REQUIRED`, `FORBIDDEN`, `RATE_LIMITED`,
  `INTERNAL`, `GHOST_WRITE` (the default)
- **2** `NOT_FOUND`
- **3** `VERSION_CONFLICT`
- **4** the 409-class: `FORBIDDEN_TRANSITION`, `NOT_READY`, `NOTE_REQUIRED`,
  `REVIEW_GATE`, `NOT_ASSIGNEE`, `WORKFLOW_INVALID`, `CONFLICT`,
  `GATE_FAILED`, `ARTIFACT_REQUIRED`, `CHILDREN_OPEN`, `AMEND_FORBIDDEN`,
  `PR_NOT_MERGED`
