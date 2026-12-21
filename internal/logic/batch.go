// SPDX-License-Identifier: AGPL-3.0-only

// batch.go — the all-or-nothing batch write face (multi-step agent
// submissions).
//
// A batch is an ordered list of calls (create, patch, move, done, comment)
// applied in ONE write transaction: the first failing call rolls the whole
// batch back — nothing is committed, published, or re-routed. Every call
// runs through the SAME transaction-scoped code as its single-call sibling
// (createNodeTx, patchTaskTx, moveTaskTx, addCommentTx): the batch face is
// an orchestration of the engine's existing law, not a second law.
//
// The pre-end gate (a move/done to a gated target) runs BEFORE the batch
// transaction, per call, exactly as the single path runs it (the engine's
// transactions stay pure database work); a gate failure is recorded (the
// gate-run event law) and refuses the batch before any write. A move/done
// call must name a LITERAL key: the gate's pre-transaction read cannot
// resolve a reference (the referenced row exists only inside the batch
// transaction), and an unresolvable gate read would skip the gate — the
// literal-key law closes that bypass by construction.
//
// References: a call's key may be "$N.key" — the key call N produced (N <
// this call's index) — and its if_version may be "$N.version", the version
// call N left the row at. A create's key is assigned inside the transaction
// (the store assigns it), so references resolve as the batch runs, in
// order; a forward or out-of-range reference is BAD_REQUEST at validation,
// before any gate runs.
//
// Failure is atomic and board-silent: a refused batch writes no row, no
// routing re-evaluation — the refusal is the error envelope returned to
// the caller (the single path's rejectEvent is the single path's audit;
// a batch has no partial state to audit). Two honest carve-outs to "no
// event": a GATE-refused batch leaves its gate-run event (the gate law —
// the engine never runs a brake it could not record; phase 1 records the
// run before refusing), and a batch refused AFTER a comment call leaves
// that comment's mention metric count (obs.OnMention fires inside the
// transaction — the single path's own shape, widened: wakes are durable
// events published post-commit, so only the counter is affected, from
// the rest of the transaction to the rest of the batch). The error names
// the failing call's index and keeps the underlying error's code.
package logic

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// MaxBatchCalls caps one batch (the bounded-surface idiom: a board's
// workload never needs more; a larger submission is several batches).
const MaxBatchCalls = 50

// BatchCall is one call in a batch. Op names the operation; the other
// fields are op-specific (validation names the missing one per op).
type BatchCall struct {
	Op string `json:"op"`
	// Key — the target row's key (patch/move/done/comment). May be a
	// "$N.key" reference (move/done: literal only — the gate law above).
	// Empty for create (the call creates the row).
	Key string `json:"key,omitempty"`
	// Spec — the create's task spec (create only).
	Spec *model.TaskSpec `json:"spec,omitempty"`
	// Patch — the field/status patch (patch only).
	Patch *TaskPatch `json:"patch,omitempty"`
	// To — the target status (move only).
	To string `json:"to,omitempty"`
	// Note — the move's evidence/reason, or the done's evidence note.
	Note string `json:"note,omitempty"`
	// Body — the comment body (comment only).
	Body string `json:"body,omitempty"`
	// At — the comment's mention (comment only).
	At string `json:"at,omitempty"`
	// IfVersion — the optimistic-concurrency version (patch/move/done).
	// nil = no parity check (the single path's law: versionConflict skips
	// a nil). Patch requires one (the patch law — direct or reference).
	IfVersion *int `json:"if_version,omitempty"`
	// IfVersionRef — the "$N.version" reference form (set by the custom
	// unmarshaler when the wire sent a string).
	IfVersionRef string `json:"if_version_ref,omitempty"`
}

