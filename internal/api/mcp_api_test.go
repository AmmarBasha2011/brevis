package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"brevis.sh/brevis/internal/api"
	"brevis.sh/brevis/internal/auth"
	"brevis.sh/brevis/internal/branding"
	"brevis.sh/brevis/internal/infrastructure/postgres"
	"brevis.sh/brevis/internal/mcp"
)

const mcpSecret = "brv_0000000000000000000000000000000000000000"

// mcpTokens is one live mcp token, or a table that cannot be read.
type mcpTokens struct {
	scopes []string
	down   bool
}

func (f mcpTokens) Authenticate(_ context.Context, bearer string) (mcp.Principal, error) {
	if f.down {
		return mcp.Principal{}, mcp.ErrTokensUnread
	}
	if bearer != mcpSecret {
		return mcp.Principal{}, mcp.ErrNoToken
	}
	return mcp.Principal{TokenID: "tok_1", Name: "analyst", Scopes: f.scopes}, nil
}

func mcpConfig(t *testing.T, file string) *mcp.Config {
	t.Helper()
	c, err := mcp.ParseConfig([]byte(file))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// mcpEngine is the engine as it listens: the cross-site check, the Gate with a
// console credential, and the routes. cfg nil is an engine with no mcp.yml.
func mcpEngine(t *testing.T, cfg *mcp.Config, tokens api.MCPAuth) *api.Server {
	t.Helper()
	return mcpEngineOf(t, listUI(), cfg, tokens)
}

func mcpEngineOf(t *testing.T, ui *api.UI, cfg *mcp.Config, tokens api.MCPAuth) *api.Server {
	t.Helper()
	hash, err := auth.GenerateHash("long-test-password")
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return api.NewServerWithAuth(log, nil, ui.WithVersion("0.49.0", nil).WithMCP(cfg, tokens),
		auth.Credential{User: "ana", Hash: hash, Secret: []byte("a-test-secret-with-more-than-32-bytes")}, true)
}

type mcpCall struct {
	method, bearer, body string
	header               map[string]string
}

func mcpDo(s *api.Server, c mcpCall) *httptest.ResponseRecorder {
	if c.method == "" {
		c.method = http.MethodPost
	}
	req := httptest.NewRequest(c.method, "/mcp", strings.NewReader(c.body))
	req.Header.Set("Content-Type", "application/json")
	if c.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearer)
	}
	for k, v := range c.header {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

const mcpPing = `{"jsonrpc":"2.0","id":1,"method":"ping"}`

// AN AGENT WITH A TOKEN CONNECTS, with no console session: the route is past
// the Gate, its bearer is the whole check, and the server it meets carries the
// operator's name for it and the engine's version.
func TestMCPATokenConnectsWithNoSession(t *testing.T) {
	s := mcpEngine(t, mcpConfig(t, "name: acme-data\ninstructions: Ask before writing.\n"), mcpTokens{scopes: []string{"workflows"}})
	rec := mcpDo(s, mcpCall{bearer: mcpSecret,
		body: `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	var out struct {
		Result struct {
			ServerInfo   struct{ Name, Version string }
			Instructions string
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Result.ServerInfo.Name != "acme-data" || out.Result.ServerInfo.Version != "0.49.0" || out.Result.Instructions != "Ask before writing." {
		t.Errorf("initialize = %s; want the file's name and instructions and the engine's version", rec.Body)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q; want no-store", cc)
	}

	rec = mcpDo(s, mcpCall{bearer: mcpSecret, body: `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`})
	if got := strings.TrimSpace(rec.Body.String()); got != `{"jsonrpc":"2.0","id":2,"result":{"tools":[]}}` {
		t.Errorf("tools/list = %s; want no tool: the file turns no group on", got)
	}
}

// WITHOUT A LIVE TOKEN THERE IS NOTHING TO TALK TO: 401 and the scheme, and
// not a word of the protocol.
func TestMCPWithoutALiveTokenIs401(t *testing.T) {
	s := mcpEngine(t, mcpConfig(t, "name: brevis\n"), mcpTokens{})
	for name, c := range map[string]mcpCall{
		"no Authorization":   {body: mcpPing},
		"a wrong token":      {body: mcpPing, bearer: "brv_wrong"},
		"another scheme":     {body: mcpPing, header: map[string]string{"Authorization": "Basic " + mcpSecret}},
		"an empty bearer":    {body: mcpPing, header: map[string]string{"Authorization": "Bearer "}},
		"a GET with nothing": {method: http.MethodGet},
	} {
		rec := mcpDo(s, c)
		if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") != "Bearer" {
			t.Errorf("%s: %d, WWW-Authenticate %q; want 401 and Bearer", name, rec.Code, rec.Header().Get("WWW-Authenticate"))
		}
		if strings.Contains(rec.Body.String(), "jsonrpc") {
			t.Errorf("%s: the protocol answered a stranger: %s", name, rec.Body)
		}
	}
}

// A console session is not a token: the operator's cookie opens the console,
// never /mcp.
func TestMCPAConsoleSessionIsNotAToken(t *testing.T) {
	s := mcpEngine(t, mcpConfig(t, "name: brevis\n"), mcpTokens{})
	login := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"user":"ana","password":"long-test-password"}`))
	req.Header.Set("Content-Type", "application/json")
	s.ServeHTTP(login, req)
	cookies := login.Result().Cookies()
	if login.Code != http.StatusOK || len(cookies) == 0 {
		t.Fatalf("login = %d with %d cookies", login.Code, len(cookies))
	}
	req = httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(mcpPing))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(cookies[0])
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d with a session and no token; want 401", rec.Code)
	}
}

