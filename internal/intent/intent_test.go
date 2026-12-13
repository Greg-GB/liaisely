// SPDX-License-Identifier: AGPL-3.0-only

// intent_test.go — the deterministic intent layer (M13, LIA-314). The
// law under test: every shipped rule maps its question to the expected
// action plus validated args; a bad capture is a NO MATCH (never a
// guess); rules validate their args against the board's own vocabulary
// (workflow statuses, key prefix); and the executor runs exactly the
// underlying read call — no state, no events, the named error of a
// failed call passes through.
package intent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// testBoard is a W1-shaped board: prefix LIA, the default statuses.
func testBoard() *model.Board {
	return &model.Board{
		Key:       "test",
		KeyPrefix: "LIA",
		Workflow: &model.Workflow{
			Statuses: []model.Status{
				{Key: "backlog", Role: model.RoleStart},
				{Key: "ready", Role: model.RoleReady},
				{Key: "in_progress", Role: model.RoleActive},
				{Key: "review", Role: model.RoleReview},
				{Key: "done", Role: model.RoleEnd},
				{Key: "blocked", Role: model.RoleBlocked},
				{Key: "cancelled", Role: model.RoleEnd},
			},
		},
	}
}

// TestRulesMatch — every shipped rule: question text to expected action
// plus args (the acceptance table; a new rule without a row here is a
// coverage-floor miss by construction).
func TestRulesMatch(t *testing.T) {
	b := testBoard()
	cases := []struct {
		q        string
		rule     string
		action   string
		args     map[string]string
		captures map[string]string
	}{
		{`what's blocked`, "blocked", "list", map[string]string{"status": "blocked"}, nil},
		{`WHAT IS BLOCKED`, "blocked", "list", map[string]string{"status": "blocked"}, nil},
		{`  what's blocked?  `, "blocked", "list", map[string]string{"status": "blocked"}, nil},
		{`what's blocked.`, "blocked", "list", map[string]string{"status": "blocked"}, nil},
		{`what's ready`, "ready", "list", map[string]string{"status": "ready"}, nil},
		{`what is ready`, "ready", "list", map[string]string{"status": "ready"}, nil},
		{`who's alive`, "alive", "who", map[string]string{}, nil},
		{`who is working`, "alive", "who", map[string]string{}, nil},
		{`status of LIA-12`, "status-of-key", "get",
			map[string]string{"key": "LIA-12"}, map[string]string{"key": "LIA-12"}},
		{`status for LIA-3`, "status-of-key", "get",
			map[string]string{"key": "LIA-3"}, map[string]string{"key": "LIA-3"}},
		{`what's in review`, "review", "list", map[string]string{"status": "review"}, nil},
		{`what's in my queue`, "myqueue", "list",
			map[string]string{"assignee": "opencode"}, nil},
		{`what needs my attention`, "attention", "attention",
			map[string]string{"actor": "opencode"}, nil},
		{`what's in progress`, "inprogress", "list",
			map[string]string{"status": "in_progress"}, nil},
		{`what is in progress`, "inprogress", "list",
			map[string]string{"status": "in_progress"}, nil},
	}
	for _, c := range cases {
		h := Match(b, c.q)
		if h == nil {
			t.Errorf("Match(%q) = nil, want rule %s", c.q, c.rule)
			continue
		}
		if h.Rule.Name != c.rule || h.Rule.Action != c.action {
			t.Errorf("Match(%q) = rule %s / action %s, want %s / %s",
				c.q, h.Rule.Name, h.Rule.Action, c.rule, c.action)
		}
		if h.Question != strings.TrimSpace(c.q) {
			t.Errorf("Match(%q).Question = %q, want the trimmed question", c.q, h.Question)
		}
		for k, want := range c.captures {
			if got := h.Captures[k]; got != want {
				t.Errorf("Match(%q).Captures[%s] = %q, want %q", c.q, k, got, want)
			}
		}
	}
}

// TestRulesNoMatch — the fail-closed side: nothing here is an intent.
// "ready tasks" is the E5 pin question (ask_test.go): it must keep
// falling through to the LLM path, not be snatched by a rule.
func TestRulesNoMatch(t *testing.T) {
	b := testBoard()
	questions := []string{
		"",
		"   ",
		"ready tasks",                  // the E5 pin question
		"what's blocking me",           // not "blocked"
		"what is blockage",             // not "blocked"
		"status of LIA-x",              // malformed key: no digits
		"status of nope",               // no key shape
		"status of LIA-",               // bare prefix
		"status of lIA-1",              // keys are case-sensitive
		"status LIA-1",                 // needs of/for
		"hey, what's blocked?",         // leading noise: the question must BE the intent
		"who is alive on other boards", // trailing text changes the meaning
		"what's blocked, and what's ready?",
		"what is the status for LIA-3",
		"what's in my queue right now",
		"what's in progress right now", // trailing text changes the meaning
		"what is progressing",          // not the phrase
		"tell me about LIA-1",
	}
	for _, q := range questions {
		if h := Match(b, q); h != nil {
			t.Errorf("Match(%q) = rule %s, want nil", q, h.Rule.Name)
		}
	}
}

