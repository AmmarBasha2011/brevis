package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"unicode/utf8"

	"brevis.sh/brevis/internal/mcp"
)

func registryConfig(t *testing.T, on ...string) *mcp.Config {
	t.Helper()
	file := "name: brevis\ntools:\n"
	for _, g := range on {
		file += "  " + g + ": true\n"
	}
	c, err := mcp.ParseConfig([]byte(file))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func tool(name string, group mcp.Group) mcp.Tool {
	return mcp.Tool{
		Name: name, Group: group, Description: "What " + name + " does.",
		Input: &mcp.Schema{Type: "object", Properties: map[string]*mcp.Schema{
			"limit": {Type: "integer", Description: "How many.", Minimum: mcp.Bound(1), Maximum: mcp.Bound(100)},
		}},
		Route: mcp.Route{Method: "GET", Path: "/api/" + name, Query: []string{"limit"}},
	}
}

// echo is a dispatcher that answers what it was asked to run.
func echo(calls *[]string) mcp.Dispatcher {
	return func(_ context.Context, p mcp.Principal, t mcp.Tool, args json.RawMessage) (mcp.Result, error) {
		*calls = append(*calls, p.Name+" "+t.Name+" "+string(args))
		return mcp.Result{Text: "ran " + t.Name}, nil
	}
}

func names(list []mcp.Listed) string {
	out := make([]string, len(list))
	for i, l := range list {
		out[i] = l.Name
	}
	return strings.Join(out, ",")
}

func quiet() *slog.Logger { return slog.New(slog.DiscardHandler) }

// A TOOL EXISTS FOR A CALLER WHEN THE FILE TURNS ITS GROUP ON AND THE TOKEN
// HAS THE SCOPE. Either one missing and the tool is not there: the operator
// switches a capability off for everyone, a token narrows it for one agent.
func TestRegistryListsWhatTheFileAndTheTokenBothAllow(t *testing.T) {
	r := mcp.NewRegistry(registryConfig(t, "workflows", "runs", "trigger"), echo(new([]string)), quiet())
	if err := r.Add(tool("list_workflows", mcp.GroupWorkflows), tool("list_runs", mcp.GroupRuns),
		tool("trigger_workflow", mcp.GroupTrigger), tool("sql_query", mcp.GroupSQL)); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for scopes, want := range map[string]string{
		"workflows,runs,trigger,sql": "list_workflows,list_runs,trigger_workflow", // sql is off in the file
		"workflows":                  "list_workflows",
		"runs,sql":                   "list_runs",
		"sql":                        "",
		"":                           "",
	} {
		p := mcp.Principal{Name: "agent"}
		if scopes != "" {
			p.Scopes = strings.Split(scopes, ",")
		}
		if got := names(r.List(ctx, p)); got != want {
			t.Errorf("scopes %q list %q; want %q", scopes, got, want)
		}
	}
}

// What tools/list says of a tool: its schema as JSON Schema, closed, and the
// hints of its group unless the tool has its own.
func TestRegistryDescribesAToolWithItsSchemaAndHints(t *testing.T) {
	r := mcp.NewRegistry(registryConfig(t, "workflows", "trigger", "sql", "sql_write", "schedule"), echo(new([]string)), quiet())
	cancel := tool("cancel_run", mcp.GroupTrigger)
	cancel.Hints = &mcp.Hints{Destructive: true, Idempotent: true}
	if err := r.Add(tool("list_workflows", mcp.GroupWorkflows), tool("trigger_workflow", mcp.GroupTrigger), cancel,
		tool("sql_execute", mcp.GroupSQLWrite), tool("pause_workflow", mcp.GroupSchedule)); err != nil {
		t.Fatal(err)
	}
	list := r.List(context.Background(), mcp.Principal{Scopes: []string{"workflows", "trigger", "sql", "sql_write", "schedule"}})
	got := map[string]mcp.Listed{}
	for _, l := range list {
		got[l.Name] = l
	}
	read := got["list_workflows"]
	if read.Description != "What list_workflows does." {
		t.Errorf("description = %q", read.Description)
	}
	same(t, string(read.InputSchema), `{"type":"object","additionalProperties":false,"properties":{
		"limit":{"type":"integer","description":"How many.","minimum":1,"maximum":100}}}`)
	for name, want := range map[string]mcp.Annotations{
		"list_workflows":   {ReadOnly: true, Idempotent: true},
		"trigger_workflow": {},
		"cancel_run":       {Destructive: true, Idempotent: true},
		"sql_execute":      {Destructive: true},
		"pause_workflow":   {Idempotent: true},
	} {
		if got[name].Annotations != want {
			t.Errorf("%s: hints %+v; want %+v", name, got[name].Annotations, want)
		}
	}
}

// A TOOL OUT OF REACH IS A TOOL THAT DOES NOT EXIST: the same error for a
// name nobody registered, a group the file keeps off and a scope the token
// lacks, so an answer never confirms what a token cannot see.
func TestRegistryAToolOutOfReachIsUnknown(t *testing.T) {
	var calls []string
	r := mcp.NewRegistry(registryConfig(t, "workflows"), echo(&calls), quiet())
	if err := r.Add(tool("list_workflows", mcp.GroupWorkflows), tool("list_runs", mcp.GroupRuns)); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for name, c := range map[string]struct {
		scopes []string
		tool   string
	}{
		"never registered":      {[]string{"workflows", "runs"}, "drop_everything"},
		"group off in the file": {[]string{"workflows", "runs"}, "list_runs"},
		"scope not in token":    {[]string{"runs"}, "list_workflows"},
	} {
		_, err := r.Call(ctx, mcp.Principal{Name: "agent", Scopes: c.scopes}, c.tool, json.RawMessage(`{}`))
		if !errors.Is(err, mcp.ErrUnknownTool) {
			t.Errorf("%s: err = %v; want ErrUnknownTool", name, err)
		}
	}
	if len(calls) != 0 {
		t.Errorf("dispatched %v", calls)
	}
	res, err := r.Call(ctx, mcp.Principal{Name: "agent", Scopes: []string{"workflows"}}, "list_workflows", json.RawMessage(`{"limit":5}`))
	if err != nil || res.Text != "ran list_workflows" || strings.Join(calls, "|") != `agent list_workflows {"limit":5}` {
		t.Errorf("a tool in reach: %+v, %v, dispatched %v", res, err, calls)
	}
}

// Arguments off the schema never reach the route.
func TestRegistryRefusesArgumentsOffTheSchemaBeforeDispatching(t *testing.T) {
	var calls []string
	r := mcp.NewRegistry(registryConfig(t, "workflows"), echo(&calls), quiet())
	if err := r.Add(tool("list_workflows", mcp.GroupWorkflows)); err != nil {
		t.Fatal(err)
	}
	_, err := r.Call(context.Background(), mcp.Principal{Scopes: []string{"workflows"}}, "list_workflows", json.RawMessage(`{"limit":"ten"}`))
	var bad *mcp.ArgsError
	if !errors.As(err, &bad) || bad.Msg != "limit must be an integer" {
		t.Errorf("err = %v; want an ArgsError naming limit", err)
	}
	if len(calls) != 0 {
		t.Errorf("dispatched %v", calls)
	}
}

// THE TABLES ARE CODE: a name used twice, a name a client could not send, a
// group that does not exist or a schema that checks nothing is an error when
// the tool is registered, which a test of the tables turns into a failure.
func TestRegistryRefusesAMalformedStaticTool(t *testing.T) {
	for name, mutate := range map[string]func(*mcp.Tool){
		"an uppercase name":       func(t *mcp.Tool) { t.Name = "ListRuns" },
		"a name with a dash":      func(t *mcp.Tool) { t.Name = "list-runs" },
		"an empty name":           func(t *mcp.Tool) { t.Name = "" },
		"a name of 65 characters": func(t *mcp.Tool) { t.Name = strings.Repeat("a", 65) },
		"an unknown group":        func(t *mcp.Tool) { t.Group = "admin" },
		"no description":          func(t *mcp.Tool) { t.Description = "" },
		"no input":                func(t *mcp.Tool) { t.Input = nil },
		"an input that is a list": func(t *mcp.Tool) { t.Input = &mcp.Schema{Type: "array", Items: &mcp.Schema{Type: "string"}} },
		"a property of no type":   func(t *mcp.Tool) { t.Input.Properties["limit"] = &mcp.Schema{} },
		"a required non-property": func(t *mcp.Tool) { t.Input.Required = []string{"slug"} },
	} {
		bad := tool("list_runs", mcp.GroupRuns)
		mutate(&bad)
		r := mcp.NewRegistry(registryConfig(t, "runs"), nil, quiet())
		if err := r.Add(bad); err == nil {
			t.Errorf("%s: registered", name)
		}
	}
	r := mcp.NewRegistry(registryConfig(t, "runs"), nil, quiet())
	if err := r.Add(tool("list_runs", mcp.GroupRuns), tool("list_runs", mcp.GroupWorkflows)); err == nil ||
		!strings.Contains(err.Error(), "list_runs is registered twice") {
		t.Errorf("a name registered twice: %v", err)
	}
}

// DATA IS NOT CODE: a tool that comes from a published endpoint or a stream
// can be malformed or collide, and then it alone is left out, with a warning
// said once, while every other tool keeps working.
func TestRegistryDropsABadDynamicToolAndKeepsTheRest(t *testing.T) {
	var log bytes.Buffer
	var calls []string
	r := mcp.NewRegistry(registryConfig(t, "workflows", "endpoints"), echo(&calls), slog.New(slog.NewTextHandler(&log, nil)))
	if err := r.Add(tool("list_workflows", mcp.GroupWorkflows)); err != nil {
		t.Fatal(err)
	}
	published := []mcp.Tool{tool("endpoint_revenue", mcp.GroupEndpoints)}
	r.AddDynamic(func(context.Context) []mcp.Tool { return published })
	ctx := context.Background()
	p := mcp.Principal{Name: "agent", Scopes: []string{"workflows", "endpoints"}}
	if got := names(r.List(ctx, p)); got != "list_workflows,endpoint_revenue" {
		t.Errorf("list = %s; want the static tool and the published one", got)
	}

	// Published later: one that takes a static tool's name, one that repeats
	// another endpoint's, one with a name no client could send.
	published = append(published, tool("list_workflows", mcp.GroupEndpoints),
		tool("endpoint_revenue", mcp.GroupEndpoints), tool("Endpoint Costs", mcp.GroupEndpoints), tool("endpoint_costs", mcp.GroupEndpoints))
	for i := 0; i < 3; i++ {
		if got := names(r.List(ctx, p)); got != "list_workflows,endpoint_revenue,endpoint_costs" {
			t.Errorf("list = %s; want the three that are well formed and unique", got)
		}
	}
	if n := strings.Count(log.String(), "a tool was left out of the list"); n != 3 {
		t.Errorf("%d warnings; want one per tool left out, said once:\n%s", n, log.String())
	}
	if _, err := r.Call(ctx, p, "endpoint_costs", json.RawMessage(`{}`)); err != nil {
		t.Errorf("a dynamic tool: %v", err)
	}
	// The static tool is the one that answers to the name both wanted.
	if _, err := r.Call(ctx, mcp.Principal{Scopes: []string{"endpoints"}}, "list_workflows", json.RawMessage(`{}`)); !errors.Is(err, mcp.ErrUnknownTool) {
		t.Errorf("the endpoint that took a static name answered: %v", err)
	}
}

func TestRegistryStaticListsWhatWasAdded(t *testing.T) {
	r := mcp.NewRegistry(registryConfig(t), nil, quiet())
	_ = r.Add(tool("list_workflows", mcp.GroupWorkflows), tool("list_runs", mcp.GroupRuns))
	if got := r.Static(); len(got) != 2 || got[0].Name != "list_workflows" || got[1].Name != "list_runs" {
		t.Errorf("static = %+v", got)
	}
}

// EVERY CALL IS TOLD TO THE AUDIT, WITH THE NAMES OF ITS ARGUMENTS AND NOT
// THEIR VALUES. An argument is data, and a log is read by more people than
// the data is. The one exception is an argument the tool marks: there the
// value is the point (the SQL an agent ran).
func TestRegistryTellsTheAuditEveryCallWithoutArgumentValues(t *testing.T) {
	var seen []mcp.Call
	results := map[string]mcp.Result{
		"list_workflows": {Text: "{}"},
		"get_run":        {Text: `{"error":"not_found"}`, IsError: true, Status: 404},
		"list_runs":      {Text: `{"error":"unavailable"}`, IsError: true, Status: 500},
	}
	r := mcp.NewRegistry(registryConfig(t, "workflows", "runs", "sql"),
		func(_ context.Context, _ mcp.Principal, tl mcp.Tool, _ json.RawMessage) (mcp.Result, error) {
			if tl.Name == "broken" {
				return mcp.Result{}, errors.New("the mux lost the route")
			}
			if res, ok := results[tl.Name]; ok {
				return res, nil
			}
			return mcp.Result{Text: "{}"}, nil
		}, quiet())
	r.Observe = func(_ context.Context, c mcp.Call) { seen = append(seen, c) }
	query := mcp.Tool{Name: "sql_query", Group: mcp.GroupSQL, Description: "Run a query.",
		Input: &mcp.Schema{Type: "object", Required: []string{"q"}, Properties: map[string]*mcp.Schema{
			"q": {Type: "string"}, "target": {Type: "string"}}},
		Route: mcp.Route{Method: "POST", Path: "/api/sql/run", Body: []string{"q", "target"}},
		Audit: []string{"q"}}
	if err := r.Add(tool("list_workflows", mcp.GroupWorkflows), tool("get_run", mcp.GroupRuns), tool("list_runs", mcp.GroupRuns),
		tool("broken", mcp.GroupRuns), query); err != nil {
		t.Fatal(err)
	}
	p := mcp.Principal{TokenID: "tok_1", Name: "analyst", Scopes: []string{"workflows", "runs", "sql"}}
	ctx := context.Background()
	for _, c := range []struct{ tool, args string }{
		{"list_workflows", `{"limit":7}`},
		{"get_run", `{}`},
		{"list_runs", `{}`},
		{"broken", `{}`},
		{"list_workflows", `{"limit":"seven"}`},
		{"no_such_tool", `{"password":"hunter2"}`},
		{"sql_query", `{"q":"select secret from accounts","target":"bigquery://p.d.t"}`},
	} {
		_, _ = r.Call(ctx, p, c.tool, json.RawMessage(c.args))
	}
	type row struct{ tool, group, outcome, args string }
	want := []row{
		{"list_workflows", "workflows", "ok", "limit"},
		{"get_run", "runs", "refused", ""},
		{"list_runs", "runs", "error", ""},
		{"broken", "runs", "error", ""},
		{"list_workflows", "workflows", "refused", "limit"},
		{"no_such_tool", "", "refused", "password"},
		{"sql_query", "sql", "ok", "q,target"},
	}
	if len(seen) != len(want) {
		t.Fatalf("%d calls told; want %d", len(seen), len(want))
	}
	for i, c := range seen {
		got := row{c.Tool, string(c.Group), c.Outcome, strings.Join(c.Args, ",")}
		if got != want[i] || c.Principal.TokenID != "tok_1" {
			t.Errorf("call %d = %+v (token %s); want %+v", i, got, c.Principal.TokenID, want[i])
		}
	}
	if seen[3].Err == nil || seen[0].Err != nil {
		t.Errorf("errors = %v, %v; want the failed dispatch's and none for a call that worked", seen[3].Err, seen[0].Err)
	}
	// Only the marked argument's value, and of the marked tool.
	if len(seen[6].Audited) != 1 || seen[6].Audited["q"] != "select secret from accounts" {
		t.Errorf("audited = %v; want the SQL text alone", seen[6].Audited)
	}
	for i, c := range seen[:6] {
		if c.Audited != nil {
			t.Errorf("call %d kept values: %v", i, c.Audited)
		}
	}
}

// What the caller names is counted and cut before it is recorded: a tool name
// or an argument name is as long as an attacker likes.
func TestRegistryBoundsWhatTheAuditRecords(t *testing.T) {
	var seen mcp.Call
	r := mcp.NewRegistry(registryConfig(t, "workflows"), echo(new([]string)), quiet())
	r.Observe = func(_ context.Context, c mcp.Call) { seen = c }
	args := map[string]int{strings.Repeat("k", 500): 1}
	for i := 0; i < 100; i++ {
		args[fmt.Sprintf("arg_%03d", i)] = i
	}
	raw, _ := json.Marshal(args)
	_, _ = r.Call(context.Background(), mcp.Principal{}, strings.Repeat("ação", 100), raw)
	if len(seen.Tool) > 64 || !utf8.ValidString(seen.Tool) {
		t.Errorf("tool = %d bytes, valid %v; want at most 64 and whole characters", len(seen.Tool), utf8.ValidString(seen.Tool))
	}
	if len(seen.Args) != 32 {
		t.Errorf("%d argument names; want at most 32", len(seen.Args))
	}
	for _, a := range seen.Args {
		if len(a) > 64 {
			t.Errorf("an argument name of %d bytes", len(a))
		}
	}
}

func TestRegistryRefusesAnAuditOfAnArgumentThatIsNotText(t *testing.T) {
	bad := tool("list_runs", mcp.GroupRuns)
	bad.Audit = []string{"limit"}
	if err := mcp.NewRegistry(registryConfig(t, "runs"), nil, quiet()).Add(bad); err == nil {
		t.Error("an integer argument was marked for the audit")
	}
	bad.Audit = []string{"query"}
	if err := mcp.NewRegistry(registryConfig(t, "runs"), nil, quiet()).Add(bad); err == nil {
		t.Error("an argument that does not exist was marked for the audit")
	}
}
