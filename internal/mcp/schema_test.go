package mcp_test

import (
	"encoding/json"
	"errors"
	"testing"

	"brevis.sh/brevis/internal/mcp"
)

func triggerSchema() *mcp.Schema {
	return &mcp.Schema{
		Type: "object",
		Properties: map[string]*mcp.Schema{
			"workflow": {Type: "string", Description: "The workflow's slug.", MaxLength: 12},
			"status":   {Type: "string", Enum: []string{"success", "failed"}},
			"limit":    {Type: "integer", Minimum: mcp.Bound(1), Maximum: mcp.Bound(100)},
			"ratio":    {Type: "number", Minimum: mcp.Bound(0), Maximum: mcp.Bound(1)},
			"dry_run":  {Type: "boolean"},
			"tags":     {Type: "array", Items: &mcp.Schema{Type: "string", MaxLength: 5}, MaxItems: 2},
			"params":   {Type: "object", Open: true},
			"window": {Type: "object", Required: []string{"from"}, Properties: map[string]*mcp.Schema{
				"from": {Type: "string"}, "to": {Type: "string"},
			}},
		},
		Required: []string{"workflow"},
	}
}

// The schema an agent is shown is JSON Schema it already knows how to read.
func TestSchemaIsWrittenAsJSONSchema(t *testing.T) {
	raw, err := json.Marshal(triggerSchema())
	if err != nil {
		t.Fatal(err)
	}
	same(t, string(raw), `{
		"type":"object","additionalProperties":false,"required":["workflow"],
		"properties":{
			"workflow":{"type":"string","description":"The workflow's slug.","maxLength":12},
			"status":{"type":"string","enum":["success","failed"]},
			"limit":{"type":"integer","minimum":1,"maximum":100},
			"ratio":{"type":"number","minimum":0,"maximum":1},
			"dry_run":{"type":"boolean"},
			"tags":{"type":"array","items":{"type":"string","maxLength":5},"maxItems":2},
			"params":{"type":"object","properties":{},"additionalProperties":true},
			"window":{"type":"object","additionalProperties":false,"required":["from"],
				"properties":{"from":{"type":"string"},"to":{"type":"string"}}}}}`)
	empty, _ := json.Marshal(&mcp.Schema{Type: "object"})
	same(t, string(empty), `{"type":"object","properties":{},"additionalProperties":false}`)
}

func TestSchemaAcceptsArgumentsThatFit(t *testing.T) {
	for _, args := range []string{
		`{"workflow":"billing"}`,
		`{"workflow":"billing","status":"failed","limit":100,"ratio":0.5,"dry_run":true,"tags":["a","b"]}`,
		`{"workflow":"billing","limit":1,"ratio":1,"tags":[]}`,
		`{"workflow":"billing","params":{"anything":[1,{"goes":null}]}}`,
		`{"workflow":"billing","window":{"from":"2026-01-01","to":"2026-02-01"}}`,
		// Twelve characters, not twelve bytes.
		`{"workflow":"ação-ação-aç"}`,
	} {
		if err := triggerSchema().Validate(json.RawMessage(args)); err != nil {
			t.Errorf("%s: %v", args, err)
		}
	}
}

// EVERY REFUSAL NAMES THE ARGUMENT AND SAYS WHAT IT MUST BE: the agent reads
// the message and sends the call again, right.
func TestSchemaRefusesNamingTheArgument(t *testing.T) {
	for args, want := range map[string]string{
		`{}`:                                                 "workflow is required",
		`{"workflow":7}`:                                     "workflow must be a string",
		`{"workflow":"a-very-long-slug"}`:                    "workflow must be at most 12 characters",
		`{"workflow":"b","status":"running"}`:                "status must be one of success, failed",
		`{"workflow":"b","limit":"ten"}`:                     "limit must be an integer",
		`{"workflow":"b","limit":2.5}`:                       "limit must be an integer",
		`{"workflow":"b","limit":0}`:                         "limit must be at least 1",
		`{"workflow":"b","limit":101}`:                       "limit must be at most 100",
		`{"workflow":"b","limit":1e400}`:                     "limit must be an integer",
		`{"workflow":"b","ratio":"half"}`:                    "ratio must be a number",
		`{"workflow":"b","ratio":1.5}`:                       "ratio must be at most 1",
		`{"workflow":"b","dry_run":"yes"}`:                   "dry_run must be true or false",
		`{"workflow":"b","tags":"a"}`:                        "tags must be an array",
		`{"workflow":"b","tags":["a","b","c"]}`:              "tags must have at most 2 items",
		`{"workflow":"b","tags":["a",3]}`:                    "tags[1] must be a string",
		`{"workflow":"b","tags":["toolong"]}`:                "tags[0] must be at most 5 characters",
		`{"workflow":"b","params":[]}`:                       "params must be an object",
		`{"workflow":"b","window":{}}`:                       "window.from is required",
		`{"workflow":"b","window":{"from":1}}`:               "window.from must be a string",
		`{"workflow":"b","window":{"from":"x","until":"y"}}`: "window.until is not an argument of this tool",
		// A filter the agent invented must not look applied.
		`{"workflow":"b","project":"x"}`: "project is not an argument of this tool",
		`{"workflow":null}`:              "workflow must be a string",
		`[1]`:                            "arguments must be an object",
		`{"workflow":`:                   "arguments must be JSON",
	} {
		err := triggerSchema().Validate(json.RawMessage(args))
		var bad *mcp.ArgsError
		if !errors.As(err, &bad) {
			t.Errorf("%s: err = %v; want an ArgsError", args, err)
			continue
		}
		if bad.Msg != want {
			t.Errorf("%s: %q; want %q", args, bad.Msg, want)
		}
	}
}