// TestRulesVocabularyValidation — a rule's literal args must stand in
// the board's own vocabulary: a workflow without "blocked" has no
// blocked intent, and a foreign prefix has no status-of-key intent.
func TestRulesVocabularyValidation(t *testing.T) {
	// A custom-prefix board: ZZ-\d+ is the key shape.
	bz := &model.Board{Key: "zz", KeyPrefix: "ZZ", Workflow: testBoard().Workflow}
	if h := Match(bz, "status of ZZ-4"); h == nil || h.Rule.Name != "status-of-key" {
		t.Errorf("Match(status of ZZ-4) on prefix ZZ = %v, want rule status-of-key", h)
	}
	if h := Match(bz, "status of LIA-4"); h != nil {
		t.Errorf("Match(status of LIA-4) on prefix ZZ = rule %s, want nil", h.Rule.Name)
	}

	// A workflow that lacks "blocked": the blocked rule has nothing to
	// validate its arg against — no match, never a guess.
	nc := testBoard()
	var keep []model.Status
	for _, s := range nc.Workflow.Statuses {
		if s.Key != "blocked" {
			keep = append(keep, s)
		}
	}
	nc.Workflow.Statuses = keep
	if h := Match(nc, "what's blocked"); h != nil {
		t.Errorf("Match(what's blocked) on a workflow without blocked = rule %s, want nil", h.Rule.Name)
	}
	// ready still stands (it is in the vocabulary).
	if h := Match(nc, "what's ready"); h == nil || h.Rule.Name != "ready" {
		t.Errorf("Match(what's ready) lost its vocabulary: %v", h)
	}

	// A workflow that lacks "in_progress": the inprogress rule has
	// nothing to validate its arg against — no match, never a guess.
	ninf := testBoard()
	var keepInf []model.Status
	for _, s := range ninf.Workflow.Statuses {
		if s.Key != "in_progress" {
			keepInf = append(keepInf, s)
		}
	}
	ninf.Workflow.Statuses = keepInf
	if h := Match(ninf, "what's in progress"); h != nil {
		t.Errorf("Match(what's in progress) on a workflow without in_progress = rule %s, want nil", h.Rule.Name)
	}
	// review still stands (it is in the vocabulary).
	if h := Match(ninf, "what's in review"); h == nil || h.Rule.Name != "review" {
		t.Errorf("Match(what's in review) lost its vocabulary: %v", h)
	}

	// No workflow at all: status rules cannot validate.
	nowf := &model.Board{Key: "wf", KeyPrefix: "LIA"}
	if h := Match(nowf, "what's blocked"); h != nil {
		t.Errorf("Match on a workflow-less board = rule %s, want nil", h.Rule.Name)
	}
}

// TestVerbList — the fail-closed answer carries every shipped rule.
func TestVerbList(t *testing.T) {
	s := VerbList()
	for i := range rules {
		name := rules[i].def.Name
		v, ok := verbLines[name]
		if !ok {
			t.Errorf("rule %s has no verb line", name)
			continue
		}
		for _, frag := range []string{v.example, v.call} {
			if !strings.Contains(s, frag) {
				t.Errorf("VerbList missing %q for rule %s:\n%s", frag, name, s)
			}
		}
	}
}

// --- the executor ---------------------------------------------------------

// fakeCaller is a Caller stub: canned pages, recorded calls.
type fakeCaller struct {
	t         *testing.T
	tasks     []model.Task
	task      *model.TaskState
	agents    []model.Agent
	entries   []model.AttentionEntry
	listErr   error
	getErr    error
	listCalls int
}

func (f *fakeCaller) ListTasks(_ context.Context, _ string, _ model.TaskFilter, limit, cursor int) (*model.Page[model.Task], error) {
	f.listCalls++
	if f.listErr != nil {
		return nil, f.listErr
	}
	if cursor >= len(f.tasks) {
		return &model.Page[model.Task]{Items: []model.Task{}}, nil
	}
	end := len(f.tasks)
	if limit > 0 && cursor+limit < end {
		end = cursor + limit
	}
	page := &model.Page[model.Task]{Items: f.tasks[cursor:end]}
	if end < len(f.tasks) {
		s := itoaCursor(end)
		page.NextCursor = &s
	}
	return page, nil
}

func itoaCursor(n int) string {
	if n == 0 {
		return "0"
	}
	digits := []byte{}
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}

func (f *fakeCaller) GetTask(_ context.Context, _, _, _ string) (*model.TaskState, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	return f.task, nil
}

func (f *fakeCaller) WhoBoard(_ context.Context, _ string) ([]model.Agent, error) {
	return f.agents, nil
}

func (f *fakeCaller) Attention(_ context.Context, _, _ string, limit, cursor int) (*model.Page[model.AttentionEntry], error) {
	if cursor >= len(f.entries) {
		return &model.Page[model.AttentionEntry]{Items: []model.AttentionEntry{}}, nil
	}
	end := len(f.entries)
	if limit > 0 && cursor+limit < end {
		end = cursor + limit
	}
	page := &model.Page[model.AttentionEntry]{Items: f.entries[cursor:end]}
	if end < len(f.entries) {
		s := itoaCursor(end)
		page.NextCursor = &s
	}
	return page, nil
}

