package mcp_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"brevis.sh/brevis/internal/mcp"
)

// protocolTools is a registry of two tools: one that answers, one that the
// route behind it refused.
type protocolTools struct {
	listedFor string
	called    []string
}

func (f *protocolTools) List(_ context.Context, p mcp.Principal) []mcp.Listed {
	f.listedFor = p.Name
	return []mcp.Listed{{
		Name:        "list_workflows",
		Description: "Every workflow and its schedule.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"project":{"type":"string"}}}`),
		Annotations: mcp.Annotations{ReadOnly: true, Idempotent: true},
	}}
}

func (f *protocolTools) Call(_ context.Context, p mcp.Principal, name string, args json.RawMessage) (mcp.Result, error) {
	f.called = append(f.called, p.Name+" "+name+" "+string(args))
	switch name {
	case "list_workflows":
		return mcp.Result{Text: `{"workflows":[]}`}, nil
	case "get_run":
		return mcp.Result{Text: `{"error":{"code":"not_found"}}`, IsError: true}, nil
	case "typed":
		return mcp.Result{}, mcp.InvalidArgs("limit must be an integer")
	case "broken":
		return mcp.Result{}, errors.New("the database is down")
	}
	return mcp.Result{}, mcp.ErrUnknownTool
}

func protocolServer(tools mcp.Tools) *mcp.Server {
	return &mcp.Server{Name: "brevis", Version: "0.49.0", Instructions: "Prefer a declared endpoint over ad-hoc SQL.", Tools: tools}
}

// post sends body as the token "analyst" and answers the status and the body.
func post(t *testing.T, s *mcp.Server, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(mcp.WithPrincipal(req.Context(), mcp.Principal{TokenID: "tok_1", Name: "analyst", Scopes: []string{"workflows"}}))
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec.Code, strings.TrimSpace(rec.Body.String())
}

// same compares two JSON documents by value, so key order is not the test.
func same(t *testing.T, got, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal([]byte(got), &g); err != nil {
		t.Fatalf("the answer is not JSON: %v\n%s", err, got)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("the expectation is not JSON: %v\n%s", err, want)
	}
	gb, _ := json.Marshal(g)
	wb, _ := json.Marshal(w)
	if string(gb) != string(wb) {
		t.Errorf("answer:\n%s\nwant:\n%s", gb, wb)
	}
}

// INITIALIZE SAYS WHO THE SERVER IS AND WHAT IT DOES: tools and nothing else,
// under the name the operator gave it, with the operator's instructions.
func TestProtocolInitializeDescribesTheServer(t *testing.T) {
	code, body := post(t, protocolServer(&protocolTools{}),
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"inspector","version":"1"}}}`)
	if code != http.StatusOK {
		t.Fatalf("status = %d; want 200", code)
	}
	same(t, body, `{"jsonrpc":"2.0","id":1,"result":{
		"protocolVersion":"2025-06-18",
		"capabilities":{"tools":{"listChanged":false}},
		"serverInfo":{"name":"brevis","version":"0.49.0"},
		"instructions":"Prefer a declared endpoint over ad-hoc SQL."}}`)
}

// The client's version is answered back when the server speaks it, and the
// newest the server speaks when it does not: the client then decides.
func TestProtocolInitializeNegotiatesTheVersion(t *testing.T) {
	for asked, want := range map[string]string{
		"2025-06-18": "2025-06-18",
		"2025-03-26": "2025-03-26",
		"2024-11-05": "2024-11-05",
		"2099-01-01": "2025-06-18",
		"":           "2025-06-18",
	} {
		s := protocolServer(&protocolTools{})
		s.Instructions = ""
		_, body := post(t, s, `{"jsonrpc":"2.0","id":"a","method":"initialize","params":{"protocolVersion":"`+asked+`"}}`)
		same(t, body, `{"jsonrpc":"2.0","id":"a","result":{"protocolVersion":"`+want+`",
			"capabilities":{"tools":{"listChanged":false}},"serverInfo":{"name":"brevis","version":"0.49.0"}}}`)
	}
}

// A notification is taken and answered with no body: nothing waits for one.
func TestProtocolANotificationIsAccepted(t *testing.T) {
	for _, body := range []string{
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":3}}`,
		`{"jsonrpc":"2.0","method":"something/else"}`,
		// A client's answer to a request this server never makes.
		`{"jsonrpc":"2.0","id":9,"result":{}}`,
	} {
		code, out := post(t, protocolServer(&protocolTools{}), body)
		if code != http.StatusAccepted || out != "" {
			t.Errorf("%s: %d %q; want 202 and no body", body, code, out)
		}
	}
}

