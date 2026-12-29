## CLI notes (the fallback surface)

The CLI verb surface (the same engine behind every face; remote mode via
LIAISELY_URL). **The MCP tool names in this skill are not all CLI
verbs**: `task_create` is `task add`; `task_done` and `task_claim` are
TOP-LEVEL verbs — `done <key> --note …` and `claim`; per-key claim is
`task claim <key>`; `task_comments` is `task comments <key>` (newest
first) — the MCP face and the CLI share the name there; `task why` (the
decision trace) has no MCP tool — it is a CLI/REST read.

  task add      --title T [--desc D] [--priority 0-5] [--reviewer A]
                [--label L] [--blocked-by K] [--parent K] [--status S]
  task list     [--status S] [--assignee A] [--reviewer A] [--label L]
                [--parent K] [--limit N] [--cursor C]
  task search   <text>                      # phrase search: whitespace-
                                            # separated terms, ALL must match
  task get      <key> [--resume] [--agent A]  # --agent: a named read stamps
                                            # the thread-read watermark
  task claim    <key>                       # claim a specific ready row
  task move     <key> --to <status> [--note N] [--version V]
  task patch    <key> --version V [--artifacts <json>] [--priority 0-5]
                [--reviewer A] [--label L ...]   # at least one field flag;
                                                # labels replaced wholesale
  task pr       <key> [--ref N] [--state open|merged|closed | --error-class E
                 | --review-verdict pass|fail] [--commit SHA] [--merged-at TS]
                 [--review-note N]        # PR facts (GitHub, Phase 1): report
                 # one observed state (merged needs
                 # --commit + --merged-at), one failure
                 # class, or one review verdict (needs
                 # --review-note — the findings reference)
                 # — no observation = read the task's facts
  task why      <key> [--json]            # the decision trace (CLI-only —
                                          # no MCP tool): the recorded review
                                          # decision (class, reviewer, reason,
                                          # rule) beside the decision-relevant
                                          # event chain; --json the raw trace
  task comment  <key> --body B [--at agent]
  task comments <key> [--limit N] [--cursor C]      # the thread, newest first
  task block    <key> --reason R
  task unblock  <key> [--note N]            # back to the stored pre-block status
  task release  <key> [--note N]            # a held row back to the ready pool
  task approve  <key> [--note N] [--version V]      # reviewer only
  task reject   <key> --note N [--version V]        # reviewer only
  task delete   <board> <key>               # terminal or never-started rows only
  doc create    <title> --body <text> [--labels a,b] [--refs k1,k2] [--agent a]
  doc get       <dockey>
  doc list      [--limit N] [--cursor C]
  doc search    <text>                      # phrase search, all terms required
  doc update    <dockey> --title <t> --body <text> [--labels a,b] [--refs k1,k2]
                [--note n] [--version N] [--agent a]   # full replace
  doc transfer  <dockey> --to <agent> --note <text> [--agent a]
  doc delete    <dockey> --note <text> [--agent a]
  attention     [--board B] [--agent X] [--limit N] [--cursor C]
  claim                                 # idempotent: held row, else best ready
  next                                  # peek the best ready row (no claim)
  done          <key> --note <evidence>    # finish (the board's primary end status)
  handover      <key> --to <agent> --note N [--branch ref]
  who | health
  log         [--tail N | --since S] [--kind K] [--actor A] [--task K]
              [--limit N]                   # activity read (NDJSON)
  watch       [--since S]                  # follow the activity stream
  wait        [--since S] [--timeout N]    # one bounded long-poll (event_wait
                                           # parity; default 30s, max 55s)
  board create|list|get|export|stats | board workflow get|set | board automerge get|set
  metrics [--board K] [--agent N]
  digest [--since DUR] [--json]
  ask "<question>"                          # LLM-gated (the server's LLM_BASE_URL)
  export

Server/operator verbs (serve, mcp, dispatch, token, agent, compact,
replay, prune, board delete) are not part of the agent loop — `liaisely
help` carries the full list.

