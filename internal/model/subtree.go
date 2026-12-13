// SPDX-License-Identifier: AGPL-3.0-only

// subtree.go — the wire types of the subtree bulk move (LIA-251): the
// envelope one call returns, with the per-row results. The report is the
// CLI's exit-code input (refused > 0 → non-zero) and the REST/MCP payload
// (200 even when rows were refused: per-row refusal is data, not an HTTP
// error).
package model

// SubtreeRowResult is the outcome of one row in a subtree move. From is
// the status read just before the row's move attempt; Code and Message
// are set on refusal (the canonical error of the row's own MoveTask).
type SubtreeRowResult struct {
	Key     string `json:"key"`
	From    string `json:"from"`
	OK      bool   `json:"ok"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

// SubtreeMoveReport is the bulk result: every row of the subtree (the
// root plus all descendants, children before parent), in post-order, with
// the succeeded/refused split. Rows is never nil (an empty subtree is
// impossible — the root is always a row; [] only when the root lookup
// itself failed, which is an error, not a report).
type SubtreeMoveReport struct {
	Board     string             `json:"board"`
	Root      string             `json:"root"`
	To        string             `json:"to"`
	Rows      []SubtreeRowResult `json:"rows"`
	Succeeded int                `json:"succeeded"`
	Refused   int                `json:"refused"`
}