// With a token there is still only POST: the route opens no stream.
func TestMCPOnlyPostIsServed(t *testing.T) {
	s := mcpEngine(t, mcpConfig(t, "name: brevis\n"), mcpTokens{})
	rec := mcpDo(s, mcpCall{method: http.MethodGet, bearer: mcpSecret})
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodPost {
		t.Errorf("GET = %d, Allow %q; want 405 and POST", rec.Code, rec.Header().Get("Allow"))
	}
	if strings.Contains(rec.Body.String(), `id="root"`) {
		t.Error("GET /mcp served the console's shell")
	}
}

// NO FILE, NO ROUTE: an engine nobody configured for agents answers /mcp as
// it answers any path that does not exist, token or not.
func TestMCPWithoutAFileIsNotFound(t *testing.T) {
	s := mcpEngine(t, nil, mcpTokens{})
	for _, c := range []mcpCall{{body: mcpPing, bearer: mcpSecret}, {body: mcpPing}, {method: http.MethodGet}} {
		rec := mcpDo(s, c)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s with bearer %q = %d; want 404", c.method, c.bearer, rec.Code)
		}
		if strings.Contains(rec.Body.String(), `id="root"`) {
			t.Error("/mcp served the console's shell")
		}
	}
}

// A BROWSER ON ANOTHER ORIGIN IS REFUSED even with a good token: a page must
// not drive an agent's token. A client that is not a browser sends no Origin.
func TestMCPAForeignOriginIsRefused(t *testing.T) {
	s := mcpEngine(t, mcpConfig(t, "name: brevis\n"), mcpTokens{})
	for name, h := range map[string]map[string]string{
		"another origin":      {"Origin": "https://evil.example"},
		"a null origin":       {"Origin": "null"},
		"a cross-site fetch":  {"Sec-Fetch-Site": "cross-site"},
		"a sibling subdomain": {"Sec-Fetch-Site": "same-site"},
	} {
		rec := mcpDo(s, mcpCall{bearer: mcpSecret, body: mcpPing, header: h})
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s: %d; want 403", name, rec.Code)
		}
	}
	rec := mcpDo(s, mcpCall{bearer: mcpSecret, body: mcpPing, header: map[string]string{"Origin": "http://example.com"}})
	if rec.Code != http.StatusOK {
		t.Errorf("the engine's own origin: %d; want 200", rec.Code)
	}
}

