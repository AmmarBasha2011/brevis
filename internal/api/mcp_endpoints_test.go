package api_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"brevis.sh/brevis/internal/api"
	"brevis.sh/brevis/internal/domain/catalog"
	"brevis.sh/brevis/internal/infrastructure/endpointcall"
	"brevis.sh/brevis/internal/infrastructure/postgres"
)

const mcpEndpointsFile = "name: brevis\ntools:\n  endpoints: true\n"

// mcpPublished is two endpoints of one API: clicks asked to be a tool, sales
// did not.
func mcpPublished() endpointsFake {
	seven := "7"
	clicks := catalog.Endpoint{Name: "clicks", Path: "/v1/clicks", Tenant: "key",
		MCP: &catalog.EndpointMCP{Description: "Clicks per day for one campaign. Use it for trend questions."},
		Params: []catalog.EndpointParam{
			{Name: "campaign", Type: "string", MaxLen: 64, Required: true, Description: "Campaign slug."},
			{Name: "days", Type: "int", Min: i64(1), Max: i64(90), Default: &seven},
			{Name: "all", Type: "bool"},
		}}
	sales := catalog.Endpoint{Name: "sales", Path: "/v1/sales", Tenant: "none"}
	at := time.Now().Add(-time.Hour)
	return endpointsFake{all: []postgres.PublishedEndpoint{
		{API: "metrics-api", Name: "clicks", Path: clicks.Path, Tenant: "key", Endpoint: clicks, PublishedAt: at},
		{API: "metrics-api", Name: "sales", Path: sales.Path, Tenant: "none", Endpoint: sales, PublishedAt: at},
	}}
}

// mcpEndpoints is an engine that can call "metrics-api" at apiURL, with one
// mcp token of the endpoints scope.
func mcpEndpoints(t *testing.T, published endpointsFake, apiURL string, log *slog.Logger) *api.Server {
	t.Helper()
	calls, err := endpointcall.New("metrics-api="+apiURL, "engine-key")
	if err != nil {
		t.Fatal(err)
	}
	ui := dataUI(catalogFake{}).WithEndpoints(published).WithEndpointCalls(calls, loggedIn)
	if log != nil {
		ui = ui.WithLogger(log)
	}
	return mcpEngineOf(t, ui, mcpConfig(t, mcpEndpointsFile), mcpTokens{scopes: []string{"endpoints"}})
}

func mcpListed(t *testing.T, s *api.Server) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, raw := range rpc(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)["result"].(map[string]any)["tools"].([]any) {
		tool := raw.(map[string]any)
		out[tool["name"].(string)] = tool
	}
	return out
}

// AN ENDPOINT WITH AN `mcp:` BLOCK IS A TOOL, named for its API and itself,
// described by its author, taking its own parameters; one without the block
// is not. Publishing is all it takes: the list is read per request.
func TestMCPAPublishedEndpointWithAnMCPBlockIsATool(t *testing.T) {
	s := mcpEndpoints(t, mcpPublished(), "http://127.0.0.1:1", nil)
	tools := mcpListed(t, s)
	for _, fixed := range []string{"list_endpoints", "get_endpoint", "list_endpoint_metrics", "get_endpoint_metrics"} {
		if tools[fixed] == nil {
			t.Errorf("%s is not listed", fixed)
		}
	}
	if tools["endpoint_metrics_api_sales"] != nil {
		t.Error("an endpoint with no mcp block is a tool")
	}
	tool := tools["endpoint_metrics_api_clicks"]
	if tool == nil {
		t.Fatalf("clicks is not a tool: %v", tools)
	}
	if tool["description"] != "Clicks per day for one campaign. Use it for trend questions." {
		t.Errorf("description = %v", tool["description"])
	}
	if h := tool["annotations"].(map[string]any); h["readOnlyHint"] != true {
		t.Errorf("hints = %v; an endpoint only reads", h)
	}
	schema, _ := json.Marshal(tool["inputSchema"])
	want := `{"additionalProperties":false,"properties":{` +
		`"all":{"type":"boolean"},` +
		`"campaign":{"description":"Campaign slug.","maxLength":64,"type":"string"},` +
		`"days":{"default":7,"maximum":90,"minimum":1,"type":"integer"}},` +
		`"required":["campaign"],"type":"object"}`
	if string(schema) != want {
		t.Errorf("schema = %s\nwant     %s", schema, want)
	}
}

