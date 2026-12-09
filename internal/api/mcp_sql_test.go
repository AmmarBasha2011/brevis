package api_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"brevis.sh/brevis/internal/api"
	"brevis.sh/brevis/internal/infrastructure/sqlserve"
)

const (
	mcpSQLFile      = "name: brevis\ntools:\n  sql: true\n"
	mcpSQLWriteFile = "name: brevis\ntools:\n  sql: true\n  sql_write: true\n"
)

// mcpSQL is an engine with a SQL service behind it and one mcp token.
func mcpSQL(t *testing.T, file string, scopes ...string) (*warehouse, *api.Server) {
	t.Helper()
	w, ui := browsing(t)
	return w, mcpEngineOf(t, ui, mcpConfig(t, file), mcpTokens{scopes: scopes})
}

func mcpTool(t *testing.T, s *api.Server, name, args string) (map[string]any, bool) {
	t.Helper()
	text, isError := toolText(t, rpc(t, s,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":`+args+`}}`))
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("%s did not answer JSON: %v\n%s", name, err, text)
	}
	return out, isError
}

func mcpHints(t *testing.T, s *api.Server) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, raw := range rpc(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)["result"].(map[string]any)["tools"].([]any) {
		tool := raw.(map[string]any)
		out[tool["name"].(string)] = tool["annotations"].(map[string]any)
	}
	return out
}

// THE AGENT ANSWERS "HOW MANY ROWS DOES THIS TABLE HAVE?": it finds the
// connection and its tables, reads the columns, and runs a statement, each
// through the door the console's SQL screen uses.
func TestMCPSQLToolsAnswerWhatTheWorkbenchReads(t *testing.T) {
	w, s := mcpSQL(t, mcpSQLFile, "sql")

	hints := mcpHints(t, s)
	for _, name := range []string{"sql_tree", "sql_describe", "sql_query", "sql_cost"} {
		if h := hints[name]; h == nil || h["readOnlyHint"] != true || h["destructiveHint"] != false {
			t.Errorf("%s = %v; want it listed, read-only", name, h)
		}
	}
	if len(hints) != 4 {
		t.Errorf("tools = %v; want the four sql tools alone", hints)
	}

	tree, isError := mcpTool(t, s, "sql_tree", `{}`)
	if isError || tree["target"] != probeTarget || len(tree["connections"].([]any)) != 1 {
		t.Fatalf("sql_tree = %v", tree)
	}
	if schemas := tree["tree"].(map[string]any)["schemas"].([]any); len(schemas) != 1 {
		t.Errorf("schemas = %v", schemas)
	}

	cols, isError := mcpTool(t, s, "sql_describe", `{"target":"`+probeTarget+`","schema":"sales","name":"daily"}`)
	if isError || len(cols["columns"].([]any)) != 2 {
		t.Errorf("sql_describe = %v", cols)
	}

	w.query = `{"columns":["n"],"rows":[[42]],"limit":100}`
	res, isError := mcpTool(t, s, "sql_query", `{"target":"`+probeTarget+`","q":"SELECT count(*) AS n FROM sales.daily"}`)
	if isError || len(res["rows"].([]any)) != 1 {
		t.Fatalf("sql_query = %v", res)
	}
	if got := w.asked["/v1/query"]["statement"]; got != "SELECT count(*) AS n FROM sales.daily" {
		t.Errorf("the service was asked %v", got)
	}

	// Nothing to price is an answer, not a failure and not an empty text.
	w.status["/v1/estimate"] = 500
	cost, isError := mcpTool(t, s, "sql_cost", `{"target":"`+probeTarget+`","q":"SELECT 1"}`)
	if isError || cost["status"] != float64(204) {
		t.Errorf("sql_cost = %v, error %v; want the 204 said", cost, isError)
	}
}