// The token table unread is not "your token is wrong": 503, so a client
// retries instead of asking its user for another token.
func TestMCPATokenListThatCannotBeReadIs503(t *testing.T) {
	s := mcpEngine(t, mcpConfig(t, "name: brevis\n"), mcpTokens{down: true})
	rec := mcpDo(s, mcpCall{bearer: mcpSecret, body: mcpPing})
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("WWW-Authenticate") != "" {
		t.Errorf("%d, WWW-Authenticate %q; want 503 and no challenge", rec.Code, rec.Header().Get("WWW-Authenticate"))
	}
}

// rpc posts one JSON-RPC request as the test token and decodes the answer.
func rpc(t *testing.T, s *api.Server, body string) map[string]any {
	t.Helper()
	rec := mcpDo(s, mcpCall{bearer: mcpSecret, body: body})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("%v: %s", err, rec.Body)
	}
	return out
}

// toolText is the text of a tools/call answer, and whether it is an error.
func toolText(t *testing.T, answer map[string]any) (string, bool) {
	t.Helper()
	result, ok := answer["result"].(map[string]any)
	if !ok {
		t.Fatalf("no result: %v", answer)
	}
	content := result["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("content = %v; want one text", content)
	}
	isError, _ := result["isError"].(bool)
	return content[0].(map[string]any)["text"].(string), isError
}

