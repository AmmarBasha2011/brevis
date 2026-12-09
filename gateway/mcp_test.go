package gateway_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"brevis.sh/brevis/gateway"
)

const withMCP = `
    mcp:
      description: Record one click. Use it only when asked to log one.
      input_schema:
        type: object
        required: [event_id]
        properties:
          event_id: {type: string, maxLength: 64, description: The click's id.}
          kind: {type: string, enum: [view, buy]}
          amount: {type: number, minimum: 0}
          tags: {type: array, maxItems: 5, items: {type: string}}
`

func mcpStream(block string) string {
	return strings.Replace(valid, "    sink:", strings.TrimPrefix(block, "\n")+"    sink:", 1)
}

// A STREAM MAY ASK TO BE A TOOL. The block travels in the manifest as two
// settings, the schema as compact JSON with its keys in order, so the engine
// reads it with the settings it already reads and the same schema is always
// the same text.
func TestAStreamCarriesItsMCPBlockInTheManifest(t *testing.T) {
	cfg, err := load(t, mcpStream(withMCP))
	if err != nil {
		t.Fatal(err)
	}
	m, err := gateway.Describe(cfg, locators(), "", time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	st := streamNamed(t, m, "clicks")
	if f := fieldAt(t, st, "mcp.description"); f.Value != "Record one click. Use it only when asked to log one." || f.Default {
		t.Errorf("mcp.description = %+v", f)
	}
	text, _ := fieldAt(t, st, "mcp.input_schema").Value.(string)
	want := `{"properties":{"amount":{"minimum":0,"type":"number"},"event_id":{"description":"The click's id.","maxLength":64,"type":"string"},` +
		`"kind":{"enum":["view","buy"],"type":"string"},"tags":{"items":{"type":"string"},"maxItems":5,"type":"array"}},` +
		`"required":["event_id"],"type":"object"}`
	if text != want {
		t.Errorf("mcp.input_schema = %s\nwant               %s", text, want)
	}
	if !json.Valid([]byte(text)) {
		t.Error("the schema is not JSON")
	}
	if m.Version != 2 {
		t.Errorf("version = %d; the block is two settings, not a new manifest", m.Version)
	}
}

// A stream with no block says nothing about MCP: the manifest every gateway
// printed before, which is what keeps a stream from becoming a tool by
// accident. And a block with only a description takes any object.
func TestAStreamWithNoMCPBlockIsDescribedAsBefore(t *testing.T) {
	for name, yaml := range map[string]string{
		"no block":         valid,
		"description only": mcpStream("\n    mcp: {description: Record one click.}\n"),
	} {
		cfg, err := load(t, yaml)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		m, err := gateway.Describe(cfg, locators(), "", time.Now())
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range streamNamed(t, m, "clicks").Fields {
			if f.Path == "mcp.input_schema" || (name == "no block" && strings.HasPrefix(f.Path, "mcp")) {
				t.Errorf("%s: the manifest carries %s", name, f.Path)
			}
		}
	}
}

// What the engine would not enforce is refused at load, by name: a keyword
// accepted and ignored is a rule its author believes in and nobody applies.
func TestTheMCPBlockRefusesWhatNobodyWouldCheck(t *testing.T) {
	schema := func(body string) string {
		return mcpStream("\n    mcp:\n      description: Record one click.\n      input_schema: " + body + "\n")
	}
	for name, c := range map[string]struct{ yaml, says string }{
		"no description":             {mcpStream("\n    mcp: {description: '  '}\n"), "needs a `description`"},
		"a description too long":     {mcpStream("\n    mcp: {description: " + strings.Repeat("a", 1025) + "}\n"), "at most 1024"},
		"a key the block has not":    {mcpStream("\n    mcp: {description: x, tool_name: y}\n"), "tool_name"},
		"a schema that is a list":    {schema("[a, b]"), "not a mapping"},
		"an event that is no object": {schema("{type: string}"), "`type` is object"},
		"a keyword nobody checks":    {schema("{type: object, properties: {id: {type: string, pattern: '^a'}}}"), "mcp.input_schema.properties.id.pattern"},
		"a type that does not exist": {schema("{type: object, properties: {id: {type: text}}}"), "mcp.input_schema.properties.id.type"},
		"a required nobody declared": {schema("{type: object, required: [id]}"), "does not declare"},
		"an enum of numbers":         {schema("{type: object, properties: {n: {type: string, enum: [1, 2]}}}"), "an enum is of strings"},
		"a bound on a string":        {schema("{type: object, properties: {n: {type: string, minimum: 1}}}"), "does not fit a schema of type string"},
		"an array of nothing":        {schema("{type: object, properties: {n: {type: array}}}"), "no `items`"},
	} {
		_, err := load(t, c.yaml)
		if err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: %v; want it to say %q", name, err, c.says)
		}
	}
}
