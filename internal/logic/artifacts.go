// SPDX-License-Identifier: AGPL-3.0-only

// artifacts.go — artifact reference validation (M8 D5, LIA-10).
//
// Artifacts are validated on write (the kind whitelist and ref shape),
// so a board read never shows a malformed reference — the structured
// copy of the PR number that used to travel only in comment text and
// evidence notes. Two surfaces write them: the patch surface (the
// assignee sets/replaces the list on a live row) and the create
// surface (LIA-504 — the row declares its deliverables at creation;
// a kind="pr" artifact at creation makes the row immune to the
// auto-link's create-only upsert).
package logic

import (
	"context"
	"database/sql"
	"regexp"
	"strconv"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// artifactKinds is the patch-surface kind whitelist: "pr" (GitHub PR) and
// the renderable kinds (M13, LIA-312): "plan", "markdown" and "diff" —
// the deliverable carried inline in the artifact's body, read back through
// the render route. Kind "gate" stays OFF this whitelist (engine-written
// only); a new deliverable system (issue, deploy, …) adds its kind here.
var artifactKinds = map[string]bool{
	"pr":       true,
	"plan":     true,
	"markdown": true,
	"diff":     true,
	"issue":    true, // M14, LIA-454: the issue bridge's seed identity (design §10)
	"doc":      true, // LIA-679: the board document the work delivers to (phase 2)
}

// prRefRe — a GitHub PR number: positive integer, no leading zeros.
var prRefRe = regexp.MustCompile(`^[1-9][0-9]*$`)

// docRefRe — a board document key (LIA-679, phase 2): "DOC-<n>", the
// documents sequence's own numbering — positive integer, no leading
// zeros (the documents key's shape law, the task key's law mirrored).
var docRefRe = regexp.MustCompile(`^DOC-[1-9][0-9]*$`)

// sha256Re — a pinned-document hash (M13, LIA-365): a sha256 digest,
// exactly 64 lowercase hex chars. Format-only validation — the engine
// stores and validates, it does not read the filesystem; the comparison
// lives at the read choke point (the render route; the agent's own reads).
var sha256Re = regexp.MustCompile(`^[0-9a-f]{64}$`)

const (
	// maxArtifacts bounds one task's reference list: a task's work lands in
	// one or a few deliverables, not a feed.
	maxArtifacts = 10
	// maxArtifactNoteLen bounds the optional note (title-scale).
	maxArtifactNoteLen = 500
	// maxArtifactURLLen bounds the optional url.
	maxArtifactURLLen = 1024
	// maxArtifactRefLen bounds a renderable kind's ref (a local path or
	// name, M13, LIA-312): path-scale, title of the deliverable.
	maxArtifactRefLen = 1024
	// maxArtifactCommitLen bounds the optional commit context (a SHA or
	// branch name, M13, LIA-312).
	maxArtifactCommitLen = 256
)

// ValidateArtifacts rejects a malformed artifact list. Nil is valid: a
// patch may clear the list, and a row's default is the empty list.
// The renderable kinds (plan, markdown, diff — M13, LIA-312) must carry
// their text in the body: a named refusal, not an empty render. The body is a
// free-text mutation field (M13, LIA-318/LIA-339): capped at the board's
// effective input cap (0 = inherit the engine default).
func ValidateArtifacts(arts []model.Artifact, capBytes int64) error {
	if len(arts) > maxArtifacts {
		return model.BadRequest("artifacts: at most " + strconv.Itoa(maxArtifacts) + " references per task")
	}
	for i, a := range arts {
		which := "artifacts[" + strconv.Itoa(i) + "]"
		if !artifactKinds[a.Kind] {
			return model.BadRequest(which + ": unknown artifact kind " + strconv.Quote(a.Kind) + " (known: pr, issue, plan, markdown, diff, doc)")
		}
		switch a.Kind {
		case "pr", "issue":
			if !prRefRe.MatchString(a.Ref) {
				return model.BadRequest(which + ": " + a.Kind + " ref must be a positive integer (e.g. \"29\"), got " + strconv.Quote(a.Ref))
			}
		case "doc": // LIA-679: the reference is the document key; no body
			if !docRefRe.MatchString(a.Ref) {
				return model.BadRequest(which + ": doc ref must be a document key (e.g. \"DOC-1\"), got " + strconv.Quote(a.Ref))
			}
		default: // plan, markdown, diff (M13, LIA-312)
			if a.Ref == "" || len(a.Ref) > maxArtifactRefLen {
				return model.BadRequest(which + ": " + a.Kind + " ref must be a non-empty identifier of at most " +
					strconv.Itoa(maxArtifactRefLen) + " chars (a local path or name), got " + strconv.Quote(a.Ref))
			}
			if a.Body == "" {
				return model.BadRequest(which + ": " + a.Kind + " artifact requires a body (the inline text to render)")
			}
			if err := checkInputLen(which+".body", a.Body, capBytes); err != nil {
				return err
			}
		}
		// The pinned-document hash (M13, LIA-365): format-only, on any
		// whitelisted kind — a sha256 digest is exactly 64 lowercase hex
		// chars. The named key names the rejected field.
		if a.Sha != "" && !sha256Re.MatchString(a.Sha) {
			return model.Keyf(model.CodeBadRequest,
				which+".sha: must be the deliverable's sha256 (exactly 64 lowercase hex characters), got "+strconv.Quote(a.Sha),
				which+".sha")
		}
		if len(a.URL) > maxArtifactURLLen {
			return model.BadRequest(which + ": url too long (max " + strconv.Itoa(maxArtifactURLLen) + " chars)")
		}
		if len(a.Note) > maxArtifactNoteLen {
			return model.BadRequest(which + ": note too long (max " + strconv.Itoa(maxArtifactNoteLen) + " chars)")
		}
		if len(a.Commit) > maxArtifactCommitLen {
			return model.BadRequest(which + ": commit too long (max " + strconv.Itoa(maxArtifactCommitLen) + " chars)")
		}
	}
	return nil
}

// ValidateArtifactDocRefs enforces the document-reference law (LIA-679,
// phase 2): a kind="doc" artifact's ref is a board document key, and a
// document is internal state (unlike a PR, which is external) — so a
// dangling document reference is a WRITE-TIME error, refused in the
// caller's transaction. The check runs after ValidateArtifacts (which
// owns the shape) and before the write commits, so a board read never
// shows a reference to a document that does not exist. Non-doc
// artifacts are untouched.
func ValidateArtifactDocRefs(ctx context.Context, tx *sql.Tx, board string, arts []model.Artifact) error {
	for i, a := range arts {
		if a.Kind != model.ArtifactKindDoc {
			continue
		}
		d, err := store.GetDocumentByBoardKey(ctx, tx, board, a.Ref)
		if err != nil {
			return model.Internalf("check document ref %s: %v", a.Ref, err)
		}
		if d == nil {
			return model.Keyf(model.CodeBadRequest,
				"artifacts["+itoa(i)+"]: no such document "+a.Ref+" on board "+board+" (a document reference is validated at write — it must exist)",
				"artifacts["+itoa(i)+"]")
		}
	}
	return nil
}

func itoa(n int) string { return strconv.Itoa(n) }
