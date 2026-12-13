// SPDX-License-Identifier: AGPL-3.0-only

package exportview

import (
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// seededExport is the golden scenario: three tasks in the store's order
// (id order), the workflow's statuses, and the comments (two on T-1,
// one on T-3).
func seededExport() *model.Export {
	t0 := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	t1 := time.Date(2026, 11, 2, 11, 30, 0, 0, time.UTC)
	t2 := time.Date(2026, 11, 3, 9, 15, 0, 0, time.UTC)
	due := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	return &model.Export{
		Version: "1",
		Board:   model.Board{Key: "gold"},
		Workflow: model.Workflow{Statuses: []model.Status{
			{Key: "ready", Label: "Ready"},
			{Key: "done", Label: "Done"},
		}},
		Tasks: []model.Task{
			{
				Key: "T-1", Board: "gold", Title: "Ship it", Status: "ready",
				Assignee: "hermes", Reviewer: "greg", Labels: []string{"p1", "ui"},
				CreatedAt: t0, UpdatedAt: t1, Due: &due,
			},
			{
				Key: "T-2", Board: "gold", Title: `Blocker, with "quotes"`, Status: "done",
				Assignee: "opencode", CreatedAt: t1, UpdatedAt: t2,
			},
			{
				Key: "T-3", Board: "gold", Title: "Cancelled row", Status: "done",
				CreatedAt: t2, UpdatedAt: t2,
			},
		},
		Comments: []model.Comment{
			{ID: 1, Task: "T-1", Author: "hermes", Body: "b1"},
			{ID: 2, Task: "T-1", Author: "greg", Body: "b2"},
			{ID: 3, Task: "T-3", Author: "hermes", Body: "b3"},
		},
	}
}

// TestGoldenCSV pins the CSV byte-for-byte (the golden-export law): the
// header + one row per task in the export's order, the note counts
// resolved, the due in UTC RFC3339, the comma/quote title quoted by
// encoding/csv.
func TestGoldenCSV(t *testing.T) {
	got, err := CSV(seededExport())
	if err != nil {
		t.Fatalf("csv: %v", err)
	}
	want := "key,board,title,status,assignee,reviewer,labels,created,updated,due,note_count\n" +
		"T-1,gold,Ship it,ready,hermes,greg,p1;ui,2026-11-01T10:00:00Z,2026-11-02T11:30:00Z,2026-12-01T09:00:00Z,2\n" +
		"T-2,gold,\"Blocker, with \"\"quotes\"\"\",done,opencode,,,2026-11-02T11:30:00Z,2026-11-03T09:15:00Z,,0\n" +
		"T-3,gold,Cancelled row,done,,,,2026-11-03T09:15:00Z,2026-11-03T09:15:00Z,,1\n"
	if got != want {
		t.Fatalf("golden csv:\n got %q\nwant %q", got, want)
	}
}

// TestCSVRoundTrip pins the CSV's shape through the parser: the header,
// the row count, and a parsed row's values (the golden bytes above are
// the byte-stable half; this half pins the semantics).
func TestCSVRoundTrip(t *testing.T) {
	body, err := CSV(seededExport())
	if err != nil {
		t.Fatalf("csv: %v", err)
	}
	rows := strings.Split(strings.TrimRight(body, "\n"), "\n")
	if len(rows) != 4 {
		t.Fatalf("row count: %d, want 4 (header + 3 tasks):\n%s", len(rows), body)
	}
	if rows[0] != "key,board,title,status,assignee,reviewer,labels,created,updated,due,note_count" {
		t.Fatalf("header: %q", rows[0])
	}
	// T-1's row: the labels joined with ";", the due in UTC RFC3339,
	// the note count 2.
	want := "T-1,gold,Ship it,ready,hermes,greg,p1;ui,2026-11-01T10:00:00Z,2026-11-02T11:30:00Z,2026-12-01T09:00:00Z,2"
	if rows[1] != want {
		t.Fatalf("T-1 row:\n got %q\nwant %q", rows[1], want)
	}
	// T-2's row: the comma/quote title quoted by encoding/csv.
	if !strings.Contains(rows[2], `Blocker, with ""quotes""`) {
		t.Fatalf("T-2 row (title quoting): %q", rows[2])
	}
	// T-2's key column stays bare (no comma in the key).
	if !strings.HasPrefix(rows[2], "T-2,gold,") {
		t.Fatalf("T-2 row (key column): %q", rows[2])
	}
}

// TestDeterministic pins the golden-export law: the same export value
// composes to the same bytes, every time (CSV and HTML).
func TestDeterministic(t *testing.T) {
	exp := seededExport()
	a1, err := CSV(exp)
	if err != nil {
		t.Fatalf("csv: %v", err)
	}
	a2, _ := CSV(exp)
	if a1 != a2 {
		t.Fatal("the same export composed to different CSV bytes")
	}
	if HTML(exp) != HTML(exp) {
		t.Fatal("the same export composed to different HTML bytes")
	}
}

// TestHTMLShape pins the snapshot: the board's key, the workflow's
// statuses, every task row, the note counts — and the self-contained
// law (no external assets: no scripts, no links out, no @import; the
// title escapes).
func TestHTMLShape(t *testing.T) {
	body := HTML(seededExport())
	for _, want := range []string{
		"<title>Board export — gold</title>",
		"Ready (ready) &rarr; Done (done)",
		"3 task(s), 3 comment(s)",
		"<td>Ship it</td>",
		"<td>Blocker, with &#34;quotes&#34;</td>",
		"<td>2</td>",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("html missing %q", want)
		}
	}
	for _, banned := range []string{"<script", "<link", "http://", "https://", "@import"} {
		if strings.Contains(body, banned) {
			t.Fatalf("html carries an external asset or script: %q", banned)
		}
	}
}

// TestEmptyBoard pins the bare shape: one header row, no task rows; the
// HTML still renders (0 tasks).
func TestEmptyBoard(t *testing.T) {
	exp := &model.Export{Board: model.Board{Key: "empty"}}
	body, err := CSV(exp)
	if err != nil {
		t.Fatalf("csv: %v", err)
	}
	if strings.Count(strings.TrimRight(body, "\n"), "\n") != 0 {
		t.Fatalf("empty csv (want header only):\n%s", body)
	}
	if !strings.Contains(HTML(exp), "0 task(s)") {
		t.Fatal("empty html missing the 0-task line")
	}
}