// THE FIRST TOOL, END TO END: a token with the workflows scope lists
// list_workflows, calls it with a filter, and reads the JSON the console's
// Workflows screen reads.
func TestMCPListWorkflowsAnswersWhatTheConsoleReads(t *testing.T) {
	s := mcpEngine(t, mcpConfig(t, "name: brevis\ntools:\n  workflows: true\n"), mcpTokens{scopes: []string{"workflows"}})

	list := rpc(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	tools := list["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 3 {
		t.Fatalf("%d tools; want the three of the workflows group, list_workflows first", len(tools))
	}
	tool := tools[0].(map[string]any)
	hints := tool["annotations"].(map[string]any)
	if tool["name"] != "list_workflows" || hints["readOnlyHint"] != true || hints["destructiveHint"] != false {
		t.Errorf("tool = %v; want list_workflows, read-only", tool)
	}
	props := tool["inputSchema"].(map[string]any)["properties"].(map[string]any)
	for _, arg := range []string{"q", "state", "tag", "project", "page"} {
		if _, ok := props[arg]; !ok {
			t.Errorf("the schema lacks %s", arg)
		}
	}

	text, isError := toolText(t, rpc(t, s,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_workflows","arguments":{"tag":["finance"],"state":"failing"}}}`))
	if isError {
		t.Fatalf("the call was refused: %s", text)
	}
	var body struct {
		Rows     []struct{ Slug string }
		Total    int
		Filtered int
	}
	if err := json.Unmarshal([]byte(text), &body); err != nil {
		t.Fatalf("the text is not the route's JSON: %v\n%s", err, text)
	}
	if len(body.Rows) != 1 || body.Rows[0].Slug != "daily_refunds" || body.Total != 3 || body.Filtered != 1 {
		t.Errorf("rows = %+v, total %d, filtered %d; want the one failing finance workflow of three", body.Rows, body.Total, body.Filtered)
	}
}

// A token without the scope, and a file with the group off, see no tool and
// cannot call it: the answer is the one for a tool that does not exist.
func TestMCPAToolOutOfReachIsNotListedAndNotCallable(t *testing.T) {
	for name, c := range map[string]struct {
		file   string
		scopes []string
	}{
		"the token lacks the scope": {"name: brevis\ntools:\n  workflows: true\n", []string{"runs"}},
		"the file keeps it off":     {"name: brevis\ntools:\n  trigger: true\n", []string{"workflows", "trigger"}},
	} {
		s := mcpEngine(t, mcpConfig(t, c.file), mcpTokens{scopes: c.scopes})
		list := rpc(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
		if tools := list["result"].(map[string]any)["tools"].([]any); len(tools) != 0 {
			t.Errorf("%s: listed %v", name, tools)
		}
		call := rpc(t, s, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_workflows"}}`)
		unknown := rpc(t, s, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"no_such_tool"}}`)
		got, _ := call["error"].(map[string]any)
		want, _ := unknown["error"].(map[string]any)
		if got == nil || got["code"] != float64(-32602) || got["code"] != want["code"] ||
			strings.Replace(got["message"].(string), "list_workflows", "X", 1) != strings.Replace(want["message"].(string), "no_such_tool", "X", 1) {
			t.Errorf("%s: %v; want the answer of an unknown tool, %v", name, got, want)
		}
	}
}

// An argument off the schema is refused before the route is asked.
func TestMCPAnArgumentOffTheSchemaIsInvalidParams(t *testing.T) {
	s := mcpEngine(t, mcpConfig(t, "name: brevis\ntools:\n  workflows: true\n"), mcpTokens{scopes: []string{"workflows"}})
	out := rpc(t, s, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_workflows","arguments":{"state":"broken"}}}`)
	e, _ := out["error"].(map[string]any)
	if e == nil || e["code"] != float64(-32602) || e["message"] != "Invalid params: state must be one of failing, running, paused, manual" {
		t.Errorf("answer = %v", out)
	}
}

// A ROUTE THAT REFUSES IS STILL AN ANSWER: its body and its code, marked
// isError, so the agent reads what the console would have shown.
func TestMCPARouteThatFailsComesBackAsAnErrorResult(t *testing.T) {
	ui := api.NewUI(failingReads{}, nil, nil, nil, nil, catalogFake{}, branding.Default(), slog.New(slog.DiscardHandler))
	s := mcpEngineOf(t, ui, mcpConfig(t, "name: brevis\ntools:\n  workflows: true\n"), mcpTokens{scopes: []string{"workflows"}})
	text, isError := toolText(t, rpc(t, s, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_workflows"}}`))
	if !isError || text != `{"error":"unavailable"}` {
		t.Errorf("text %q, isError %v; want the route's own error body", text, isError)
	}
}

// THE DISPATCH, OVER ROUTES OF ITS OWN: each argument arrives where the tool's
// route says, the route sees the token as its operator and a JSON request,
// and what it answers comes back whole.
func TestMCPDispatchSendsEachArgumentToItsPlace(t *testing.T) {
	type seen struct {
		ID, Query, Body, Operator, ContentType string
		Anonymous                              bool
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /test/{id}/echo", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.NewEncoder(w).Encode(seen{r.PathValue("id"), r.URL.RawQuery, string(body), auth.OperatorOf(r.Context()),
			r.Header.Get("Content-Type"), auth.Anonymous(r.Context())})
	})
	mux.HandleFunc("GET /test/{id}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"not_found"}` + "\n"))
	})
	mux.HandleFunc("GET /", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("the console's shell")) })
	run := api.MCPDispatcherOver(mux, slog.New(slog.DiscardHandler))
	echo := mcp.Tool{Name: "echo", Group: mcp.GroupTrigger, Description: "Echo.",
		Input: &mcp.Schema{Type: "object", Required: []string{"id"}, Properties: map[string]*mcp.Schema{
			"id": {Type: "string"}, "limit": {Type: "integer"}, "params": {Type: "object", Open: true}}},
		Route: mcp.Route{Method: "POST", Path: "/test/{id}/echo", Query: []string{"limit"}, Body: []string{"params"}}}
	p := mcp.Principal{TokenID: "tok_1", Name: "analyst"}
	// The outer request is the agent's: no session, so the Gate marked it anonymous.
	ctx := context.Background()

	res, err := run(ctx, p, echo, json.RawMessage(`{"id":"a/b","limit":5,"params":{"day":"2026-01-01"}}`))
	if err != nil || res.IsError {
		t.Fatalf("result = %+v, %v", res, err)
	}
	var got seen
	if err := json.Unmarshal([]byte(res.Text), &got); err != nil {
		t.Fatal(err)
	}
	want := seen{ID: "a/b", Query: "limit=5", Body: `{"params":{"day":"2026-01-01"}}`, Operator: "mcp:analyst", ContentType: "application/json"}
	if got != want {
		t.Errorf("the route saw %+v; want %+v", got, want)
	}

	get := mcp.Tool{Name: "get", Group: mcp.GroupRuns, Description: "Get.",
		Input: &mcp.Schema{Type: "object", Required: []string{"id"}, Properties: map[string]*mcp.Schema{"id": {Type: "string"}}},
		Route: mcp.Route{Method: "GET", Path: "/test/{id}"}}
	res, err = run(ctx, p, get, json.RawMessage(`{"id":"missing"}`))
	if err != nil || !res.IsError || res.Text != `{"error":"not_found"}` {
		t.Errorf("a 404 of the route: %+v, %v; want its body as an error result", res, err)
	}

	// A tool whose route is not in the mux reaches nothing, least of all the
	// catch-all: it is the server's error, not an answer.
	gone := get
	gone.Route.Path = "/removed/{id}"
	if res, err := run(ctx, p, gone, json.RawMessage(`{"id":"x"}`)); err == nil {
		t.Errorf("a route that is not registered answered %+v", res)
	}
}