// UnmarshalJSON accepts the if_version wire union (an int or a
// "$N.version" reference string) and applies the create face's priority
// default: an omitted create priority decodes to DefaultPriority — the
// single faces' law (2 unless the caller passes one; 0 is legal and
// stays 0, so the wire probe is a *int). Every other field decodes by
// its tag.
func (b *BatchCall) UnmarshalJSON(data []byte) error {
	type plain BatchCall // the embedded copy: no recursion
	type wire struct {
		plain
		IfVersion json.RawMessage `json:"if_version"`
		Spec      json.RawMessage `json:"spec"`
	}
	var w wire
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	*b = BatchCall(w.plain)
	if len(w.Spec) > 0 && string(w.Spec) != "null" && b.Op == "create" {
		var spec model.TaskSpec
		if err := json.Unmarshal(w.Spec, &spec); err != nil {
			return err
		}
		// The default lives at the FACES, not the engine (plan §9.3
		// parity): omitted priority → DefaultPriority; an explicit value
		// (0 included) passes through as-is.
		var prio struct {
			Priority *int `json:"priority"`
		}
		if err := json.Unmarshal(w.Spec, &prio); err == nil && prio.Priority == nil {
			spec.Priority = DefaultPriority
		}
		b.Spec = &spec
	}
	if len(w.IfVersion) == 0 {
		return nil
	}
	var i int
	if err := json.Unmarshal(w.IfVersion, &i); err == nil {
		b.IfVersion = &i
		return nil
	}
	var s string
	if err := json.Unmarshal(w.IfVersion, &s); err != nil {
		return fmt.Errorf("if_version must be an int or a \"$N.version\" reference")
	}
	b.IfVersionRef = s
	return nil
}

// BatchResult is one call's answer. Index is the call's position; Key the
// resolved target; TaskKey/Version the row the call acted on AFTER the
// call (the referenceable answer — "$N.key"/"$N.version" read it);
// CommentID the comment op's new comment id.
type BatchResult struct {
	Index     int    `json:"index"`
	Op        string `json:"op"`
	Key       string `json:"key,omitempty"`
	TaskKey   string `json:"task_key,omitempty"`
	Version   int    `json:"version,omitempty"`
	CommentID int64  `json:"comment_id,omitempty"`
}

