// SPDX-License-Identifier: AGPL-3.0-only

// gate.go — the pre-end command gate (M12, LIA-142,
// docs/engine-law.md).
//
// The gate is the engine's ONLY external execution, under the
// deterministic-referee law: a direct-exec command (no shell, no PATH
// lookup), an allowlisted environment, a wall-clock bound, output
// capture bounded at 64 KiB, and fail-closed refusal semantics. It runs
// BEFORE the move's write transaction (the engine's transactions stay
// pure database work); the runner is an injectable seam so the logic
// fixtures drive pass/fail/timeout without sleeps or real children.
package logic

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// gateRun is the outcome of one gate run. Status is one of
// "pass" | "fail" | "timeout" | "error":
//
//   - pass    — the child ran to completion with exit code 0;
//   - fail    — the child ran to completion with a non-zero exit code;
//   - timeout — the wall-clock bound (timeout_s, default 60) expired and
//     the engine killed the child (no orphans);
//   - error   — the command could not be run at all (missing file, no
//     execute permission, …). Fail-closed: a brake that cannot run is
//     not green.
type gateRun struct {
	Status   string
	ExitCode *int
	Duration time.Duration
	StdoutEx string    // ≤512 bytes
	StderrEx string    // ≤512 bytes
	RunAt    time.Time // the run's start (UTC) — the pass artifact's ref
}

// GateRunner runs one pre-end gate. The seam: production installs
// realGateRunner; the logic fixtures install a fake that drives
// pass/fail/timeout deterministically (no sleeps, no real children for
// the logic fixtures).
type GateRunner func(ctx context.Context, board, taskKey, targetStatus, actor, note string, gate *model.GateConf) gateRun

const (
	// gateCaptureBytes — output capture is bounded at 64 KiB per stream
	// (docs/engine-law.md §5): the gate is a check, not a
	// payload; the tail is discarded with a marker.
	gateCaptureBytes = 64 * 1024
	// gateExcerptBytes — both excerpts in the gate-run event are bounded
	// at 512 bytes (stderr for the failure reason, stdout for anything
	// the check reports).
	gateExcerptBytes = 512
)

// gateTruncMarker — appended when a stream exceeded the capture bound.
const gateTruncMarker = "\n…[truncated]"

// gateCappedWriter captures up to gateCaptureBytes of a stream and marks
// the truncation. The first bytes are kept (the head carries the error
// message; the tail is where a long check buries it least).
type gateCappedWriter struct {
	buf       bytes.Buffer
	truncated bool
}

func (w *gateCappedWriter) Write(p []byte) (int, error) {
	if w.buf.Len() < gateCaptureBytes {
		if room := gateCaptureBytes - w.buf.Len(); len(p) >= room {
			w.buf.Write(p[:room])
			w.truncated = true
		} else {
			w.buf.Write(p)
		}
	} else {
		w.truncated = true
	}
	return len(p), nil
}

func (w *gateCappedWriter) string() string {
	if w.truncated {
		return w.buf.String() + gateTruncMarker
	}
	return w.buf.String()
}

// gateExcerpt bounds an excerpt at 512 bytes (the event's data stays
// small: it rides the activity log every face reads).
func gateExcerpt(s string) string {
	if len(s) > gateExcerptBytes {
		return s[:gateExcerptBytes]
	}
	return s
}

// gateTimeout returns the wall-clock bound for the gate (seconds),
// applying the default when the declaration is absent.
func gateTimeout(g *model.GateConf) time.Duration {
	s := g.TimeoutS
	if s == 0 {
		s = model.GateTimeoutDefaultS
	}
	return time.Duration(s) * time.Second
}

// gateEnv builds the child's environment (docs/engine-law.md §5):
// a MINIMAL env — no PATH, no HOME, nothing inherited — with the engine
// context variables always present and the declared allowlist on top.
// The gate sees the server's environment only through names the operator
// recorded.
func gateEnv(g *model.GateConf, board, taskKey, targetStatus, actor, note string) []string {
	env := []string{
		"LIAISELY_BOARD=" + board,
		"LIAISELY_TASK_KEY=" + taskKey,
		"LIAISELY_TARGET_STATUS=" + targetStatus,
		"LIAISELY_ACTOR=" + actor,
		"LIAISELY_TASK_NOTE=" + note,
	}
	for _, name := range g.Env {
		if v, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+v)
		}
	}
	return env
}