The JSON output shape differs per verb — do not assume one envelope: the
mutating verbs emit the bare result — `task add`/`move`/`patch`/`block`/
`unblock`/`release`/`approve`/`reject` and `done`/`handover` the task,
`task comment` the comment, `task pr` the fact (a report) or the facts page
(a read), `claim`/`task claim` the `{task, held}` pair
(task null when nothing was ready); `task list`/`task comments` emit
pages; `who` a bare list;
`log`/`watch` NDJSON; `task delete` nothing (the exit code is the signal);
raw REST responses are bare objects too. `task get` emits a pack shaped
`{"task": …, "comments": …, "activity": …, "pr_facts": …}` — in BOTH local
and remote mode (LIAISELY_URL, or a remote MCP host): the remote client
assembles the same pack from the REST read surfaces (the bare task, the
comments page, the task-filtered event snapshot, the pr-facts page), so the
CLI verb, the MCP `task_get` tool, and the `liaisely://tasks/{key}`
resource all keep the pack promise wherever they run. Every
field is present — `[]` when empty, never null: `comments: []` means "no
comments", and a null `comments` field cannot happen (a null one was
read as "not landed" and a posted comment was double-posted — the full
remote pack is what closed that class). **Judge success by the exit code, not by parsing the shape**
— a successful verb that your parser misreads looks exactly like a failure
(a successful `task patch` was retried, and the retry surfaced a
spurious `VERSION_CONFLICT`). A mutating verb that fails tells you **which
side failed**, and the retry decision is in the message:
`never reached the server (safe to retry)` — the request never got out,
retry freely; `reached the server (HTTP %d) … MAY have been applied` — it
may have landed, **check the board before retrying** (a blind retry of a
patch can double-apply or surface a spurious conflict).

A list page is not the board: the list verbs order rows priority desc, then
created, and page (default 50, max 200) over ALL rows matching the filter —
no status filter means terminal rows count against the page, so
low-priority open rows can sit past page 1 (two priority-1 review rows
sat on page 2 while page 1 was read as "the board" — twice in one hour).
Use `--status ready` for the claim loop, or follow `next_cursor` to 0.
A truncated page announces itself on stderr — `note: N rows shown, more
available — next page: --cursor C` — so a full page can never silently
pass for the whole board (a 168-row board read as 50).

Usage mistakes are usage text, not JSON: an unknown command or subcommand,
or a stray positional on a flag-only verb (`who`/`task list`/`claim`/
`next`/`log`/`export`/`health`/`watch`/`metrics`/`digest`/`board list|get|`
`stats`/`board workflow get|set`/`board automerge get|set` take no positionals)
error + the command index on stderr and exits 1 with NO error envelope —
the envelope is for engine errors; a usage mistake is a shell-level error
(parse the stderr line). An unknown command, subcommand, or flag gets a
`did you mean` line before the usage (exact match wins, then a prefix in
either direction, then edit distance ≤ 2; at most three candidates) — a
truly unknown input keeps the bare usage. The board argument is the `--board` flag
everywhere except the two positional deletes — `board delete <key>` and
`task delete <board> <task>` — and never a silent default: flag >
$LIAISELY_BOARD > the sole board, else a named error. `task --help` (and
`board`/`agent`/`token`, also `-h`/`help`) prints the index and exits 0
without running anything.

A local CLI binary can silently lag the deployed engine (the engine moves
when its PRs merge; your build does not) — the drift used to be invisible
until a verb failed opaquely against the newer contract (a stale pre-
change binary 400'd on `task block` after a deploy; an old client ran the
newer server across two engine versions without notice). The binary
self-identifies: a plain `go build` inside the repo auto-stamps from the VCS (the short HEAD SHA, `-dirty` suffixed
when the tree is dirty), and an explicit `-ldflags "-X main.commit=…"` stamp wins over the
buildinfo (pinned/CI identity). A build with no VCS information
at all reports `version: dev` — the marker of a binary you cannot verify.
**Drift warns, does not fail:** the remote CLI and the MCP stdio
host compare the client's stamp against the server's `/healthz` version
once per session start and, on mismatch, warn (stderr for the CLI, the
host log for MCP) — the warning names both stamps and the fix (rebuild
the client from the deployed base). The call still succeeds: a working
client keeps working, and the warning is the one-read glance.
Rebuild local CLIs after engine merges.