// Batch applies the calls in ONE write transaction, all-or-nothing: the
// first failing call rolls the whole batch back (nothing is committed,
// published, or re-routed). The error names the failing call's index and
// keeps the underlying error's code (a version conflict is a version
// conflict, however it arrived).
func (c *Core) Batch(ctx context.Context, board string, calls []BatchCall, actor string) ([]BatchResult, error) {
	if len(calls) == 0 {
		return nil, model.BadRequest("batch: at least one call required")
	}
	if len(calls) > MaxBatchCalls {
		return nil, model.BadRequest("batch: " + strconv.Itoa(len(calls)) +
			" calls exceeds the cap of " + strconv.Itoa(MaxBatchCalls))
	}
	// Validation (pure — before any gate or transaction): op names, op
	// shapes, reference syntax. The patch calls also run the entry's field
	// validation here (the same validatePatch the single path runs — one
	// law, two callers), so a bad patch refuses before any gate runs.
	dueByCall := make([]*time.Time, len(calls))
	for i, call := range calls {
		if err := validateBatchCall(i, call); err != nil {
			return nil, err
		}
		if call.Op == "patch" {
			due, err := c.validatePatch(ctx, board, *call.Patch)
			if err != nil {
				return nil, batchCallError(i, call.Op, err)
			}
			dueByCall[i] = due
		}
		// The move/done note bound and the comment body bound (the
		// entries' checks, run here on the same law functions — the
		// bounds are the shared checkInputLen/TrimSpace laws, not
		// duplicated prose).
		if call.Op == "move" || call.Op == "done" {
			capBytes, err := c.inputCapBytes(ctx, board)
			if err != nil {
				return nil, err
			}
			if err := checkInputLen("note", call.Note, capBytes); err != nil {
				return nil, batchCallError(i, call.Op, err)
			}
		}
		if call.Op == "comment" {
			capBytes, err := c.inputCapBytes(ctx, board)
			if err != nil {
				return nil, err
			}
			if err := checkInputLen("comment body", call.Body, capBytes); err != nil {
				return nil, batchCallError(i, call.Op, err)
			}
		}
	}
	// Phase 1 — the pre-end gate (the gate runs BEFORE the transaction;
	// the engine's transactions stay pure database work). done resolves
	// its target through the workflow's primary end (the Done law). A
	// move/done call names a literal key (the validation law) so the
	// gate's pre-transaction read resolves it.
	gatePasses := make([]*gatePass, len(calls))
	for i, call := range calls {
		if call.Op != "move" && call.Op != "done" {
			continue
		}
		to := call.To
		if call.Op == "done" {
			b, err := c.GetBoard(ctx, board)
			if err != nil {
				return nil, err
			}
			endSt, err := b.Workflow.PrimaryEnd()
			if err != nil {
				return nil, model.New(model.CodeWorkflowInvalid, err.Error())
			}
			to = endSt.Key
		}
		gate, taskID := c.gateForTarget(ctx, board, call.Key, to)
		if gate == nil {
			continue
		}
		res := c.gateRun(ctx, board, call.Key, to, actor, call.Note, gate)
		if res.Status != "pass" {
			// Fail-closed: the batch does not happen, and the run is
			// recorded — every gate run leaves a gate-run event (§6).
			if err := c.gateRecordRefusal(ctx, board, taskID, gate, res); err != nil {
				return nil, err
			}
			return nil, model.Keyf(model.CodeGateFailed, gateRefusalDetail(to, gate, res), call.Key)
		}
		gatePasses[i] = &gatePass{conf: gate, res: res}
	}
	// Phase 2 — the single write transaction: every call through its
	// transaction-scoped sibling. The first failure rolls the whole batch
	// back; the error names the failing call and keeps its code.
	var (
		results []BatchResult
		seqs    []int64
	)
	err := store.WriteTx(ctx, c.db, func(tx *sql.Tx) error {
		b, wf, err := c.boardAndWorkflow(ctx, tx, board)
		if err != nil {
			return err
		}
		now := c.clock.Now()
		if err := c.touchAgentTx(ctx, tx, board, actor, now); err != nil {
			return err
		}
		capBytes, err := c.inputCapBytesTx(ctx, tx, board)
		if err != nil {
			return err
		}
		if _, err := c.reapClaimsTx(ctx, tx, b, wf, now, &seqs); err != nil {
			return err
		}
		for i, call := range calls {
			// Resolve the call's references against the answers so far
			// (a create's key is known only here — the store assigns it
			// inside this transaction).
			resolved, err := resolveBatchRefs(i, call, results)
			if err != nil {
				return err
			}
			res, err := c.batchCallTx(ctx, tx, b, wf, board, resolved, gatePasses[i],
				dueByCall[i], actor, now, capBytes, &seqs)
			if err != nil {
				return batchCallError(i, resolved.Op, err)
			}
			res.Index = i
			results = append(results, res)
		}
		return nil
	})
	if err != nil {
		return nil, err // rolled back: nothing published, nothing re-routed
	}
	c.publishAfterCommit(ctx, seqs)
	// The routing re-evaluations mirror the single paths (create: the
	// row's class at create time; patch: a label/artifact/reviewer change
	// re-evaluates the row). A failure never fails the batch — the writes
	// are committed; the next evaluation retries (the single paths' law).
	for i, call := range calls {
		switch call.Op {
		case "create":
			if err := c.reevaluateRouting(ctx, board, results[i].TaskKey, "create"); err != nil {
				return results, err
			}
		case "patch":
			if call.Patch != nil && (call.Patch.Labels != nil || call.Patch.Artifacts != nil || call.Patch.Reviewer != nil) {
				if err := c.reevaluateRouting(ctx, board, results[i].TaskKey, "patch"); err != nil {
					return results, err
				}
			}
		}
	}
	return results, nil
}