func hitFor(t *testing.T, board *model.Board, q string) *Hit {
	t.Helper()
	h := Match(board, q)
	if h == nil {
		t.Fatalf("Match(%q) = nil (fixture regression)", q)
	}
	return h
}

func TestExecuteList(t *testing.T) {
	f := &fakeCaller{tasks: []model.Task{
		{Key: "LIA-1", Status: "blocked", Title: "one"},
		{Key: "LIA-2", Status: "blocked", Title: "two"},
	}}
	res, err := Execute(f, context.Background(), "test", "opencode", "what's blocked",
		hitFor(t, testBoard(), "what's blocked"))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.Intent != "blocked" || res.Call != "list" {
		t.Errorf("intent/call = %s/%s", res.Intent, res.Call)
	}
	if res.Args["status"] != "blocked" {
		t.Errorf("args = %v", res.Args)
	}
	if len(res.Items) != 2 || res.Items[0]["key"] != "LIA-1" {
		t.Errorf("items = %v", res.Items)
	}
	if res.Result == nil {
		t.Error("result is nil")
	}
	// The underlying call is the list read, verbatim.
	if f.listCalls != 1 {
		t.Errorf("list calls = %d, want 1", f.listCalls)
	}
}

func TestExecuteListPagesToCompletion(t *testing.T) {
	var tasks []model.Task
	for i := 0; i < 5; i++ {
		tasks = append(tasks, model.Task{Key: "LIA-" + itoaCursor(i), Status: "ready"})
	}
	f := &fakeCaller{tasks: tasks}
	res, err := Execute(f, context.Background(), "test", "opencode", "what's ready",
		hitFor(t, testBoard(), "what's ready"))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(res.Items) != 5 {
		t.Errorf("items = %d, want 5 (paged)", len(res.Items))
	}
}

func TestExecuteGetNamedError(t *testing.T) {
	wantErr := model.NotFound("task LIA-999")
	f := &fakeCaller{getErr: wantErr}
	_, err := Execute(f, context.Background(), "test", "opencode", "status of LIA-999",
		hitFor(t, testBoard(), "status of LIA-999"))
	if !errors.Is(err, wantErr) {
		t.Fatalf("err = %v, want the underlying call's named error %v", err, wantErr)
	}
}

func TestExecuteGetResult(t *testing.T) {
	f := &fakeCaller{task: &model.TaskState{Task: &model.Task{Key: "LIA-1", Status: "ready", Title: "one"}}}
	res, err := Execute(f, context.Background(), "test", "opencode", "status of LIA-1",
		hitFor(t, testBoard(), "status of LIA-1"))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	st, ok := res.Result.(*model.TaskState)
	if !ok || st.Task.Key != "LIA-1" {
		t.Errorf("result = %T %v", res.Result, res.Result)
	}
	if res.Call != "get" || res.Args["key"] != "LIA-1" {
		t.Errorf("call/args = %s %v", res.Call, res.Args)
	}
}

func TestExecuteWho(t *testing.T) {
	f := &fakeCaller{agents: []model.Agent{{Name: "opencode", Alive: true}}}
	res, err := Execute(f, context.Background(), "test", "opencode", "who's alive",
		hitFor(t, testBoard(), "who's alive"))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	agents, ok := res.Result.([]model.Agent)
	if !ok || len(agents) != 1 || agents[0].Name != "opencode" {
		t.Errorf("result = %T %v", res.Result, res.Result)
	}
	if res.Call != "who" {
		t.Errorf("call = %s", res.Call)
	}
}

func TestExecuteAttention(t *testing.T) {
	f := &fakeCaller{entries: []model.AttentionEntry{
		{Key: "LIA-1", Reasons: []model.AttentionReason{{Reason: "review-gate"}}},
	}}
	res, err := Execute(f, context.Background(), "test", "opencode", "what needs my attention",
		hitFor(t, testBoard(), "what needs my attention"))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.Call != "attention" || res.Args["actor"] != "opencode" {
		t.Errorf("call/args = %s %v", res.Call, res.Args)
	}
	entries, ok := res.Result.([]model.AttentionEntry)
	if !ok || len(entries) != 1 {
		t.Errorf("result = %T %v", res.Result, res.Result)
	}
}

func TestExecuteEmptyActorRefusal(t *testing.T) {
	f := &fakeCaller{}
	for _, q := range []string{"what's in my queue", "what needs my attention"} {
		_, err := Execute(f, context.Background(), "test", "", q, hitFor(t, testBoard(), q))
		if err == nil {
			t.Fatalf("Execute(%q, actor=\"\") succeeded, want the named refusal", q)
		}
		var me *model.Error
		if !errors.As(err, &me) || me.Code != model.CodeBadRequest {
			t.Fatalf("Execute(%q) err = %v, want BAD_REQUEST", q, err)
		}
		if !strings.Contains(me.Message, "actor") {
			t.Errorf("refusal message %q does not name the actor requirement", me.Message)
		}
	}
}