// EVERY TOOL NAMES A ROUTE THE ENGINE HAS. Registrar checks it (and panics),
// so renaming a route without its tool fails here, not in an agent's hands.
func TestMCPEveryToolNamesARegisteredRoute(t *testing.T) {
	file := "name: brevis\ntools:\n"
	for _, g := range mcp.Groups {
		if g != mcp.GroupSQLWrite {
			file += "  " + string(g) + ": true\n"
		}
	}
	mux := http.NewServeMux()
	listUI().WithMCP(mcpConfig(t, file), mcpTokens{}).Registrar(mux)
	tools := api.MCPStaticTools()
	if len(tools) == 0 {
		t.Fatal("no tool is registered")
	}
	if err := api.MCPRoutesRegistered(mux, tools); err != nil {
		t.Error(err)
	}
	renamed := tools[0]
	renamed.Route.Path = "/api/pipelines"
	if err := api.MCPRoutesRegistered(mux, []mcp.Tool{renamed}); err == nil ||
		!strings.Contains(err.Error(), renamed.Name) || !strings.Contains(err.Error(), "GET /api/pipelines") {
		t.Errorf("a tool whose route is gone: %v; want the tool and the route named", err)
	}
}

// A route that answers more than the engine will hold for one call is
// refused with its size, and not kept in memory to be cut.
func TestMCPDispatchRefusesAnAnswerTooLargeToHold(t *testing.T) {
	mux := http.NewServeMux()
	chunk := bytes.Repeat([]byte("x"), 1<<20)
	mux.HandleFunc("GET /test/huge", func(w http.ResponseWriter, _ *http.Request) {
		for i := 0; i < 17; i++ {
			_, _ = w.Write(chunk)
		}
	})
	run := api.MCPDispatcherOver(mux, slog.New(slog.DiscardHandler))
	huge := mcp.Tool{Name: "huge", Group: mcp.GroupRuns, Description: "Huge.", Input: &mcp.Schema{Type: "object"},
		Route: mcp.Route{Method: "GET", Path: "/test/huge"}}
	res, err := run(context.Background(), mcp.Principal{Name: "analyst"}, huge, json.RawMessage(`{}`))
	if err != nil || !res.IsError || res.Text != `{"bytes":17825792,"error":"response_too_large","maxBytes":16777216}` {
		t.Errorf("result = %.120s (isError %v), %v; want it refused with its size", res.Text, res.IsError, err)
	}
}