// WRITING IS THE TOKEN'S TO HAVE, AND DECIDED BY THE TARGET: a statement
// reaches a connection that accepts writes only with sql_write on in the file
// AND in the token's scopes. The engine never reads the statement to decide.
func TestMCPSQLQueryReachesAWritableTargetOnlyWithSQLWrite(t *testing.T) {
	call := `{"target":"` + probeTarget + `","q":"SELECT 1"}`
	for name, c := range map[string]struct {
		file   string
		scopes []string
		passes bool
	}{
		"the group off": {mcpSQLFile, []string{"sql", "sql_write"}, false},
		"no such scope": {mcpSQLWriteFile, []string{"sql"}, false},
		"both, it runs": {mcpSQLWriteFile, []string{"sql", "sql_write"}, true},
	} {
		w, s := mcpSQL(t, c.file, c.scopes...)
		w.objects = `{"relations":[],"writable":true}`
		got, isError := mcpTool(t, s, "sql_query", call)
		_, ran := w.asked["/v1/query"]
		if c.passes {
			if isError || !ran {
				t.Errorf("%s: %v, ran %v; want the statement run", name, got, ran)
			}
			if h := mcpHints(t, s)["sql_query"]; h["destructiveHint"] != true || h["readOnlyHint"] != false {
				t.Errorf("%s: hints = %v; want destructive", name, h)
			}
			continue
		}
		if !isError || got["error"] != "sql_write_not_allowed" || ran {
			t.Errorf("%s: %v, ran %v; want sql_write_not_allowed and nothing run", name, got, ran)
		}
	}
}

// A connection that cannot say whether it accepts writes is refused for a
// token that may not write: the missing answer is the dangerous one.
func TestMCPSQLQueryIsRefusedWhenTheTargetCannotBeVerified(t *testing.T) {
	w, s := mcpSQL(t, mcpSQLFile, "sql")
	w.status["/v1/objects"] = 502
	got, isError := mcpTool(t, s, "sql_query", `{"target":"`+probeTarget+`","q":"SELECT 1"}`)
	if _, ran := w.asked["/v1/query"]; !isError || got["error"] != "sql_target_unverified" || ran {
		t.Errorf("%v, ran %v; want sql_target_unverified and nothing run", got, ran)
	}
}

// A target the catalog does not know is the route's own 404, and the service
// is not asked about it at all.
func TestMCPSQLQueryOnAnUnknownTargetIsTheRoutes404(t *testing.T) {
	w, s := mcpSQL(t, mcpSQLFile, "sql")
	got, isError := mcpTool(t, s, "sql_query", `{"target":"bigquery://nope/x/y","q":"SELECT 1"}`)
	if !isError || got["error"] != "unknown_destination" || len(w.calls) != 0 {
		t.Errorf("%v, service calls %v; want unknown_destination and no call", got, w.calls)
	}
}

// The service's own refusal reaches the agent as it reaches the console.
func TestMCPSQLTheServicesRefusalComesBackWithItsReason(t *testing.T) {
	w, s := mcpSQL(t, mcpSQLFile, "sql")
	w.status["/v1/query"], w.query = 400, `{"error":"this service only reads"}`
	got, isError := mcpTool(t, s, "sql_query", `{"target":"`+probeTarget+`","q":"DELETE FROM t"}`)
	if !isError || got["error"] != "refused" || got["detail"] != "this service only reads" {
		t.Errorf("%v", got)
	}
}

// THE STATEMENT IS IN THE AUDIT LINE (the owner's decision): of a query, what
// was asked is the trail.
func TestMCPSQLTheStatementIsAudited(t *testing.T) {
	w := &warehouse{objects: `{"relations":[]}`, query: `{"columns":["n"],"rows":[["1"]]}`, status: map[string]int{}}
	var log bytes.Buffer
	ui := consoleOf(t, sqlserve.New(w.start(t).URL, ""), signedIn, probeTarget, "bigquery").
		WithLogger(slog.New(slog.NewTextHandler(&log, nil)))
	s := mcpEngineOf(t, ui, mcpConfig(t, mcpSQLFile), mcpTokens{scopes: []string{"sql"}})
	mcpTool(t, s, "sql_query", `{"target":"`+probeTarget+`","q":"SELECT 7 AS lucky"}`)
	if !strings.Contains(log.String(), `arg.q="SELECT 7 AS lucky"`) || !strings.Contains(log.String(), "tool=sql_query") {
		t.Errorf("the audit line lacks the statement:\n%s", log.String())
	}
}
