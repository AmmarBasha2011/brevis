package api

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"brevis.sh/brevis/sql/internal/connections"
)

// loadWithRegistry is fixture keeping what Describe needs: the registry and
// the file's path.
func loadWithRegistry(t *testing.T, file string) (*Config, *connections.Registry, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("APP_DSN", "postgres://reader:pw@db:5432/app?sslmode=disable")
	regPath, path := filepath.Join(dir, "brevis.yaml"), filepath.Join(dir, "api.yaml")
	if err := os.WriteFile(regPath, []byte("connections:\n  - {name: warehouse, dialect: postgres, dsn_from: APP_DSN}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(file), 0o600); err != nil {
		t.Fatal(err)
	}
	reg, err := connections.Load(regPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path, reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	return cfg, reg, path
}

const withMCP = `
name: metrics-api
connection: warehouse
listen:
  addr: :8080
params:
  campaign: {type: string, max_len: 64, description: Campaign slug.}
endpoints:
  - name: clicks
    path: /v1/clicks
    tenant: none
    mcp:
      description: "  Clicks per day for one campaign. Use it for trend questions.  "
    params:
      campaign: {ref: campaign}
      days: {type: int, min: 1, max: 90, description: How many days back.}
    sql: select {{ campaign }} as c, {{ days }} as d
  - name: orders
    path: /v1/orders
    tenant: none
    sql: select 1 as k
`

// AN ENDPOINT BECOMES A TOOL BY SAYING SO: `mcp:` with a description, which
// an agent reads to choose it. A parameter's description travels with its
// definition, through a ref too.
func TestAnEndpointDeclaresItsMCPToolAndItsParametersDescriptions(t *testing.T) {
	cfg, err := fixture(t, withMCP, nil)
	if err != nil {
		t.Fatal(err)
	}
	clicks, orders := cfg.Endpoints[0], cfg.Endpoints[1]
	if clicks.MCP == nil || clicks.MCP.Description != "Clicks per day for one campaign. Use it for trend questions." {
		t.Errorf("clicks.MCP = %+v", clicks.MCP)
	}
	if orders.MCP != nil {
		t.Error("an endpoint with no `mcp:` is a tool")
	}
	if got := clicks.Params["campaign"].Description; got != "Campaign slug." {
		t.Errorf("the ref lost its definition's description: %q", got)
	}
	schema, _ := json.Marshal(paramSchema(clicks.Params["days"]))
	if want := `{"description":"How many days back.","maximum":90,"minimum":1,"type":"integer"}`; string(schema) != want {
		t.Errorf("schema = %s, want %s", schema, want)
	}
}

func TestAnMCPBlockThatCannotBeHonoredIsRefusedByName(t *testing.T) {
	block := `    mcp:
      description: "  Clicks per day for one campaign. Use it for trend questions.  "
`
	cases := map[string]struct{ file, says string }{
		"no description":         {strings.Replace(withMCP, block, "    mcp: {}\n", 1), "endpoint clicks: `mcp` needs a `description`"},
		"a blank description":    {strings.Replace(withMCP, block, "    mcp: {description: \"  \"}\n", 1), "endpoint clicks: `mcp` needs a `description`"},
		"a description too long": {strings.Replace(withMCP, block, "    mcp: {description: "+strings.Repeat("a", 1025)+"}\n", 1), "`mcp.description` is over 1024"},
		"an unknown key":         {strings.Replace(withMCP, block, "    mcp: {description: x, title: y}\n", 1), "title"},
		"a parameter's too long": {strings.Replace(withMCP, "description: How many days back.", "description: "+strings.Repeat("a", 257), 1), "parameter days: `description` is over 256"},
		"a ref with its own":     {strings.Replace(withMCP, "{ref: campaign}", "{ref: campaign, description: Mine.}", 1), "a `ref` takes nothing else"},
	}
	for name, c := range cases {
		if _, err := fixture(t, c.file, nil); err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: %v; want it to say %q", name, err, c.says)
		}
	}
}

// The manifest carries both, and an endpoint without them prints as before:
// the golden manifest of describe_test.go did not change.
func TestTheManifestCarriesTheMCPBlockAndTheDescriptions(t *testing.T) {
	cfg, reg, path := loadWithRegistry(t, withMCP)
	out, err := Describe(path, cfg, reg)
	if err != nil {
		t.Fatal(err)
	}
	var m Manifest
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatal(err)
	}
	if m.Version != 1 {
		t.Errorf("version = %d; an optional field does not make a new one", m.Version)
	}
	clicks, orders := m.Endpoints[0], m.Endpoints[1]
	if clicks.MCP == nil || !strings.HasPrefix(clicks.MCP.Description, "Clicks per day") {
		t.Errorf("clicks.mcp = %+v", clicks.MCP)
	}
	if clicks.Params[0].Name != "campaign" || clicks.Params[0].Description != "Campaign slug." {
		t.Errorf("params = %+v", clicks.Params)
	}
	if orders.MCP != nil || bytes.Contains(out, []byte(`"mcp": null`)) {
		t.Errorf("an endpoint with no block prints one:\n%s", out)
	}
}

// THE CONTRACT WITH THE ENGINE. The engine builds a tool's input schema from
// a manifest's parameters and imports nothing of this module, so nothing but
// this file keeps the two in step: each parameter as the manifest prints it,
// beside the schema this module tells an OpenAPI client. The engine's test
// (internal/api/mcp_endpoints_test.go) reads the same file and must build
// the same schema from the same parameter.
func TestTheParameterSchemaContractWithTheEngine(t *testing.T) {
	one, ninety, seven, yes, last := int64(1), int64(90), "7", "true", "last_7_days"
	params := []Param{
		{Type: typeString, MaxLen: 64, Description: "Campaign slug."},
		{Type: typeString, MaxLen: 32, Required: true},
		{Type: typeInt, Min: &one, Max: &ninety, Default: &seven, Description: "How many days back."},
		{Type: typeInt},
		{Type: typeDate, Description: "The first day."},
		{Type: typeBool, Default: &yes},
		{Type: typeEnum, Values: []string{"web", "app"}, Description: "Where the click came from."},
		{Type: typePeriod, Default: &last},
	}
	type pair struct {
		Param  ManifestParam  `json:"param"`
		Schema map[string]any `json:"schema"`
	}
	var pairs []pair
	for _, p := range params {
		pairs = append(pairs, pair{
			Param: ManifestParam{Name: "p", Type: p.Type, Default: p.Default, Required: p.Required, Values: p.Values,
				Min: p.Min, Max: p.Max, MaxLen: p.MaxLen, Description: p.Description},
			Schema: paramSchema(p),
		})
	}
	got, err := json.MarshalIndent(pairs, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	golden := filepath.Join("testdata", "mcp", "param-schemas.golden.json")
	if *update {
		if err := os.MkdirAll(filepath.Dir(golden), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(golden, got, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("%v (run with -update to write it)", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("the contract changed; the engine's schema must change with it (then -update):\n%s", got)
	}
}