// The file's ceiling reaches a real tool: a list over it comes back cut by
// rows, valid JSON, saying so.
func TestMCPAListOverTheCeilingIsCutByRows(t *testing.T) {
	many := make([]postgres.WorkflowSummary, 25)
	for i := range many {
		many[i] = postgres.WorkflowSummary{Slug: fmt.Sprintf("workflow_%02d_%s", i, strings.Repeat("x", 900)), Project: "analytics"}
	}
	one, every := 0, 0
	ui := api.NewUI(readsFake{workflows: many}, mapDefs{one: &one, every: &every}, nil, nil, nil, catalogFake{}, branding.Default(), slog.New(slog.DiscardHandler))
	s := mcpEngineOf(t, ui, mcpConfig(t, "name: brevis\ntools:\n  workflows: true\nlimits:\n  max_response_bytes: 16KiB\n"),
		mcpTokens{scopes: []string{"workflows"}})
	text, isError := toolText(t, rpc(t, s, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_workflows"}}`))
	if isError || len(text) > 16<<10 {
		t.Fatalf("%d bytes, isError %v: %.200s", len(text), isError, text)
	}
	var body struct {
		Rows          []struct{ Slug string }
		Truncated     bool
		TruncatedRows int
		Total         int
	}
	if err := json.Unmarshal([]byte(text), &body); err != nil {
		t.Fatalf("not JSON: %v", err)
	}
	if !body.Truncated || len(body.Rows) == 0 || len(body.Rows)+body.TruncatedRows != 25 || body.Total != 25 {
		t.Errorf("%d rows kept, %d left out, truncated %v, total %d; want a cut list that adds up to 25",
			len(body.Rows), body.TruncatedRows, body.Truncated, body.Total)
	}
}

// mcpMeter records what /mcp counts.
type mcpMeter struct{ counted []string }

func (m *mcpMeter) TokenRequest(_ context.Context, token, outcome string, _ time.Duration) {
	m.counted = append(m.counted, token+" "+outcome)
}

// EVERY TOOL CALL LEAVES ONE LINE: which token, which tool, of which group,
// how it went and how long it took, and the NAMES of the arguments. A value an
// agent sent is data, and never reaches the log.
func TestMCPAToolCallIsAuditedWithoutItsArgumentValues(t *testing.T) {
	var log bytes.Buffer
	ui := listUILogging(slog.New(slog.NewTextHandler(&log, nil)))
	s := mcpEngineOf(t, ui, mcpConfig(t, "name: brevis\ntools:\n  workflows: true\n"), mcpTokens{scopes: []string{"workflows"}})

	rpc(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_workflows","arguments":{"q":"confidential-customer","page":1}}}`)
	rpc(t, s, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_runs","arguments":{"workflow":"confidential-customer"}}}`)
	rpc(t, s, `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`)

	var lines []string
	for _, l := range strings.Split(log.String(), "\n") {
		if strings.Contains(l, `msg="mcp call"`) {
			lines = append(lines, l)
		}
	}
	if len(lines) != 2 {
		t.Fatalf("%d audit lines; want one per tools/call and none for tools/list:\n%s", len(lines), log.String())
	}
	for _, want := range []string{"token=tok_1", "token_name=analyst", "tool=list_workflows", "group=workflows", "outcome=ok", "ms=", `args="[page q]"`} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("the line lacks %s:\n%s", want, lines[0])
		}
	}
	// A tool the token cannot reach is audited too, as refused, with no group to name.
	for _, want := range []string{"tool=list_runs", `group=""`, "outcome=refused", "args=[workflow]"} {
		if !strings.Contains(lines[1], want) {
			t.Errorf("the line lacks %s:\n%s", want, lines[1])
		}
	}
	if strings.Contains(log.String(), "confidential-customer") {
		t.Errorf("an argument's value reached the log:\n%s", log.String())
	}
	if strings.Contains(log.String(), mcpSecret) {
		t.Error("the bearer reached the log")
	}
}

// EVERY REQUEST TO /mcp IS COUNTED BY TOKEN AND OUTCOME, the series a gateway
// exposes for its own tokens. A tool's refusal is a 200 of the protocol and
// still counts as refused; a bearer that is no token counts as "unknown",
// never as what was sent.
func TestMCPCountsEveryRequestByTokenAndOutcome(t *testing.T) {
	meter := &mcpMeter{}
	var log bytes.Buffer
	ui := listUILogging(slog.New(slog.NewTextHandler(&log, nil))).WithMCPMeter(meter)
	s := mcpEngineOf(t, ui, mcpConfig(t, "name: brevis\ntools:\n  workflows: true\n"), mcpTokens{scopes: []string{"workflows"}})

	for _, c := range []mcpCall{
		{bearer: mcpSecret, body: `{"jsonrpc":"2.0","id":1,"method":"initialize"}`},
		{bearer: mcpSecret, body: `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_workflows"}}`},
		{bearer: mcpSecret, body: `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_workflows","arguments":{"page":0}}}`},
		{bearer: mcpSecret, body: `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"no_such_tool"}}`},
		{bearer: mcpSecret, body: `{"jsonrpc":"2.0","id":5,`},
		{bearer: mcpSecret, method: http.MethodGet},
		{bearer: "brv_a-guess-at-a-token", body: mcpPing},
		{body: mcpPing},
		{bearer: mcpSecret, body: mcpPing, header: map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"}},
	} {
		mcpDo(s, c)
	}
	want := []string{
		"tok_1 ok", "tok_1 ok", "tok_1 refused", "tok_1 refused", "tok_1 refused", "tok_1 refused",
		"unknown refused", "unknown refused",
	}
	// The cross-site request is refused by the server before any route: it is nobody's request to count.
	if strings.Join(meter.counted, "|") != strings.Join(want, "|") {
		t.Errorf("counted %q\n   want %q", meter.counted, want)
	}
	if strings.Contains(strings.Join(meter.counted, " ")+log.String(), "a-guess-at-a-token") {
		t.Error("a bearer that was sent became a label or a log line")
	}
}

// A route that failed counts as an error, and a token list that cannot be
// read as an error of nobody in particular.
func TestMCPCountsAFailureAsAnError(t *testing.T) {
	meter := &mcpMeter{}
	ui := api.NewUI(failingReads{}, nil, nil, nil, nil, catalogFake{}, branding.Default(), slog.New(slog.DiscardHandler)).WithMCPMeter(meter)
	s := mcpEngineOf(t, ui, mcpConfig(t, "name: brevis\ntools:\n  workflows: true\n"), mcpTokens{scopes: []string{"workflows"}})
	mcpDo(s, mcpCall{bearer: mcpSecret, body: `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_workflows"}}`})

	down := &mcpMeter{}
	ui = listUI().WithMCPMeter(down)
	s = mcpEngineOf(t, ui, mcpConfig(t, "name: brevis\n"), mcpTokens{down: true})
	mcpDo(s, mcpCall{bearer: mcpSecret, body: mcpPing})
	if strings.Join(meter.counted, "|") != "tok_1 error" || strings.Join(down.counted, "|") != "unknown error" {
		t.Errorf("counted %q and %q; want tok_1 error and unknown error", meter.counted, down.counted)
	}
}

// Without an mcp.yml nothing is counted: there is no endpoint to have traffic.
func TestMCPWithoutAFileCountsNothing(t *testing.T) {
	meter := &mcpMeter{}
	s := mcpEngineOf(t, listUI().WithMCPMeter(meter), nil, mcpTokens{})
	mcpDo(s, mcpCall{bearer: mcpSecret, body: mcpPing})
	if len(meter.counted) != 0 {
		t.Errorf("counted %q", meter.counted)
	}
}
