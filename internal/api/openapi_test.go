package api_test

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"brevis.sh/brevis/internal/domain/catalog"
	"brevis.sh/brevis/internal/infrastructure/postgres"
	"brevis.sh/brevis/internal/mcp"
)

// notAPI are the routes that serve the console itself, not data: the SPA,
// its files and its old address.
var notAPI = map[string]bool{"GET /": true, "GET /assets/": true, "GET /app": true, "GET /app/{path}": true}

// THE SPEC IS WRITTEN BY HAND, SO THIS KEEPS IT HONEST: every route
// registered in this package is in openapi.yaml with its method, and every
// operation there is still registered.
func TestTheSpecListsEveryRegisteredRoute(t *testing.T) {
	registered := map[string]bool{}
	wildcard := regexp.MustCompile(`\{(\w+)\.\.\.\}`)
	for _, pattern := range registeredRoutes(t) {
		if key := wildcard.ReplaceAllString(pattern, "{$1}"); !notAPI[key] {
			registered[key] = true
		}
	}
	raw, err := os.ReadFile("openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Paths map[string]map[string]any `yaml:"paths"`
	}
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	documented := map[string]bool{}
	for path, ops := range spec.Paths {
		for method := range ops {
			documented[strings.ToUpper(method)+" "+path] = true
		}
	}
	if len(registered) < 50 {
		t.Fatalf("found %d routes; the scan is broken", len(registered))
	}
	for r := range registered {
		if !documented[r] {
			t.Errorf("%s is registered and not in openapi.yaml", r)
		}
	}
	for d := range documented {
		if !registered[d] {
			t.Errorf("%s is in openapi.yaml and no longer registered", d)
		}
	}
}

type streamsFake []postgres.PublishedStream

func (f streamsFake) Streams(context.Context) ([]postgres.PublishedStream, error) { return f, nil }

// ONE DOCUMENT: the engine's routes, every published stream and endpoint at
// its own service's address, and a path two services share named, not lost
// in silence.
func TestTheDocumentMergesWhatIsPublished(t *testing.T) {
	min := int64(1)
	views := catalog.Endpoint{Name: "views", Path: "/v1/views", Params: []catalog.EndpointParam{
		{Name: "limit", Type: "int", Min: &min}, {Name: "when", Type: "period"}}}
	endpoints := endpointsFake{all: []postgres.PublishedEndpoint{
		{API: "metrics-api", Name: "views", Path: "/v1/views", Endpoint: views,
			Manifest: postgres.APIManifest{PublicURL: "https://api.example.com"}},
		{API: "metrics-api", Name: "clash", Path: "/v1/events", Endpoint: catalog.Endpoint{Name: "clash", Path: "/v1/events"}},
	}}
	streams := streamsFake{
		{Gateway: "edge", PublicURL: "https://ingest.example.com", Name: "events", Path: "/v1/events",
			Fields: []catalog.ManifestField{{Path: "format", Value: "array"},
				{Path: "identity.source_key", Value: "id"}, {Path: "identity.record_ts", Value: "at"}}},
	}
	ui := dataUI(catalogFake{}).WithEndpoints(endpoints).WithStreams(streams)
	code, doc := dataJSON(t, ui, "GET", "/api/openapi.json", "", "")
	if code != 200 {
		t.Fatalf("%d", code)
	}
	paths := doc["paths"].(map[string]any)
	if _, ok := paths["/api/runs"]; !ok {
		t.Error("the engine's own routes are missing")
	}
	ev := paths["/v1/events"].(map[string]any)
	if ev["servers"].([]any)[0].(map[string]any)["url"] != "https://ingest.example.com" {
		t.Errorf("stream servers = %v", ev["servers"])
	}
	schema := ev["post"].(map[string]any)["requestBody"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)
	if schema["type"] != "array" || len(schema["items"].(map[string]any)["required"].([]any)) != 2 {
		t.Errorf("stream body = %v", schema)
	}
	if _, isEndpoint := ev["get"]; isEndpoint {
		t.Error("an endpoint took a path a stream already listed")
	}
	v := paths["/v1/views"].(map[string]any)
	if v["servers"].([]any)[0].(map[string]any)["url"] != "https://api.example.com" {
		t.Errorf("endpoint servers = %v", v["servers"])
	}
	if n := len(v["get"].(map[string]any)["parameters"].([]any)); n != 4 {
		t.Errorf("parameters = %d, want limit, when, start_date and end_date", n)
	}
	if c := doc["x-brevis-conflicts"].([]any); len(c) != 1 || c[0] != "endpoints metrics-api /v1/events" {
		t.Errorf("conflicts = %v", c)
	}
}

type streamsDown struct{}

func (streamsDown) Streams(context.Context) ([]postgres.PublishedStream, error) {
	return nil, context.DeadlineExceeded
}

// A read that fails leaves its part out and says so; the engine's own routes
// are still served.
func TestTheDocumentDegradesInsteadOfFailing(t *testing.T) {
	ui := dataUI(catalogFake{}).WithEndpoints(twoAPIs()).WithStreams(streamsDown{})
	code, doc := dataJSON(t, ui, "GET", "/api/openapi.json", "", "")
	if code != 200 {
		t.Fatalf("%d", code)
	}
	if p, _ := doc["x-brevis-partial"].([]any); len(p) != 1 || p[0] != "streams" {
		t.Errorf("x-brevis-partial = %v", doc["x-brevis-partial"])
	}
	paths := doc["paths"].(map[string]any)
	if _, ok := paths["/api/runs"]; !ok {
		t.Error("the engine's routes are missing")
	}
	if _, ok := paths["/v1/orders"]; !ok {
		t.Error("the endpoints that could be read are missing")
	}
}

// ONE VOCABULARY: the scopes the document lists are the groups the engine
// has, in their order. A group added to one and not the other is a token the
// console can make and no generated client can ask for.
func TestTheSpecListsEveryTokenScope(t *testing.T) {
	raw, err := os.ReadFile("openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Components struct {
			Schemas struct {
				TokenScope struct {
					Enum []string `yaml:"enum"`
				} `yaml:"TokenScope"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	var groups []string
	for _, g := range mcp.Groups {
		groups = append(groups, string(g))
	}
	if got := spec.Components.Schemas.TokenScope.Enum; strings.Join(got, ",") != strings.Join(groups, ",") {
		t.Errorf("TokenScope = %v; the groups are %v", got, groups)
	}
}

// registeredRoutes is every "METHOD /path" this package registers on a mux,
// read from its source: a route added anywhere in the package is seen, with
// no list to keep beside it.
func registeredRoutes(t *testing.T) []string {
	t.Helper()
	files, _ := filepath.Glob("*.go")
	fset := token.NewFileSet()
	route := regexp.MustCompile(`^(GET|POST|PUT|PATCH|DELETE) /\S*$`)
	var out []string
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || (sel.Sel.Name != "HandleFunc" && sel.Sel.Name != "Handle") {
				return true
			}
			lit, ok := call.Args[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			if s, _ := strconv.Unquote(lit.Value); route.MatchString(s) {
				out = append(out, s)
			}
			return true
		})
	}
	return out
}