// batchCallTx dispatches one resolved call to its transaction-scoped
// sibling. The siblings are the single paths' own transaction bodies —
// the batch adds no law of its own.
func (c *Core) batchCallTx(ctx context.Context, tx *sql.Tx, b *store.BoardRow, wf *model.Workflow,
	board string, call BatchCall, gate *gatePass, due *time.Time, actor string, now time.Time,
	capBytes int64, seqs *[]int64) (BatchResult, error) {
	switch call.Op {
	case "create":
		var newKey string
		t, err := c.createNodeTx(ctx, tx, b, wf, *call.Spec, call.Spec.Parent, "", actor, now, capBytes, seqs, &newKey)
		if err != nil {
			return BatchResult{}, err
		}
		return BatchResult{Op: "create", TaskKey: t.Key, Version: t.Version}, nil
	case "patch":
		t, err := c.patchTaskTx(ctx, tx, b, wf, board, call.Key, *call.Patch, call.IfVersion, actor, due, now, seqs)
		if err != nil {
			return BatchResult{}, err
		}
		return BatchResult{Op: "patch", Key: call.Key, TaskKey: t.Key, Version: t.Version}, nil
	case "move":
		t, err := c.moveTaskTx(ctx, tx, b, wf, board, call.Key, call.To, call.Note, call.IfVersion,
			actor, moveOpts{}, now, gate, seqs)
		if err != nil {
			return BatchResult{}, err
		}
		return BatchResult{Op: "move", Key: call.Key, TaskKey: t.Key, Version: t.Version}, nil
	case "done":
		// The primary end from the IN-TRANSACTION workflow (the Done
		// law). The gate was earned in phase 1 against the workflow then
		// in force; the TOCTOU check inside moveTaskTx refuses a workflow
		// that changed underneath.
		endSt, err := wf.PrimaryEnd()
		if err != nil {
			return BatchResult{}, model.New(model.CodeWorkflowInvalid, err.Error())
		}
		t, err := c.moveTaskTx(ctx, tx, b, wf, board, call.Key, endSt.Key, call.Note, call.IfVersion,
			actor, moveOpts{}, now, gate, seqs)
		if err != nil {
			return BatchResult{}, err
		}
		return BatchResult{Op: "done", Key: call.Key, TaskKey: t.Key, Version: t.Version}, nil
	case "comment":
		cm, err := c.addCommentTx(ctx, tx, b, wf, board, call.Key, call.Body, call.At, actor, now, seqs)
		if err != nil {
			return BatchResult{}, err
		}
		// The row's current version (the referenceable answer — a
		// comment does not bump it, but "$N.version" must resolve).
		t, err := store.GetTaskByBoardKey(ctx, tx, board, call.Key)
		if err != nil {
			return BatchResult{}, model.Internalf("load task: %v", err)
		}
		version := 0
		if t != nil {
			version = t.Version
		}
		return BatchResult{Op: "comment", Key: call.Key, TaskKey: call.Key, Version: version, CommentID: cm.ID}, nil
	default:
		// Unreachable: validateBatchCall refused unknown ops before the
		// transaction. The refusal is named here anyway (fail-closed).
		return BatchResult{}, model.BadRequest("batch: unknown op " + strconv.Quote(call.Op))
	}
}

