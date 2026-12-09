package mcp_test

import (
	"encoding/json"
	"strings"
	"testing"

	"brevis.sh/brevis/internal/mcp"
)

// A SCHEMA THAT ARRIVES AS DATA is read into what this package enforces, and
// what it lists back is what it will hold an event to.
func TestParseSchemaReadsWhatItEnforces(t *testing.T) {
	s, err := mcp.ParseSchema([]byte(`{"type":"object","required":["event_id"],"properties":{
		"event_id":{"type":"string","maxLength":8,"description":"The id."},
		"kind":{"type":"string","enum":["view","buy"]},
		"amount":{"type":"number","minimum":0,"maximum":10},
		"tags":{"type":"array","maxItems":2,"items":{"type":"string"}},
		"extra":{"type":"object","additionalProperties":true}}}`))
	if err != nil {
		t.Fatal(err)
	}
	listed, _ := json.Marshal(s)
	want := `{"additionalProperties":false,"properties":{"amount":{"maximum":10,"minimum":0,"type":"number"},` +
		`"event_id":{"description":"The id.","maxLength":8,"type":"string"},` +
		`"extra":{"additionalProperties":true,"properties":{},"type":"object"},"kind":{"enum":["view","buy"],"type":"string"},` +
		`"tags":{"items":{"type":"string"},"maxItems":2,"type":"array"}},"required":["event_id"],"type":"object"}`
	if string(listed) != want {
		t.Errorf("listed %s\nwant   %s", listed, want)
	}
	if err := s.Validate(json.RawMessage(`{"event_id":"a1","kind":"buy","amount":3.5,"tags":["x"],"extra":{"any":1}}`)); err != nil {
		t.Errorf("a fitting event: %v", err)
	}
	for name, event := range map[string]string{
		"a missing required":    `{"kind":"buy"}`,
		"a key nobody declared": `{"event_id":"a1","user":"x"}`,
		"a value off the enum":  `{"event_id":"a1","kind":"sell"}`,
		"a number past its max": `{"event_id":"a1","amount":11}`,
		"a string too long":     `{"event_id":"123456789"}`,
		"a list too long":       `{"event_id":"a1","tags":["a","b","c"]}`,
	} {
		if s.Validate(json.RawMessage(event)) == nil {
			t.Errorf("%s was accepted: %s", name, event)
		}
	}
}

// A keyword this package does not check is refused, never dropped: a tool
// must not show a rule nobody applies.
func TestParseSchemaRefusesWhatItWouldNotEnforce(t *testing.T) {
	for name, raw := range map[string]string{
		"not an object":              `["type"]`,
		"a keyword nobody checks":    `{"type":"object","properties":{"id":{"type":"string","pattern":"^a"}}}`,
		"a type that does not exist": `{"type":"object","properties":{"id":{"type":"text"}}}`,
		"a required nobody declared": `{"type":"object","required":["id"]}`,
		"an array of nothing":        `{"type":"object","properties":{"l":{"type":"array"}}}`,
		"an enum of numbers":         `{"type":"object","properties":{"n":{"type":"string","enum":[1]}}}`,
		"a bound that is text":       `{"type":"object","properties":{"n":{"type":"integer","minimum":"1"}}}`,
		"nested without end":         strings.Repeat(`{"type":"array","items":`, 12) + `{"type":"string"}` + strings.Repeat(`}`, 12),
		"larger than a schema is":    `{"type":"object","description":"` + strings.Repeat("a", 17<<10) + `"}`,
	} {
		if s, err := mcp.ParseSchema([]byte(raw)); err == nil {
			t.Errorf("%s: parsed as %+v", name, s)
		}
	}
}