func TestProtocolPingAnswersEmpty(t *testing.T) {
	code, body := post(t, protocolServer(&protocolTools{}), `{"jsonrpc":"2.0","id":7,"method":"ping"}`)
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	same(t, body, `{"jsonrpc":"2.0","id":7,"result":{}}`)
}

// TOOLS/LIST IS WHAT THIS TOKEN CAN CALL: the registry is asked as the
// principal of the request, and every hint is said, never left to a default.
func TestProtocolToolsListAsksAsThePrincipal(t *testing.T) {
	tools := &protocolTools{}
	_, body := post(t, protocolServer(tools), `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	same(t, body, `{"jsonrpc":"2.0","id":2,"result":{"tools":[{
		"name":"list_workflows",
		"description":"Every workflow and its schedule.",
		"inputSchema":{"type":"object","properties":{"project":{"type":"string"}}},
		"annotations":{"readOnlyHint":true,"destructiveHint":false,"idempotentHint":true,"openWorldHint":false}}]}}`)
	if tools.listedFor != "analyst" {
		t.Errorf("listed for %q; want the token of the request", tools.listedFor)
	}
}

// No tool is an empty list, never null: a client iterates it.
func TestProtocolToolsListWithNoToolIsAnEmptyArray(t *testing.T) {
	_, body := post(t, protocolServer(noTools{}), `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	same(t, body, `{"jsonrpc":"2.0","id":2,"result":{"tools":[]}}`)
}

type noTools struct{}

func (noTools) List(context.Context, mcp.Principal) []mcp.Listed { return nil }
func (noTools) Call(context.Context, mcp.Principal, string, json.RawMessage) (mcp.Result, error) {
	return mcp.Result{}, mcp.ErrUnknownTool
}

// TOOLS/CALL HANDS BACK WHAT THE TOOL SAID. A route that refused is still an
// answer: its body, marked isError, so the agent reads the code and adjusts.
func TestProtocolToolsCallAnswersTheToolsText(t *testing.T) {
	tools := &protocolTools{}
	s := protocolServer(tools)
	_, body := post(t, s, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_workflows","arguments":{"project":"billing"}}}`)
	same(t, body, `{"jsonrpc":"2.0","id":3,"result":{"content":[{"type":"text","text":"{\"workflows\":[]}"}],"isError":false}}`)

	_, body = post(t, s, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"get_run"}}`)
	same(t, body, `{"jsonrpc":"2.0","id":4,"result":{"content":[{"type":"text","text":"{\"error\":{\"code\":\"not_found\"}}"}],"isError":true}}`)

	want := []string{`analyst list_workflows {"project":"billing"}`, `analyst get_run {}`}
	if strings.Join(tools.called, "|") != strings.Join(want, "|") {
		t.Errorf("called = %q; want %q (no arguments is an empty object)", tools.called, want)
	}
}

// What the protocol refuses, each with its JSON-RPC code. A tool out of the
// token's reach and one that does not exist are the same answer.
func TestProtocolRefusalsCarryTheirCode(t *testing.T) {
	for name, c := range map[string]struct {
		body   string
		status int
		want   string
	}{
		"invalid JSON": {`{"jsonrpc":"2.0","id":1,`, http.StatusBadRequest,
			`{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"Parse error"}}`},
		"a batch": {`[{"jsonrpc":"2.0","id":1,"method":"ping"}]`, http.StatusBadRequest,
			`{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"Invalid Request: batches are not supported"}}`},
		"another jsonrpc": {`{"jsonrpc":"1.0","id":1,"method":"ping"}`, http.StatusBadRequest,
			`{"jsonrpc":"2.0","id":1,"error":{"code":-32600,"message":"Invalid Request: jsonrpc must be \"2.0\""}}`},
		"no method and no result": {`{"jsonrpc":"2.0","id":1}`, http.StatusBadRequest,
			`{"jsonrpc":"2.0","id":1,"error":{"code":-32600,"message":"Invalid Request: no method"}}`},
		"an id that is an object": {`{"jsonrpc":"2.0","id":{"a":1},"method":"ping"}`, http.StatusBadRequest,
			`{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"Invalid Request: id must be a string or a number"}}`},
		"an unknown method": {`{"jsonrpc":"2.0","id":5,"method":"resources/list"}`, http.StatusOK,
			`{"jsonrpc":"2.0","id":5,"error":{"code":-32601,"message":"Method not found: resources/list"}}`},
		"an unknown tool": {`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"drop_everything"}}`, http.StatusOK,
			`{"jsonrpc":"2.0","id":6,"error":{"code":-32602,"message":"Unknown tool: drop_everything"}}`},
		"no tool name": {`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{}}`, http.StatusOK,
			`{"jsonrpc":"2.0","id":6,"error":{"code":-32602,"message":"Invalid params: name is required"}}`},
		"arguments that are not an object": {`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"list_workflows","arguments":[1]}}`, http.StatusOK,
			`{"jsonrpc":"2.0","id":6,"error":{"code":-32602,"message":"Invalid params: arguments must be an object"}}`},
		"an argument off the schema": {`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"typed","arguments":{"limit":"x"}}}`, http.StatusOK,
			`{"jsonrpc":"2.0","id":6,"error":{"code":-32602,"message":"Invalid params: limit must be an integer"}}`},
		// What broke stays in the engine's log; the agent is told that it broke.
		"a tool that broke": {`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"broken"}}`, http.StatusOK,
			`{"jsonrpc":"2.0","id":6,"error":{"code":-32603,"message":"Internal error"}}`},
	} {
		code, body := post(t, protocolServer(&protocolTools{}), c.body)
		if code != c.status {
			t.Errorf("%s: status = %d; want %d", name, code, c.status)
		}
		t.Run(name, func(t *testing.T) { same(t, body, c.want) })
	}
}

// THERE IS NO STREAM TO OPEN: one POST, one answer.
func TestProtocolOnlyPostIsServed(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodDelete, http.MethodPut} {
		req := httptest.NewRequest(method, "/mcp", nil)
		req = req.WithContext(mcp.WithPrincipal(req.Context(), mcp.Principal{Name: "analyst"}))
		rec := httptest.NewRecorder()
		protocolServer(&protocolTools{}).ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodPost {
			t.Errorf("%s: %d, Allow %q; want 405 and Allow: POST", method, rec.Code, rec.Header().Get("Allow"))
		}
	}
}

func TestProtocolABodyOverTheLimitIsRefused(t *testing.T) {
	big := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_workflows","arguments":{"project":"` +
		strings.Repeat("a", 1<<20) + `"}}}`
	tools := &protocolTools{}
	code, body := post(t, protocolServer(tools), big)
	if code != http.StatusRequestEntityTooLarge {
		t.Errorf("status = %d; want 413", code)
	}
	same(t, body, `{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"Invalid Request: the body is over 1 MiB"}}`)
	if len(tools.called) != 0 {
		t.Errorf("the tool was called with %d bytes", len(big))
	}
}

// The handler never serves a request nobody authenticated: the route puts the
// principal in the context, and without one the answer is 401.
func TestProtocolWithoutAPrincipalIsUnauthorized(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	rec := httptest.NewRecorder()
	protocolServer(&protocolTools{}).ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") != "Bearer" {
		t.Errorf("%d, WWW-Authenticate %q; want 401 and Bearer", rec.Code, rec.Header().Get("WWW-Authenticate"))
	}
}

func TestProtocolAnswersAreJSON(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req = req.WithContext(mcp.WithPrincipal(req.Context(), mcp.Principal{Name: "analyst"}))
	rec := httptest.NewRecorder()
	protocolServer(&protocolTools{}).ServeHTTP(rec, req)
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q; want application/json", ct)
	}
}