// validateBatchCall is the batch's pure pre-transaction validation: op
// names, op shapes, the reference syntax, and the literal-key law for
// move/done (the gate's pre-transaction read cannot resolve a reference).
func validateBatchCall(i int, call BatchCall) error {
	at := "batch call " + strconv.Itoa(i)
	// The two if_version forms are one wire slot: both present is an
	// ambiguity, not a precedence rule (the reference used to win
	// silently — fail-closed, but the wire names itself).
	if call.IfVersion != nil && call.IfVersionRef != "" {
		return model.BadRequest(at + ": if_version and if_version_ref are mutually exclusive — provide one")
	}
	switch call.Op {
	case "create":
		if call.Spec == nil {
			return model.BadRequest(at + " (create): spec required")
		}
		if call.Key != "" {
			return model.BadRequest(at + " (create): key must be empty (the call creates the row)")
		}
	case "patch":
		if call.Patch == nil {
			return model.BadRequest(at + " (patch): patch required")
		}
		if call.Key == "" {
			return model.BadRequest(at + " (patch): key required")
		}
		if call.IfVersion == nil && call.IfVersionRef == "" {
			return model.BadRequest(at + " (patch): if_version required (optimistic concurrency)")
		}
	case "move":
		if call.Key == "" {
			return model.BadRequest(at + " (move): key required")
		}
		if strings.HasPrefix(call.Key, "$") {
			return model.BadRequest(at + " (move): the key must be literal — the pre-end gate's pre-transaction read cannot resolve a reference")
		}
		if call.To == "" {
			return model.BadRequest(at + " (move): to required")
		}
	case "done":
		if call.Key == "" {
			return model.BadRequest(at + " (done): key required")
		}
		if strings.HasPrefix(call.Key, "$") {
			return model.BadRequest(at + " (done): the key must be literal — the pre-end gate's pre-transaction read cannot resolve a reference")
		}
	case "comment":
		if call.Key == "" {
			return model.BadRequest(at + " (comment): key required")
		}
		if strings.TrimSpace(call.Body) == "" {
			return model.BadRequest(at + " (comment): body required")
		}
	default:
		return model.BadRequest(at + ": unknown op " + strconv.Quote(call.Op) +
			" (create, patch, move, done, comment)")
	}
	// The reference syntax (every op's key; move/done already refused a
	// "$" key outright, so only patch/comment/create-consumers reach here).
	if strings.HasPrefix(call.Key, "$") {
		n, field, ok := parseBatchRef(call.Key)
		if !ok || n >= i || field != "key" {
			return model.BadRequest(at + ": malformed reference " + strconv.Quote(call.Key) +
				" (expected \"$N.key\" with N < " + strconv.Itoa(i) + ")")
		}
	}
	if call.IfVersionRef != "" {
		n, field, ok := parseBatchRef(call.IfVersionRef)
		if !ok || n >= i || field != "version" {
			return model.BadRequest(at + ": malformed version reference " + strconv.Quote(call.IfVersionRef) +
				" (expected \"$N.version\" with N < " + strconv.Itoa(i) + ")")
		}
	}
	return nil
}

// resolveBatchRefs resolves a call's references against the answers so
// far. "$N.key" in Key and "$N.version" in IfVersionRef; N < i is the
// validation law, so the index is in range here — the referenced call
// may still have produced no answer (a malformed earlier answer), which
// is a named refusal.
func resolveBatchRefs(i int, call BatchCall, results []BatchResult) (BatchCall, error) {
	out := call
	at := "batch call " + strconv.Itoa(i)
	if strings.HasPrefix(out.Key, "$") {
		n, _, ok := parseBatchRef(out.Key)
		if !ok {
			return out, model.BadRequest(at + ": malformed reference " + strconv.Quote(out.Key))
		}
		if n >= len(results) || results[n].TaskKey == "" {
			return out, model.BadRequest(at + ": " + out.Key + " does not resolve (call " +
				strconv.Itoa(n) + " produced no key)")
		}
		out.Key = results[n].TaskKey
	}
	if out.IfVersionRef != "" {
		n, _, ok := parseBatchRef(out.IfVersionRef)
		if !ok {
			return out, model.BadRequest(at + ": malformed version reference " + strconv.Quote(out.IfVersionRef))
		}
		if n >= len(results) {
			return out, model.BadRequest(at + ": " + out.IfVersionRef + " does not resolve")
		}
		v := results[n].Version
		out.IfVersion = &v
		out.IfVersionRef = ""
	}
	return out, nil
}

// parseBatchRef parses "$N.key" / "$N.version": the index and the field.
func parseBatchRef(s string) (int, string, bool) {
	rest := strings.TrimPrefix(s, "$")
	dot := strings.Index(rest, ".")
	if dot <= 0 {
		return 0, "", false
	}
	n, err := strconv.Atoi(rest[:dot])
	if err != nil || n < 0 {
		return 0, "", false
	}
	field := rest[dot+1:]
	if field != "key" && field != "version" {
		return 0, "", false
	}
	return n, field, true
}

// batchCallError names the failing call and keeps the error's code (the
// wire contract: the batch's refusal carries the underlying refusal's
// code — a version conflict is a version conflict, however it arrived).
func batchCallError(i int, op string, err error) error {
	me, ok := model.As(err)
	if !ok {
		return fmt.Errorf("batch call %d (%s): %w", i, op, err)
	}
	return &model.Error{
		Code:      me.Code,
		Message:   "batch call " + strconv.Itoa(i) + " (" + op + "): " + me.Message,
		Key:       me.Key,
		Retryable: me.Retryable,
	}
}
