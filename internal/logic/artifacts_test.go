// SPDX-License-Identifier: AGPL-3.0-only

// artifacts_test.go — M8 D5 (LIA-10): PR artifact references.
//
// The deliverable reference is written through the patch surface,
// assignee-gated (the standing U6 class): a non-assignee gets
// NOT_ASSIGNEE and the row is untouched; kind/ref are validated on write.
package logic

import (
	"strconv"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// patchArtifacts applies an artifacts-only patch at the task's current
// version (the engine requires the optimistic-concurrency token).
func (e *env) patchArtifacts(t *testing.T, key string, arts []model.Artifact, actor string) (*model.Task, error) {
	t.Helper()
	v := e.task(t, key).Version
	return e.core.PatchTask(e.ctx(), e.board, key, TaskPatch{Artifacts: &arts}, &v, actor)
}

func TestD5ArtifactValidation(t *testing.T) {
	longNote := strings.Repeat("n", 501)
	longURL := strings.Repeat("u", 1025)
	longRef := strings.Repeat("p", 1025)
	longCommit := strings.Repeat("c", 257)
	longBody := strings.Repeat("b", 64*1024+1)
	cases := []struct {
		arts []model.Artifact
		ok   bool
	}{
		{nil, true},
		{[]model.Artifact{}, true},
		{[]model.Artifact{{Kind: "pr", Ref: "29"}}, true},
		{[]model.Artifact{{Kind: "pr", Ref: "123456", URL: "https://github.com/o/r/pull/123456", Note: "the fix"}}, true},
		{[]model.Artifact{{Kind: "issue", Ref: "3", URL: "https://github.com/o/r/issues/3"}}, true}, // M14, LIA-454: the seed's join
		{[]model.Artifact{{Kind: "issue", Ref: "03"}}, false},
		{[]model.Artifact{{Kind: "gate", Ref: "2026-11-19T00:00:00Z"}}, false}, // engine-written only
		{[]model.Artifact{{Ref: "3"}}, false},
		{[]model.Artifact{{Kind: "pr", Ref: "0"}}, false},
		{[]model.Artifact{{Kind: "pr", Ref: "029"}}, false},
		{[]model.Artifact{{Kind: "pr", Ref: "abc"}}, false},
		{[]model.Artifact{{Kind: "pr", Ref: "-3"}}, false},
		{[]model.Artifact{{Kind: "pr", Ref: "1.5"}}, false},
		{[]model.Artifact{{Kind: "pr", Ref: "29", Note: ""}}, true},
		{[]model.Artifact{{Kind: "pr", Ref: "29", Note: longNote}}, false},
		{[]model.Artifact{{Kind: "pr", Ref: "29", URL: longURL}}, false},
		// The renderable kinds (M13, LIA-312): body required, the diff text
		// rides the body, ref is a local path or name.
		{[]model.Artifact{{Kind: "plan", Ref: "docs/plan.md", Body: "# plan\nstep one"}}, true},
		{[]model.Artifact{{Kind: "markdown", Ref: "note", Body: "the note", URL: "https://x.io", Note: "n"}}, true},
		{[]model.Artifact{{Kind: "diff", Ref: "internal/api/board.go", Body: "+line", Commit: "abc1234"}}, true},
		{[]model.Artifact{{Kind: "diff", Ref: "a.go", Body: "+line", Commit: longCommit}}, false},
		{[]model.Artifact{{Kind: "plan", Ref: "p.md", Body: ""}}, false}, // no body: the named refusal
		{[]model.Artifact{{Kind: "markdown", Ref: "m.md"}}, false},
		{[]model.Artifact{{Kind: "diff", Ref: "d.go"}}, false},
		{[]model.Artifact{{Kind: "plan", Ref: "", Body: "x"}}, false}, // empty ref
		{[]model.Artifact{{Kind: "plan", Ref: longRef, Body: "x"}}, false},
		{[]model.Artifact{{Kind: "plan", Ref: "p.md", Body: longBody}}, false}, // the 64KB bound
		{[]model.Artifact{{Kind: "pr", Ref: "29", Body: "a pr may carry no body"}}, true},
		// The pinned-document sha (M13, LIA-365): a sha256 digest — exactly
		// 64 lowercase hex chars — legal on any whitelisted kind; the
		// engine validates the format only (it never reads the file).
		{[]model.Artifact{{Kind: "pr", Ref: "29", Sha: strings.Repeat("0", 64)}}, true},
		{[]model.Artifact{{Kind: "pr", Ref: "29", Sha: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"}}, true},
		{[]model.Artifact{{Kind: "plan", Ref: "p.md", Body: "x", Sha: strings.Repeat("a", 64)}}, true},
		{[]model.Artifact{{Kind: "markdown", Ref: "m.md", Body: "x", Sha: strings.Repeat("b", 64)}}, true},
		{[]model.Artifact{{Kind: "diff", Ref: "d.go", Body: "+x", Sha: strings.Repeat("c", 64)}}, true},
		{[]model.Artifact{{Kind: "pr", Ref: "29", Sha: strings.Repeat("0", 63)}}, false},                                            // too short
		{[]model.Artifact{{Kind: "pr", Ref: "29", Sha: strings.Repeat("0", 65)}}, false},                                            // too long
		{[]model.Artifact{{Kind: "pr", Ref: "29", Sha: strings.Repeat("0", 62) + "zz"}}, false},                                     // non-hex
		{[]model.Artifact{{Kind: "pr", Ref: "29", Sha: "0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF"}}, false}, // uppercase
	}
	for i, tc := range cases {
		err := ValidateArtifacts(tc.arts, 0) // 0 = inherit the engine default
		if tc.ok && err != nil {
			t.Fatalf("case %d: unexpected error: %v", i, err)
		}
		if !tc.ok && err == nil {
			t.Fatalf("case %d: expected rejection of %+v", i, tc.arts)
		}
	}
}

// TestArtifactShaNamedKey — the pinned-document sha refusal is NAMED
// (M13, LIA-365):
// the 400 carries the key of the rejected field (artifacts[N].sha), so a
// client can tell the sha format refusal apart from any other 400
// without parsing the message.
func TestArtifactShaNamedKey(t *testing.T) {
	for i, bad := range []string{"xyz", strings.Repeat("0", 63), strings.Repeat("0", 65)} {
		err := ValidateArtifacts([]model.Artifact{{Kind: "pr", Ref: "29", Sha: bad}}, 0)
		if err == nil {
			t.Fatalf("case %d: wanted a refusal for %q", i, bad)
		}
		e, ok := model.As(err)
		if !ok {
			t.Fatalf("case %d: not a canonical error: %v", i, err)
		}
		if e.Code != model.CodeBadRequest {
			t.Fatalf("case %d: code %s, want BAD_REQUEST", i, e.Code)
		}
		if e.Key != "artifacts[0].sha" {
			t.Fatalf("case %d: key %q, want artifacts[0].sha", i, e.Key)
		}
	}
}

func TestD5ArtifactPatchLaw(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "artifacts law", nil).Key
	e.move(t, key, "ready", "", "dave")

	arts := func(ref string) []model.Artifact {
		return []model.Artifact{{Kind: "pr", Ref: ref, URL: "https://github.com/o/r/pull/" + ref}}
	}

	// Unclaimed task: nobody may set artifacts.
	if _, err := e.patchArtifacts(t, key, arts("1"), "dave"); e.code(t, err) != model.CodeNotAssignee {
		t.Fatalf("unclaimed set: got %v", err)
	}
	e.claim(t, "dave")

	// Non-assignee: NOT_ASSIGNEE, the row is untouched.
	if _, err := e.patchArtifacts(t, key, arts("2"), "carol"); e.code(t, err) != model.CodeNotAssignee {
		t.Fatalf("non-assignee set: got %v", err)
	}
	if got := e.task(t, key); len(got.Artifacts) != 0 {
		t.Fatalf("row must be untouched: %+v", got.Artifacts)
	}

	// Assignee: the reference lands and survives a fresh read — the
	// one-board-read the task exists for.
	got, err := e.patchArtifacts(t, key, arts("29"), "dave")
	if err != nil {
		t.Fatalf("assignee set: %v", err)
	}
	if len(got.Artifacts) != 1 || got.Artifacts[0].Ref != "29" || got.Artifacts[0].URL == "" {
		t.Fatalf("set result: %+v", got.Artifacts)
	}
	if again := e.task(t, key); len(again.Artifacts) != 1 || again.Artifacts[0].Ref != "29" {
		t.Fatalf("fresh read: %+v", again.Artifacts)
	}

	// The fields-only patch records its own event carrying the fields.
	evs := e.events(t, 0)
	ev := evs[len(evs)-1]
	if ev.Kind != model.EventTaskPatched {
		t.Fatalf("last event: %s", ev.Kind)
	}
	fields, _ := ev.Data.(map[string]any)["fields"].(map[string]any)
	if _, ok := fields["artifacts"]; !ok {
		t.Fatalf("event data must carry artifacts: %v", ev.Data)
	}

	// Malformed ref by the assignee: BAD_REQUEST, row keeps the old value.
	if _, err := e.patchArtifacts(t, key, arts("x"), "dave"); e.code(t, err) != model.CodeBadRequest {
		t.Fatalf("malformed set: got %v", err)
	}
	if again := e.task(t, key); len(again.Artifacts) != 1 || again.Artifacts[0].Ref != "29" {
		t.Fatalf("row must keep the old reference: %+v", again.Artifacts)
	}

	// The assignee clears with an empty list (replaced whole).
	empty := []model.Artifact{}
	if got, err := e.patchArtifacts(t, key, empty, "dave"); err != nil {
		t.Fatalf("clear: %v", err)
	} else if len(got.Artifacts) != 0 {
		t.Fatalf("clear result: %+v", got.Artifacts)
	}
}

// The create-surface artifacts (LIA-504): a row declares its deliverables
// at creation, validated through the patch-surface law, and the list
// lands on the row (fresh read, not just the create's return value).
func TestCreateWithArtifacts(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	arts := []model.Artifact{{Kind: "pr", Ref: "29", URL: "https://github.com/o/r/pull/29", Note: "the fix"}}
	tau := e.add(t, "create with artifacts", func(s *model.TaskSpec) { s.Artifacts = arts })
	if len(tau.Artifacts) != 1 || tau.Artifacts[0].Kind != "pr" || tau.Artifacts[0].Ref != "29" {
		t.Fatalf("returned row artifacts: %+v", tau.Artifacts)
	}
	cur := e.task(t, tau.Key)
	if len(cur.Artifacts) != 1 || cur.Artifacts[0].Ref != "29" || cur.Artifacts[0].Note != "the fix" {
		t.Fatalf("fresh read artifacts: %+v", cur.Artifacts)
	}
	// Recursive through the children tree: a child node declares its own.
	// Depth-first sequential keys (the LIA-450 law): the root's successors
	// are its children in declaration order.
	root := e.add(t, "create tree with artifacts", func(s *model.TaskSpec) {
		s.Children = []model.TaskSpec{
			{Title: "child with artifact", Artifacts: []model.Artifact{{Kind: "pr", Ref: "31"}}},
			{Title: "child without"},
		}
	})
	sep := strings.LastIndex(root.Key, "-")
	id, err := strconv.Atoi(root.Key[sep+1:])
	if err != nil {
		t.Fatalf("root key %q: %v", root.Key, err)
	}
	childKey := root.Key[:sep+1] + strconv.Itoa(id+1)
	sibKey := root.Key[:sep+1] + strconv.Itoa(id+2)
	gotChild := e.task(t, childKey)
	if len(gotChild.Artifacts) != 1 || gotChild.Artifacts[0].Kind != "pr" || gotChild.Artifacts[0].Ref != "31" {
		t.Fatalf("child artifacts: %+v", gotChild.Artifacts)
	}
	if gotSib := e.task(t, sibKey); len(gotSib.Artifacts) != 0 {
		t.Fatalf("sibling artifacts: %+v (want none)", gotSib.Artifacts)
	}
}

// A malformed artifact list refuses the whole create atomically (the
// patch-surface validation law, the LIA-450 envelope for a child node) —
// and no row is created.
func TestCreateWithMalformedArtifacts(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*model.TaskSpec)
	}{
		{"unknown kind", func(s *model.TaskSpec) {
			s.Artifacts = []model.Artifact{{Kind: "gate", Ref: "2026-11-19T00:00:00Z"}}
		}},
		{"bad pr ref", func(s *model.TaskSpec) {
			s.Artifacts = []model.Artifact{{Kind: "pr", Ref: "029"}}
		}},
		{"over the cap", func(s *model.TaskSpec) {
			var arts []model.Artifact
			for i := 1; i <= 11; i++ {
				arts = append(arts, model.Artifact{Kind: "pr", Ref: "1"})
			}
			s.Artifacts = arts
		}},
		{"renderable without body", func(s *model.TaskSpec) {
			s.Artifacts = []model.Artifact{{Kind: "plan", Ref: "p.md"}}
		}},
		{"malformed child node", func(s *model.TaskSpec) {
			s.Children = []model.TaskSpec{
				{Title: "the bad child", Artifacts: []model.Artifact{{Kind: "pr", Ref: "abc"}}},
			}
		}},
	}
	for i, tc := range cases {
		e2 := newEnv(t, longTTLWorkflow())
		spec := model.TaskSpec{Title: "malformed " + tc.name, Priority: 2}
		tc.mut(&spec)
		_, err := e2.core.CreateTask(e2.ctx(), e2.board, spec, "setup")
		if e2.code(t, err) != model.CodeBadRequest {
			t.Fatalf("case %d (%s): code %q (want %q)", i, tc.name, e2.code(t, err), model.CodeBadRequest)
		}
		if n := e2.createdEvents(t); n != 0 {
			t.Fatalf("case %d (%s): rows created on a refused create: %d", i, tc.name, n)
		}
	}
}
