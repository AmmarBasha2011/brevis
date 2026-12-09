package mcp

import (
	"bytes"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
)

// Fit holds a tool's answer to max bytes of text.
//
// NEVER A JSON CUT IN THE MIDDLE: an agent that parses half a document reads
// a wrong answer, not a short one. An answer over the ceiling is either cut
// by rows, staying valid JSON and saying so, or refused.
//
// rows names the field of the answer that is its list ("rows", "runs"). With
// it, rows are dropped from the end until the answer fits, and the answer
// gains "truncated": true and "truncatedRows", how many were left out.
// Without it, or when the answer has no such list, or when not even an empty
// list fits, the answer is an error that says how large it was: the agent
// narrows what it asks for.
func Fit(res Result, max int, rows string) Result {
	if len(res.Text) <= max {
		return res
	}
	// A document that fits once written compactly lost nothing.
	var compact bytes.Buffer
	if json.Compact(&compact, []byte(res.Text)) == nil && compact.Len() <= max {
		return Result{Text: compact.String(), IsError: res.IsError, Status: res.Status}
	}
	if cut, ok := cutRows(res.Text, max, rows); ok {
		return Result{Text: cut, IsError: res.IsError, Status: res.Status}
	}
	return TooLarge(len(res.Text), max)
}

// TooLarge is the answer in place of one of bytes bytes, over the ceiling max.
func TooLarge(bytes, max int) Result {
	text, _ := json.Marshal(map[string]any{"error": "response_too_large", "bytes": bytes, "maxBytes": max})
	return Result{Text: string(text), IsError: true, Status: http.StatusRequestEntityTooLarge}
}

// cutRows drops rows from the end of text's list until it fits in max.
func cutRows(text string, max int, field string) (string, bool) {
	if field == "" {
		return "", false
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal([]byte(text), &obj) != nil {
		return "", false
	}
	var rows []json.RawMessage
	if raw, ok := obj[field]; !ok || json.Unmarshal(raw, &rows) != nil || rows == nil {
		return "", false
	}
	obj["truncated"] = json.RawMessage("true")
	with := func(n int) string {
		kept, _ := json.Marshal(rows[:n])
		obj[field] = kept
		left, _ := json.Marshal(len(rows) - n)
		obj["truncatedRows"] = left
		out, _ := json.Marshal(obj)
		return string(out)
	}
	// The most rows that fit: the size grows with each row kept.
	n := sort.Search(len(rows), func(n int) bool { return len(with(n+1)) > max })
	out := with(n)
	if len(out) > max {
		// What is not the list is already over the ceiling.
		return "", false
	}
	return out, true
}

// Tail is a text answer as its last lines: the document
// {"totalLines","omittedLines","text"}, holding at most lines lines and at
// most max bytes, cut from the START so what is kept is the end. A log says
// how it ended on its last lines, and that is what a reader came for.
func Tail(res Result, lines, max int) Result {
	all := strings.Split(strings.TrimRight(res.Text, "\n"), "\n")
	if res.Text == "" {
		all = nil
	}
	kept := all
	if lines > 0 && len(kept) > lines {
		kept = kept[len(kept)-lines:]
	}
	for {
		text, _ := json.Marshal(map[string]any{
			"totalLines": len(all), "omittedLines": len(all) - len(kept), "text": strings.Join(kept, "\n"),
		})
		if len(text) <= max || len(kept) == 0 {
			return Result{Text: string(text), IsError: res.IsError, Status: res.Status}
		}
		// Halve until it fits: a line can be long, so counting bytes per
		// line would be a second estimate of what Marshal already knows.
		kept = kept[len(kept)-len(kept)/2:]
	}
}
