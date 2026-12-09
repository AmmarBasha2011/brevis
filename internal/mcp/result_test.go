package mcp_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"brevis.sh/brevis/internal/mcp"
)

// listOf is a route's list answer with n rows of about 100 bytes each.
func listOf(n int) string {
	rows := make([]string, n)
	for i := range rows {
		rows[i] = fmt.Sprintf(`{"slug":"workflow_%04d","note":"%s"}`, i, strings.Repeat("x", 64))
	}
	return `{"filter":{"page":1},"rows":[` + strings.Join(rows, ",") + `],"total":` + fmt.Sprint(n) + `}`
}

// AT THE CEILING THE ANSWER IS WHOLE: byte for byte what the route said.
func TestResultAtTheCeilingIsUntouched(t *testing.T) {
	text := listOf(10)
	for name, rows := range map[string]string{"a list": "rows", "not a list": ""} {
		got := mcp.Fit(mcp.Result{Text: text}, len(text), rows)
		if got.Text != text || got.IsError {
			t.Errorf("%s: the answer changed at exactly the ceiling", name)
		}
	}
}

// ONE BYTE OVER, A LIST LOSES ROWS FROM THE END and says so. What is left is
// valid JSON, fits, keeps every other field, and keeps as many rows as fit.
func TestResultOverTheCeilingAListLosesRowsFromTheEnd(t *testing.T) {
	text := listOf(50)
	for _, max := range []int{len(text) - 1, 2048, 600} {
		got := mcp.Fit(mcp.Result{Text: text}, max, "rows")
		if got.IsError {
			t.Fatalf("max %d: refused: %s", max, got.Text)
		}
		if len(got.Text) > max {
			t.Errorf("max %d: %d bytes", max, len(got.Text))
		}
		var body struct {
			Filter        map[string]int
			Rows          []struct{ Slug string }
			Total         int
			Truncated     bool
			TruncatedRows int
		}
		if err := json.Unmarshal([]byte(got.Text), &body); err != nil {
			t.Fatalf("max %d: not JSON: %v\n%s", max, err, got.Text)
		}
		if !body.Truncated || body.Total != 50 || body.Filter["page"] != 1 {
			t.Errorf("max %d: truncated %v, total %d, filter %v; want the rest of the answer kept", max, body.Truncated, body.Total, body.Filter)
		}
		if len(body.Rows) == 0 || len(body.Rows)+body.TruncatedRows != 50 {
			t.Errorf("max %d: %d rows kept and %d said to be left out; want them to add up to 50", max, len(body.Rows), body.TruncatedRows)
		}
		for i, r := range body.Rows {
			if r.Slug != fmt.Sprintf("workflow_%04d", i) {
				t.Fatalf("max %d: row %d is %s; want the first rows, in order", max, i, r.Slug)
			}
		}
		// One more row would not have fit.
		if room := max - len(got.Text); room >= 110 {
			t.Errorf("max %d: %d bytes unused; a row is about 100", max, room)
		}
	}
}

// OVER THE CEILING, WHAT IS NOT A LIST IS REFUSED, with how large it was, so
// the agent asks for less. Never half a document.
func TestResultOverTheCeilingWhatIsNotAListIsRefused(t *testing.T) {
	text := listOf(50)
	for name, c := range map[string]struct {
		text, rows string
		max        int
	}{
		"a tool that is not in rows":         {text, "", len(text) - 1},
		"a list field the answer lacks":      {text, "runs", len(text) - 1},
		"a field that is not a list":         {text, "total", len(text) - 1},
		"an answer that is not JSON":         {strings.Repeat("log line\n", 500), "rows", 1024},
		"a ceiling under the rest of fields": {`{"rows":[],"blob":"` + strings.Repeat("x", 4000) + `"}`, "rows", 1024},
	} {
		got := mcp.Fit(mcp.Result{Text: c.text}, c.max, c.rows)
		want := fmt.Sprintf(`{"bytes":%d,"error":"response_too_large","maxBytes":%d}`, len(c.text), c.max)
		if !got.IsError || got.Text != want {
			t.Errorf("%s: %+v; want isError and %s", name, got, want)
		}
	}
}

