// SPDX-License-Identifier: AGPL-3.0-only

// exportview.go — the human-friendly board export (LIA-455): the CSV and
// self-contained HTML snapshots of the machine export (the JSON shape
// stays the backup unit; these are the reporting faces).
//
// The golden-export law: the output is a pure function of the export
// value — byte-stable for a fixed board state. No wall-clock fields: the
// machine shape's exported_at (the wall-clock stamp) stays out of both
// variants; every field comes from the board's durable state. The HTML
// is hand-rolled and self-contained (no external assets — the
// artifact-render precedent: escape-first, inline style, no scripts).

package exportview

import (
	"encoding/csv"
	"fmt"
	"html"
	"strconv"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// The export format values (the CLI flag and the REST query parameter).
const (
	FormatCSV  = "csv"
	FormatHTML = "html"
)

// columns — the row per task (the row's law): key, board, title, status,
// assignee, reviewer, labels, created, updated, due, note count.
var columns = []string{
	"key", "board", "title", "status", "assignee", "reviewer",
	"labels", "created", "updated", "due", "note_count",
}

// noteCounts is the per-task comment count (the "note count" column).
func noteCounts(comments []model.Comment) map[string]int {
	counts := make(map[string]int, len(comments))
	for _, c := range comments {
		counts[c.Task]++
	}
	return counts
}

// taskRow is one task's export row (the shared CSV/HTML source).
func taskRow(t model.Task, counts map[string]int) []string {
	due := ""
	if t.Due != nil {
		due = t.Due.UTC().Format(time.RFC3339)
	}
	return []string{
		t.Key, t.Board, t.Title, t.Status, t.Assignee, t.Reviewer,
		strings.Join(t.Labels, ";"),
		t.CreatedAt.UTC().Format(time.RFC3339),
		t.UpdatedAt.UTC().Format(time.RFC3339),
		due,
		strconv.Itoa(counts[t.Key]),
	}
}

// CSV renders the export as CSV: the header row + one row per task, in
// the export's task order (the store's AllTasks order — the machine
// export's own order). encoding/csv does the quoting (a title with a
// comma, a quote, or a newline stays one row).
func CSV(exp *model.Export) (string, error) {
	var sb strings.Builder
	w := csv.NewWriter(&sb)
	if err := w.Write(columns); err != nil {
		return "", err
	}
	counts := noteCounts(exp.Comments)
	for _, t := range exp.Tasks {
		if err := w.Write(taskRow(t, counts)); err != nil {
			return "", err
		}
	}
	w.Flush()
	return sb.String(), w.Error()
}

// HTML renders the export as a self-contained snapshot: the board's
// key, its workflow's statuses, and one table with the CSV's columns.
// No external assets, no scripts — the file is the whole snapshot.
func HTML(exp *model.Export) string {
	statuses := make([]string, 0, len(exp.Workflow.Statuses))
	for _, s := range exp.Workflow.Statuses {
		statuses = append(statuses, html.EscapeString(s.Label+" ("+s.Key+")"))
	}
	var sb strings.Builder
	sb.WriteString("<!DOCTYPE html>\n<html>\n<head>\n")
	sb.WriteString("<meta charset=\"utf-8\">\n")
	fmt.Fprintf(&sb, "<title>Board export — %s</title>\n", html.EscapeString(exp.Board.Key))
	sb.WriteString("<style>body{font-family:system-ui,sans-serif;margin:2rem;color:#1a1a1a}table{border-collapse:collapse;width:100%}th,td{border:1px solid #999;padding:4px 8px;text-align:left;font-size:14px}th{background:#eee}tr:nth-child(even){background:#f7f7f7}</style>\n")
	sb.WriteString("</head>\n<body>\n")
	fmt.Fprintf(&sb, "<h1>Board %s</h1>\n", html.EscapeString(exp.Board.Key))
	fmt.Fprintf(&sb, "<p>Workflow: %s</p>\n", strings.Join(statuses, " &rarr; "))
	fmt.Fprintf(&sb, "<p>%d task(s), %d comment(s)</p>\n", len(exp.Tasks), len(exp.Comments))
	sb.WriteString("<table>\n<tr>")
	for _, c := range columns {
		fmt.Fprintf(&sb, "<th>%s</th>", html.EscapeString(c))
	}
	sb.WriteString("</tr>\n")
	counts := noteCounts(exp.Comments)
	for _, t := range exp.Tasks {
		sb.WriteString("<tr>")
		for _, cell := range taskRow(t, counts) {
			fmt.Fprintf(&sb, "<td>%s</td>", html.EscapeString(cell))
		}
		sb.WriteString("</tr>\n")
	}
	sb.WriteString("</table>\n</body>\n</html>\n")
	return sb.String()
}
