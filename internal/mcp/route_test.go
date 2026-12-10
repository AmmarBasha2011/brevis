package mcp_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"brevis.sh/brevis/internal/mcp"
)

func routedTool() mcp.Tool {
	return mcp.Tool{
		Name: "trigger_workflow", Group: mcp.GroupTrigger, Description: "Start a run.",
		Input: &mcp.Schema{Type: "object", Required: []string{"workflow"}, Properties: map[string]*mcp.Schema{
			"workflow": {Type: "string"},
			"dry_run":  {Type: "boolean"},
			"tag":      {Type: "array", Items: &mcp.Schema{Type: "string"}},
			"page":     {Type: "integer"},
			"params":   {Type: "object", Open: true},
			"slot":     {Type: "string"},
		}},
		Route: mcp.Route{Method: "POST", Path: "/api/workflows/{workflow}/trigger",
			Query: []string{"dry_run", "tag", "page"}, Body: []string{"params", "slot"}},
	}
}

// EACH ARGUMENT GOES WHERE THE ROUTE SAYS: the path, the query or the body,
// and nowhere else.
func TestRouteBuildsTheRequestFromTheArguments(t *testing.T) {
	req, err := routedTool().Route.Request(context.Background(), json.RawMessage(
		`{"workflow":"daily sales","dry_run":true,"tag":["finance","a&b"],"page":2,"params":{"day":"2026-01-01","n":3},"slot":"2026-01-01T00:00:00Z"}`))
	if err != nil {
		t.Fatal(err)
	}
	if req.Method != "POST" || req.URL.EscapedPath() != "/api/workflows/daily%20sales/trigger" {
		t.Errorf("%s %s; want the workflow escaped into the path", req.Method, req.URL.EscapedPath())
	}
	if got := req.URL.RawQuery; got != "dry_run=true&page=2&tag=finance&tag=a%26b" {
		t.Errorf("query = %s; want each value once and the list repeated", got)
	}
	body, _ := io.ReadAll(req.Body)
	same(t, string(body), `{"params":{"day":"2026-01-01","n":3},"slot":"2026-01-01T00:00:00Z"}`)
	if req.Header.Get("Content-Type") != "application/json" {
		t.Errorf("Content-Type = %q", req.Header.Get("Content-Type"))
	}
}