// A document that only fits written compactly lost nothing, and says nothing.
func TestResultAnAnswerThatFitsOnceCompactIsNotMarkedTruncated(t *testing.T) {
	spaced := "{\n  \"rows\": [ {\"slug\": \"a\"},   {\"slug\": \"b\"} ],\n      \"total\": 2\n}"
	got := mcp.Fit(mcp.Result{Text: spaced}, len(spaced)-1, "rows")
	if got.IsError || got.Text != `{"rows":[{"slug":"a"},{"slug":"b"}],"total":2}` {
		t.Errorf("answer = %+v; want every row and no truncated flag", got)
	}
}

// A refusal of the route that is cut stays a refusal.
func TestResultACutErrorIsStillAnError(t *testing.T) {
	text := listOf(50)
	if got := mcp.Fit(mcp.Result{Text: text, IsError: true}, 2048, "rows"); !got.IsError {
		t.Error("isError was lost in the cut")
	}
}

// THE REGISTRY APPLIES THE FILE'S CEILING to every tool, with the tool saying
// which field is its list.
func TestResultTheRegistryHoldsEveryToolToTheCeiling(t *testing.T) {
	cfg, err := mcp.ParseConfig([]byte("name: brevis\ntools:\n  workflows: true\n  runs: true\nlimits:\n  max_response_bytes: 16KiB\n"))
	if err != nil {
		t.Fatal(err)
	}
	big := listOf(400) // about 40 KiB
	r := mcp.NewRegistry(cfg, func(context.Context, mcp.Principal, mcp.Tool, json.RawMessage) (mcp.Result, error) {
		return mcp.Result{Text: big}, nil
	}, quiet())
	list := tool("list_workflows", mcp.GroupWorkflows)
	list.Rows = "rows"
	if err := r.Add(list, tool("get_run", mcp.GroupRuns)); err != nil {
		t.Fatal(err)
	}
	p := mcp.Principal{Scopes: []string{"workflows", "runs"}}
	cut, err := r.Call(context.Background(), p, "list_workflows", json.RawMessage(`{}`))
	if err != nil || cut.IsError || len(cut.Text) > 16<<10 || !strings.Contains(cut.Text, `"truncated":true`) {
		t.Errorf("a list: %d bytes, isError %v, %v; want it cut under 16 KiB", len(cut.Text), cut.IsError, err)
	}
	whole, err := r.Call(context.Background(), p, "get_run", json.RawMessage(`{}`))
	if err != nil || !whole.IsError || !strings.Contains(whole.Text, "response_too_large") {
		t.Errorf("not a list: %+v, %v; want it refused", whole, err)
	}
}

func TestTailKeepsTheEndAndSaysWhatItLeftOut(t *testing.T) {
	read := func(res mcp.Result) (total, omitted int, text string) {
		t.Helper()
		var out struct {
			TotalLines, OmittedLines int
			Text                     string
		}
		if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
			t.Fatalf("%v: %s", err, res.Text)
		}
		return out.TotalLines, out.OmittedLines, out.Text
	}
	log := "one\ntwo\nthree\nfour\n"

	if total, omitted, text := read(mcp.Tail(mcp.Result{Text: log}, 200, 1<<20)); total != 4 || omitted != 0 || text != "one\ntwo\nthree\nfour" {
		t.Errorf("a short log: %d %d %q", total, omitted, text)
	}
	if total, omitted, text := read(mcp.Tail(mcp.Result{Text: log}, 2, 1<<20)); total != 4 || omitted != 2 || text != "three\nfour" {
		t.Errorf("the last two: %d %d %q", total, omitted, text)
	}
	if total, omitted, text := read(mcp.Tail(mcp.Result{}, 200, 1<<20)); total != 0 || omitted != 0 || text != "" {
		t.Errorf("an empty log: %d %d %q", total, omitted, text)
	}
	// Over the ceiling in bytes: still JSON, still the end, and it fits.
	long := strings.Repeat(strings.Repeat("x", 99)+"\n", 1000) + "the last line\n"
	res := mcp.Tail(mcp.Result{Text: long}, 5000, 4096)
	total, omitted, text := read(res)
	if len(res.Text) > 4096 || total != 1001 || omitted == 0 || omitted >= 1001 || !strings.HasSuffix(text, "the last line") {
		t.Errorf("a long log: %d bytes, %d of %d omitted, ends %q", len(res.Text), omitted, total, text[max(0, len(text)-20):])
	}
}