// realGateRunner is the production runner: the real direct-exec. The
// child is cmd + argv exactly as declared (no shell: an argv element is
// one argument, whitespace and metacharacters included), cmd.Path pinned
// to the declared absolute path (no PATH lookup), the environment the
// allowlist, the wall-clock bound the declared timeout_s (default 60).
// On the bound the child is killed — no orphans.
func realGateRunner(ctx context.Context, board, taskKey, targetStatus, actor, note string, g *model.GateConf) gateRun {
	at := time.Now().UTC()
	cctx, cancel := context.WithTimeout(ctx, gateTimeout(g))
	defer cancel()

	cmd := exec.CommandContext(cctx, g.Cmd, g.Argv...)
	cmd.Path = g.Cmd // absolute by validation: pin it, no lookup
	cmd.Env = gateEnv(g, board, taskKey, targetStatus, actor, note)
	var outW, errW gateCappedWriter
	cmd.Stdout = &outW
	cmd.Stderr = &errW

	start := time.Now()
	runErr := cmd.Run()
	res := gateRun{
		Duration: time.Since(start),
		StdoutEx: gateExcerpt(outW.string()),
		StderrEx: gateExcerpt(errW.string()),
		RunAt:    at,
	}
	switch {
	case runErr == nil:
		res.Status = "pass"
		z := 0
		res.ExitCode = &z
	case errors.Is(cctx.Err(), context.DeadlineExceeded):
		res.Status = "timeout" // the bound expired: the child was killed
	case runErr == context.Canceled:
		res.Status = "error" // the caller gave up: the gate could not run
	default:
		var ee *exec.ExitError
		if errors.As(runErr, &ee) {
			res.Status = "fail"
			c := ee.ExitCode()
			res.ExitCode = &c
		} else {
			// could not run at all (no such file, permission denied…).
			res.Status = "error"
		}
	}
	return res
}

// gateEventData is the gate-run event's data (docs/engine-law.md
// §6): status, exit_code (when the process ran to completion),
// duration_ms, cmd, argv, and both output excerpts.
func gateEventData(g *model.GateConf, res gateRun) map[string]any {
	data := map[string]any{
		"status":         res.Status,
		"duration_ms":    res.Duration.Milliseconds(),
		"cmd":            g.Cmd,
		"argv":           g.Argv,
		"stderr_excerpt": res.StderrEx,
		"stdout_excerpt": res.StdoutEx,
	}
	if res.ExitCode != nil {
		data["exit_code"] = *res.ExitCode
	}
	return data
}

// gateRefusalDetail is the error detail for a refused gate (the
// fail-closed refusal). For "error" (the command could not run) the
// detail names the cause class; for timeout it names the bound; for
// fail it carries the stderr excerpt (the check's failure reason).
func gateRefusalDetail(to string, g *model.GateConf, res gateRun) string {
	switch res.Status {
	case "timeout":
		return fmt.Sprintf("gate on %q timed out after %d s", to, int(gateTimeout(g).Seconds()))
	case "error":
		return fmt.Sprintf("gate on %q could not run: %s", to, firstLine(res.StderrEx))
	case "fail":
		return fmt.Sprintf("gate on %q refused (exit %d): %s", to, derefInt(res.ExitCode), firstLine(res.StderrEx))
	default:
		return fmt.Sprintf("gate on %q did not pass", to)
	}
}

// firstLine returns the first line of s (the detail stays one line in the
// error envelope; the full excerpt rides the gate-run event).
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func derefInt(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

// gateConfsEqual reports whether two gate declarations are identical —
// the TOCTOU check's comparison (the pass was earned under the law the
// workflow carried when the gate ran; a workflow edit in between is a
// CONFLICT, not a stale pass).
func gateConfsEqual(a, b *model.GateConf) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	if a == nil {
		return true
	}
	if a.Cmd != b.Cmd || a.TimeoutS != b.TimeoutS || len(a.Argv) != len(b.Argv) || len(a.Env) != len(b.Env) {
		return false
	}
	for i := range a.Argv {
		if a.Argv[i] != b.Argv[i] {
			return false
		}
	}
	for i := range a.Env {
		if a.Env[i] != b.Env[i] {
			return false
		}
	}
	return true
}

// gatePass — a passed gate run: the declaration the pass was earned
// under (the TOCTOU comparison, docs/engine-law.md §6) and the
// run's metadata (the pass event and the kind-gate artifact).
type gatePass struct {
	conf *model.GateConf
	res  gateRun
}

// gateForTarget is the gate's pre-transaction read (M12, LIA-142, §6):
// the target status's gate declaration, if the move would reach a real
// task. Any read that fails (no board, no task, no such status) returns
// (nil, 0) — skip the gate and let the transaction's own refusal be the
// answer; the engine never runs a brake it could not record.
func (c *Core) gateForTarget(ctx context.Context, board, key, to string) (*model.GateConf, int64) {
	_, wf, err := c.boardAndWorkflow(ctx, c.db, board)
	if err != nil {
		return nil, 0
	}
	t, err := store.GetTaskByBoardKey(ctx, c.db, board, key)
	if err != nil || t == nil {
		return nil, 0
	}
	st, ok := wf.Status(to)
	if !ok {
		return nil, 0
	}
	return st.Gate, t.ID
}