// What the agent left out is left out: no empty query value, no null field.
func TestRouteLeavesOutWhatWasNotSent(t *testing.T) {
	req, err := routedTool().Route.Request(context.Background(), json.RawMessage(`{"workflow":"daily"}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(req.Body)
	if req.URL.RawQuery != "" || strings.TrimSpace(string(body)) != "{}" {
		t.Errorf("query %q, body %s; want neither", req.URL.RawQuery, body)
	}
	get := mcp.Route{Method: "GET", Path: "/api/workflows"}
	req, _ = get.Request(context.Background(), json.RawMessage(`{}`))
	if body, _ := io.ReadAll(req.Body); len(body) != 0 || req.Header.Get("Content-Type") != "" {
		t.Errorf("a GET went with a body: %q", body)
	}
}

// A PATH ARGUMENT NEVER CHANGES THE ROUTE. A slash is a character of the
// value, and a dot segment is refused: nothing an agent sends walks from the
// tool's route to another one.
func TestRouteAPathArgumentCannotLeaveItsSegment(t *testing.T) {
	rt := routedTool().Route
	req, err := rt.Request(context.Background(), json.RawMessage(`{"workflow":"../tokens"}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := req.URL.EscapedPath(); got != "/api/workflows/..%2Ftokens/trigger" {
		t.Errorf("path = %s; want the slash escaped", got)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/workflows/{workflow}/trigger", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("POST /api/tokens/trigger", func(http.ResponseWriter, *http.Request) {})
	if _, pattern := mux.Handler(req); pattern != rt.Pattern() {
		t.Errorf("the mux matched %q; want the tool's own route", pattern)
	}
	for _, v := range []string{"", ".", ".."} {
		_, err := rt.Request(context.Background(), json.RawMessage(`{"workflow":"`+v+`"}`))
		var bad *mcp.ArgsError
		if !errors.As(err, &bad) || bad.Msg != "workflow is not a valid path value" {
			t.Errorf("workflow %q: err = %v; want it refused", v, err)
		}
	}
}

// A {name...} placeholder takes several segments, each escaped on its own.
func TestRouteARestPlaceholderKeepsItsSlashes(t *testing.T) {
	rt := mcp.Route{Method: "GET", Path: "/api/ingest/streams/{gateway}/{path...}"}
	req, err := rt.Request(context.Background(), json.RawMessage(`{"gateway":"gw","path":"v1/orders created"}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := req.URL.EscapedPath(); got != "/api/ingest/streams/gw/v1/orders%20created" {
		t.Errorf("path = %s", got)
	}
	// A path is written with its leading slash, which is the route's own.
	req, err = rt.Request(context.Background(), json.RawMessage(`{"gateway":"gw","path":"/v1/orders"}`))
	if err != nil || req.URL.EscapedPath() != "/api/ingest/streams/gw/v1/orders" {
		t.Errorf("a path with its slash: %v, %v", req, err)
	}
	for _, v := range []string{"v1/../x", "v1//x", "//v1", "v1/"} {
		if _, err := rt.Request(context.Background(), json.RawMessage(`{"gateway":"gw","path":"`+v+`"}`)); err == nil {
			t.Errorf("path %q was taken", v)
		}
	}
}

// A ROUTE THAT DOES NOT MATCH ITS SCHEMA IS REFUSED WHEN THE TOOL IS
// REGISTERED: an argument bound nowhere would be accepted and dropped, which
// an agent reads as applied.
func TestRegistryRefusesARouteThatDoesNotMatchItsSchema(t *testing.T) {
	for name, mutate := range map[string]func(*mcp.Tool){
		"an argument bound nowhere":       func(t *mcp.Tool) { t.Route.Body = []string{"params"} },
		"an argument bound twice":         func(t *mcp.Tool) { t.Route.Query = append(t.Route.Query, "slot") },
		"a placeholder with no argument":  func(t *mcp.Tool) { t.Route.Path = "/api/workflows/{slug}/trigger" },
		"a query name with no argument":   func(t *mcp.Tool) { t.Route.Query = append(t.Route.Query, "limit") },
		"a body name with no argument":    func(t *mcp.Tool) { t.Route.Body = append(t.Route.Body, "from_run") },
		"a path argument not required":    func(t *mcp.Tool) { t.Input.Required = nil },
		"a path argument that is a bool":  func(t *mcp.Tool) { t.Input.Properties["workflow"] = &mcp.Schema{Type: "boolean"} },
		"an object in the query":          func(t *mcp.Tool) { t.Route.Query, t.Route.Body = append(t.Route.Query, "params"), []string{"slot"} },
		"another method":                  func(t *mcp.Tool) { t.Route.Method = "DELETE" },
		"a GET with a body":               func(t *mcp.Tool) { t.Route.Method = "GET" },
		"a path that does not start at /": func(t *mcp.Tool) { t.Route.Path = "api/workflows/{workflow}/trigger" },
	} {
		bad := routedTool()
		mutate(&bad)
		r := mcp.NewRegistry(registryConfig(t, "trigger"), nil, quiet())
		if err := r.Add(bad); err == nil {
			t.Errorf("%s: registered", name)
		}
	}
	r := mcp.NewRegistry(registryConfig(t, "trigger"), nil, quiet())
	if err := r.Add(routedTool()); err != nil {
		t.Errorf("the well-formed tool: %v", err)
	}
}

func TestRouteProbeReachesItsOwnPattern(t *testing.T) {
	rt := mcp.Route{Method: "GET", Path: "/api/ingest/streams/{gateway}/{path...}"}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/ingest/streams/{gateway}/{path...}", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("GET /", func(http.ResponseWriter, *http.Request) {})
	if _, pattern := mux.Handler(rt.Probe()); pattern != rt.Pattern() {
		t.Errorf("the probe matched %q; want %q", pattern, rt.Pattern())
	}
	gone := mcp.Route{Method: "GET", Path: "/api/removed/{id}"}
	if _, pattern := mux.Handler(gone.Probe()); pattern == gone.Pattern() {
		t.Error("a route that is not registered matched")
	}
}

// An argument can travel under the route's own name for it, and one the tool
// keeps for itself never reaches the route.
func TestRouteRenamesAnArgumentAndKeepsALocalOne(t *testing.T) {
	in := &mcp.Schema{Type: "object", Properties: map[string]*mcp.Schema{
		"target": {Type: "string"}, "tail_lines": {Type: "integer"},
	}}
	tool := mcp.Tool{Name: "t", Group: mcp.GroupCatalog, Description: "d", Input: in,
		Route: mcp.Route{Method: "GET", Path: "/api/catalog/target", Query: []string{"target"},
			Rename: map[string]string{"target": "u"}, Local: []string{"tail_lines"}}}
	r := mcp.NewRegistry(registryConfig(t, "catalog"), nil, quiet())
	if err := r.Add(tool); err != nil {
		t.Fatal(err)
	}
	req, err := tool.Route.Request(context.Background(), json.RawMessage(`{"target":"postgres://w/s/t","tail_lines":5}`))
	if err != nil {
		t.Fatal(err)
	}
	if q := req.URL.Query(); q.Get("u") != "postgres://w/s/t" || len(q) != 1 {
		t.Errorf("query = %v; want u alone", q)
	}
	bad := tool
	bad.Name, bad.Route.Rename = "t2", map[string]string{"nope": "x"}
	if err := r.Add(bad); err == nil {
		t.Error("a rename of no argument was registered")
	}
}

// A TOOL MADE FROM DATA holds part of its own path: the placeholder is the
// tool's, never the agent's, so no argument can aim it at another endpoint.
// And a route that takes its arguments as text under one key gets them so.
func TestRouteHoldsAFixedPlaceholderAndNestsTheBody(t *testing.T) {
	rt := mcp.Route{Method: "POST", Path: "/api/endpoints/{api}/{name}/call",
		Fixed: map[string]string{"api": "metrics-api", "name": "clicks"},
		Body:  []string{"days", "all", "campaign"}, BodyUnder: "params"}
	req, err := rt.Request(context.Background(), json.RawMessage(`{"days":30,"all":true,"campaign":"spring sale"}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(req.Body)
	if req.URL.Path != "/api/endpoints/metrics-api/clicks/call" ||
		string(body) != `{"params":{"all":"true","campaign":"spring sale","days":"30"}}` {
		t.Errorf("%s %s", req.URL.Path, body)
	}
	if req, _ := rt.Request(context.Background(), json.RawMessage(`{}`)); req != nil {
		if body, _ := io.ReadAll(req.Body); string(body) != `{"params":{}}` {
			t.Errorf("no arguments: %s", body)
		}
	}
}

// AN ARGUMENT MAY HAVE THE NAME OF A FIXED PLACEHOLDER: the path is the tool's
// and the argument is the caller's, so an endpoint whose parameter is called
// `name` is a tool like any other. The argument goes where it is bound (the
// body), and no value of it moves the path. One bound nowhere is still
// refused, as any argument is.
func TestRouteAnArgumentMayShareAFixedPlaceholdersName(t *testing.T) {
	text := &mcp.Schema{Type: "string"}
	tool := mcp.Tool{
		Name: "endpoint_crm_find_customer", Group: mcp.GroupEndpoints, Description: "Find a customer.",
		Input: &mcp.Schema{Type: "object", Properties: map[string]*mcp.Schema{"name": text, "api": text}},
		Route: mcp.Route{Method: "POST", Path: "/api/endpoints/{api}/{name}/call",
			Fixed: map[string]string{"api": "crm", "name": "find_customer"},
			Body:  []string{"name", "api"}, BodyUnder: "params"},
	}
	r := mcp.NewRegistry(registryConfig(t, "endpoints"), nil, quiet())
	if err := r.Add(tool); err != nil {
		t.Fatalf("a parameter called name or api was refused: %v", err)
	}
	req, err := tool.Route.Request(context.Background(), json.RawMessage(`{"name":"../other","api":"another-api"}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(req.Body)
	if req.URL.Path != "/api/endpoints/crm/find_customer/call" ||
		string(body) != `{"params":{"api":"another-api","name":"../other"}}` {
		t.Errorf("%s %s; the path is the tool's and the arguments are the body's", req.URL.Path, body)
	}

	tool.Name, tool.Route.Body = "endpoint_crm_unbound", []string{"api"}
	if err := r.Add(tool); err == nil {
		t.Error("an argument that only shares a fixed placeholder's name, bound nowhere, was registered")
	}
}

// TWO TOOLS OF ONE ROUTE differ by a field the tool holds: the caller has no
// argument for it, so "pause" cannot be made to resume.
func TestRouteSetsTheBodyFieldsTheToolHolds(t *testing.T) {
	tool := mcp.Tool{
		Name: "pause_workflow", Group: mcp.GroupSchedule, Description: "Pause a schedule.",
		Input: &mcp.Schema{Type: "object", Required: []string{"slug"}, Properties: map[string]*mcp.Schema{"slug": {Type: "string"}}},
		Route: mcp.Route{Method: "POST", Path: "/api/workflows/{slug}/toggle", Set: map[string]any{"active": false}},
	}
	r := mcp.NewRegistry(registryConfig(t, "schedule"), nil, quiet())
	if err := r.Add(tool); err != nil {
		t.Fatal(err)
	}
	req, err := tool.Route.Request(context.Background(), json.RawMessage(`{"slug":"daily"}`))
	if err != nil {
		t.Fatal(err)
	}
	if body, _ := io.ReadAll(req.Body); req.URL.Path != "/api/workflows/daily/toggle" || string(body) != `{"active":false}` {
		t.Errorf("%s %s", req.URL.Path, body)
	}
	tool.Name, tool.Input.Properties["active"] = "pause_again", &mcp.Schema{Type: "boolean"}
	tool.Route.Body = []string{"active"}
	if err := r.Add(tool); err == nil {
		t.Error("a field the tool sets was also registered as an argument")
	}
}
