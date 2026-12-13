// SPDX-License-Identifier: AGPL-3.0-only

// resume.go — the E4 resume summaries CLI surface (plan M8 §5 D2):
//
//	task get <key> --resume
//
// UC5: a session dies mid-task; the successor resumes from the task's
// thread. The deterministic brief (facts / open questions / decisions)
// is the output: the same last-20 window `task get` carries (TaskState).
// The optional LLM prose layer folds the comment thread into a short
// summary when LLM_BASE_URL is configured — the M7 §2.3 gate: unset ⇒
// the client is never constructed ⇒ zero calls; failure ⇒ the brief
// stands, a warning on stderr, exit 0 (the handoff never blocks on the
// LLM). The facts section is never LLM-touched: the comment thread is
// the LLM's only board input.
package cli

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/Greg-GB/liaisely/internal/llm"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/resume"
)

// resumeTask renders the resume brief for st on stdout and appends the
// optional LLM prose line. The deterministic brief always stands: the
// LLM is a writer, not a participant (plan M8 locked decision 2).
func (a *App) resumeTask(st *model.TaskState, board string) int {
	if st == nil || st.Task == nil {
		a.failf(model.CodeNotFound, "task not found")
		return 1
	}
	ctx, cancel := context.WithTimeout(ctx(), 90*time.Second)
	defer cancel()

	// The workflow's primary end key ("" when the read degraded: the
	// brief then carries approve-notes only, never a misread
	// done-note).
	endKey := ""
	if b, err := a.Svc.GetBoard(ctx, board); err == nil && b != nil && b.Workflow != nil {
		if stt, err := b.Workflow.PrimaryEnd(); err == nil {
			endKey = stt.Key
		}
	}

	brief := resume.Compose(st.Task.Key, endKey, st.Comments, st.Activity)
	text := brief.Text()

	// The LLM layer is env-gated inline (deliberately not a shared
	// helper: the in-flight M8 D1 PR adds its own llmClientFromEnv to
	// this package — a same-named helper would collide at merge).
	// Unset LLM_BASE_URL ⇒ the client is never constructed ⇒ zero
	// calls, ever.
	var (
		prose     string
		renderErr error
	)
	if len(st.Comments) > 0 {
		if base := os.Getenv("LLM_BASE_URL"); base != "" {
			if !llm.IsURL(base) {
				a.failf(model.CodeBadRequest, "LLM_BASE_URL is set but is not a valid http(s) URL")
				return 1
			}
			client := llm.New(base, os.Getenv("LLM_MODEL"), 30*time.Second)
			_, prose, renderErr = resume.Render(ctx, client, brief, st.Comments)
		}
	}

	fmt.Fprintln(os.Stdout, text)
	if prose != "" {
		fmt.Fprintln(os.Stdout, "resume: "+prose)
	}
	if renderErr != nil {
		// The LLM never blocks the handoff (plan M7 §2.3): the
		// deterministic brief is already on stdout, the failure is
		// logged, and the command still succeeds.
		fmt.Fprintf(os.Stderr, "task get --resume: LLM render failed (%v) — the deterministic brief stands\n", renderErr)
	}
	return 0
}