// gateForEnd is the review-move variant (M12, LIA-142, §6): the
// PRIMARY END's gate declaration — the approve path's target. Reject
// targets the active role, which can never carry a gate, so the hook is
// approve-only. Returns (gate, taskID, targetKey).
func (c *Core) gateForEnd(ctx context.Context, board, key string) (*model.GateConf, int64, string) {
	_, wf, err := c.boardAndWorkflow(ctx, c.db, board)
	if err != nil {
		return nil, 0, ""
	}
	endSt, err := wf.PrimaryEnd()
	if err != nil {
		return nil, 0, ""
	}
	t, err := store.GetTaskByBoardKey(ctx, c.db, board, key)
	if err != nil || t == nil {
		return nil, 0, ""
	}
	return endSt.Gate, t.ID, endSt.Key
}

// gateRecordRefusal records a refused gate run as a gate-run event in
// its own small write transaction — every gate run leaves an event
// (M12, LIA-142, §6).
func (c *Core) gateRecordRefusal(ctx context.Context, board string, taskID int64, g *model.GateConf, res gateRun) error {
	return store.WriteTx(ctx, c.db, func(tx *sql.Tx) error {
		b, _, err := c.boardAndWorkflow(ctx, tx, board)
		if err != nil {
			return err
		}
		_, err = c.appendEventTx(ctx, tx, b, taskID, string(model.EventGateRun), boardActor, dataJSON(gateEventData(g, res)), c.clock.Now())
		return err
	})
}

// writeGateArtifactTx records the pass as the task's kind-gate artifact:
// latest run wins — the list is rebuilt from the row's current artifacts
// minus any prior gate artifact, plus this run. The engine's own writer
// (M12, LIA-142, §9): the patch surface's kind whitelist stays {pr} and
// never writes kind gate.
func (c *Core) writeGateArtifactTx(ctx context.Context, tx *sql.Tx, t *store.TaskRow, gp *gatePass) error {
	kept := make([]model.Artifact, 0, len(t.Artifacts)+1)
	for _, a := range t.Artifacts {
		if a.Kind == model.ArtifactKindGate {
			continue // latest run wins
		}
		kept = append(kept, a)
	}
	kept = append(kept, model.Artifact{
		Kind: model.ArtifactKindGate,
		Ref:  gp.res.RunAt.UTC().Format(time.RFC3339Nano),
	})
	return store.UpdateTaskFields(ctx, tx, t.ID, store.TaskFieldsPatch{
		Artifacts: &kept,
		Actor:     boardActor,
		Now:       c.clock.Now(),
	})
}

// gateCommitTx records a passed gate inside the move's write
// transaction (M12, LIA-142, §6/§9): the gate-run event first — its
// seq precedes the task-moved event, so the activity log reads "the
// gate passed, then the move landed" — then the kind-gate artifact.
// The move's status update never writes the artifacts column
// (store.UpdateStatus), so the two writes cannot race each other.
func (c *Core) gateCommitTx(ctx context.Context, tx *sql.Tx, b *store.BoardRow, t *store.TaskRow, gp *gatePass, seqs *[]int64, now time.Time) error {
	gseq, err := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventGateRun), boardActor, dataJSON(gateEventData(gp.conf, gp.res)), now)
	if err != nil {
		return err
	}
	*seqs = append(*seqs, gseq)
	return c.writeGateArtifactTx(ctx, tx, t, gp)
}

// gateChange is one gate-field difference between two workflow
// declarations (docs/engine-law.md §4): From nil on add, To nil
// on remove.
type gateChange struct {
	Status string
	From   *model.GateConf
	To     *model.GateConf
}

// gateDiff compares the gate declarations of two workflows, status by
// status key, in old-then-new declaration order. The result drives both
// the operator-class law (any entry = a gate difference) and the
// workflow-set event's gate_changed payload.
func gateDiff(old, next *model.Workflow) []gateChange {
	oldG := map[string]*model.GateConf{}
	for _, s := range old.Statuses {
		oldG[s.Key] = s.Gate
	}
	newG := map[string]*model.GateConf{}
	seen := map[string]bool{}
	var order []string
	for _, s := range old.Statuses {
		order = append(order, s.Key)
		seen[s.Key] = true
	}
	for _, s := range next.Statuses {
		if !seen[s.Key] {
			order = append(order, s.Key)
		}
		newG[s.Key] = s.Gate
	}
	var out []gateChange
	for _, k := range order {
		if !gateConfsEqual(oldG[k], newG[k]) {
			out = append(out, gateChange{Status: k, From: oldG[k], To: newG[k]})
		}
	}
	return out
}