// The tool exists only where the engine can call the API: an API whose
// address BREVIS_ENDPOINTS_URLS does not name is listed by list_endpoints and
// is no tool.
func TestMCPAnEndpointTheEngineCannotCallIsNoTool(t *testing.T) {
	p := mcpPublished()
	p.all[0].API = "another-api"
	if tools := mcpListed(t, mcpEndpoints(t, p, "http://127.0.0.1:1", nil)); tools["endpoint_another_api_clicks"] != nil {
		t.Error("an endpoint of an API with no address is a tool")
	}
}

// THE CALL: the arguments go to the API as its query parameters, under the
// engine's key, and the rows come back. An argument off the schema never
// reaches the API, and the API's own refusal is an error result.
func TestMCPAnEndpointToolCallsItsAPIWithTheArguments(t *testing.T) {
	var got *http.Request
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		w.Header().Set("X-Brevis-Cache", "hit")
		w.WriteHeader(status)
		if status != http.StatusOK {
			_, _ = w.Write([]byte(`{"error":"the parameter days is at most 90"}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"day":"2026-10-12","clicks":412}]}`))
	}))
	defer srv.Close()
	s := mcpEndpoints(t, mcpPublished(), srv.URL, nil)

	out, isError := mcpTool(t, s, "endpoint_metrics_api_clicks", `{"campaign":"spring","days":30,"all":true}`)
	if isError || len(out["rows"].([]any)) != 1 || out["cache"] != "hit" {
		t.Fatalf("answer = %v, error %v", out, isError)
	}
	q := got.URL.Query()
	if got.URL.Path != "/v1/clicks" || q.Get("campaign") != "spring" || q.Get("days") != "30" || q.Get("all") != "true" ||
		got.Header.Get("Authorization") != "Bearer engine-key" {
		t.Errorf("the API was asked %s with %v", got.URL, got.Header.Get("Authorization"))
	}

	got = nil
	for name, args := range map[string]string{
		"a missing required argument": `{"days":30}`,
		"an argument of another type": `{"campaign":"spring","days":"thirty"}`,
		"an argument nobody declared": `{"campaign":"spring","tenant":"acme"}`,
		"an argument past its bound":  `{"campaign":"spring","days":91}`,
	} {
		refused := rpc(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"endpoint_metrics_api_clicks","arguments":`+args+`}}`)
		if e, _ := refused["error"].(map[string]any); e == nil || e["code"] != float64(-32602) || got != nil {
			t.Errorf("%s: %v, the API asked %v; want invalid params and no call", name, refused, got != nil)
		}
	}

	status = http.StatusBadRequest
	out, isError = mcpTool(t, s, "endpoint_metrics_api_clicks", `{"campaign":"spring"}`)
	if !isError || out["status"] != float64(400) || !strings.Contains(out["error"].(string), "at most 90") {
		t.Errorf("the API's refusal = %v, error %v", out, isError)
	}
}

// A PARAMETER CALLED `name` OR `api` IS A PARAMETER: the route behind every
// endpoint tool has placeholders of those names, which are the tool's own,
// and an endpoint that looks a customer up by name is still a tool. The
// arguments reach the API; the endpoint called is the tool's.
func TestMCPAnEndpointWithAParameterCalledNameOrAPIIsATool(t *testing.T) {
	var got *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		_, _ = w.Write([]byte(`{"data":[{"id":7}]}`))
	}))
	defer srv.Close()
	find := catalog.Endpoint{Name: "find_customer", Path: "/v1/find_customer", Tenant: "key",
		MCP: &catalog.EndpointMCP{Description: "Find a customer by a loosely typed name."},
		Params: []catalog.EndpointParam{
			{Name: "name", Type: "string", MaxLen: 128, Required: true, Description: "The name as typed."},
			{Name: "api", Type: "string", MaxLen: 32},
		}}
	p := mcpPublished()
	p.all = append(p.all, postgres.PublishedEndpoint{API: "metrics-api", Name: find.Name, Path: find.Path,
		Tenant: "key", Endpoint: find, PublishedAt: time.Now()})
	s := mcpEndpoints(t, p, srv.URL, nil)

	if mcpListed(t, s)["endpoint_metrics_api_find_customer"] == nil {
		t.Fatal("an endpoint with a parameter called name is not a tool")
	}
	out, isError := mcpTool(t, s, "endpoint_metrics_api_find_customer", `{"name":"clicks","api":"v2"}`)
	if isError || got == nil {
		t.Fatalf("answer = %v, error %v", out, isError)
	}
	if q := got.URL.Query(); got.URL.Path != "/v1/find_customer" || q.Get("name") != "clicks" || q.Get("api") != "v2" {
		t.Errorf("the API was asked %s; want find_customer with its two parameters", got.URL)
	}
}

// A token without the endpoints scope has none of these tools, the
// endpoint's included.
func TestMCPEndpointToolsNeedTheEndpointsScope(t *testing.T) {
	calls, _ := endpointcall.New("metrics-api=http://127.0.0.1:1", "engine-key")
	ui := dataUI(catalogFake{}).WithEndpoints(mcpPublished()).WithEndpointCalls(calls, loggedIn)
	s := mcpEngineOf(t, ui, mcpConfig(t, "name: brevis\ntools:\n  endpoints: true\n  catalog: true\n"), mcpTokens{scopes: []string{"catalog"}})
	for name := range mcpListed(t, s) {
		if strings.Contains(name, "endpoint") {
			t.Errorf("%s is listed to a token with no endpoints scope", name)
		}
	}
}

// Two endpoints that come to the same tool name are one tool and a line in
// the log, not a list that fails: the names are data.
func TestMCPTwoEndpointsOfOneToolNameAreOneToolAndAWarning(t *testing.T) {
	p := mcpPublished()
	twin := p.all[0]
	twin.API = "metrics.api" // the same letters once normalized
	p.all = append(p.all, twin)
	calls, _ := endpointcall.New("metrics-api=http://127.0.0.1:1,metrics.api=http://127.0.0.1:1", "engine-key")
	var log bytes.Buffer
	ui := dataUI(catalogFake{}).WithEndpoints(p).WithEndpointCalls(calls, loggedIn).
		WithLogger(slog.New(slog.NewTextHandler(&log, nil)))
	s := mcpEngineOf(t, ui, mcpConfig(t, mcpEndpointsFile), mcpTokens{scopes: []string{"endpoints"}})
	if tools := mcpListed(t, s); tools["endpoint_metrics_api_clicks"] == nil || len(tools) != 5 {
		t.Errorf("%d tools; want the four fixed ones and one endpoint", len(tools))
	}
	if !strings.Contains(log.String(), "endpoint_metrics_api_clicks") || !strings.Contains(log.String(), "already taken") {
		t.Errorf("the collision was not logged:\n%s", log.String())
	}
}

// The route an endpoint tool names is the engine's own: a rename of the
// "Try it" route fails here, not in an agent's hands.
func TestMCPAnEndpointToolNamesARegisteredRoute(t *testing.T) {
	mux := http.NewServeMux()
	dataUI(catalogFake{}).WithEndpoints(mcpPublished()).Registrar(mux)
	tool := api.MCPEndpointTool("metrics-api", "clicks", mcpPublished().all[0].Endpoint)
	if err := api.MCPRoutesRegistered(mux, append(api.MCPStaticTools(), tool)); err != nil {
		t.Error(err)
	}
}

// THE CONTRACT WITH brevis-sql-api. Its test writes each parameter as the
// manifest prints it beside the schema it tells an OpenAPI client; this
// builds the tool's schema from the same parameter and must get the same
// one. The two modules import nothing of each other, so this file is what
// keeps an agent and an HTTP client told the same thing.
func TestMCPAParametersSchemaIsTheOneTheAPIPublishes(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "sql", "internal", "api", "testdata", "mcp", "param-schemas.golden.json"))
	if err != nil {
		t.Fatal(err)
	}
	var pairs []struct {
		Param  catalog.EndpointParam `json:"param"`
		Schema map[string]any        `json:"schema"`
	}
	if err := json.Unmarshal(raw, &pairs); err != nil {
		t.Fatal(err)
	}
	if len(pairs) < 6 {
		t.Fatalf("%d parameters in the contract; want one per type at least", len(pairs))
	}
	for _, p := range pairs {
		built, _ := json.Marshal(api.MCPParamSchema(p.Param))
		var got map[string]any
		_ = json.Unmarshal(built, &got)
		if !reflect.DeepEqual(got, p.Schema) {
			want, _ := json.Marshal(p.Schema)
			t.Errorf("a %s parameter: the engine says %s, the API says %s", p.Param.Type, built, want)
		}
	}
}
