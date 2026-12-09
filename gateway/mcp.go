package gateway

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// StreamMCP marks a stream as a tool of the engine's MCP endpoint: an agent
// with the `ingest` scope sends events to it. The gateway itself serves no
// MCP and accepts nothing differently because of this block: it travels in
// the manifest `describe` prints, as the settings `mcp.description` and
// `mcp.input_schema`, and the engine posts to the stream as any producer
// does, with a key of this gateway.
//
// Opt-in per stream, because a tool that writes is a decision: a stream with
// no block is never a tool.
type StreamMCP struct {
	// Description is what the agent reads to decide when to send. Required.
	Description string `yaml:"description"`

	// InputSchema is the shape of ONE event, optional. The gateway does not
	// declare what it receives, so this is the only place the shape is
	// written; absent, the tool takes any object. It is told to the agent and
	// checked by the engine before the event leaves it. The gateway does not
	// check it: a producer that posts here directly is held to nothing new.
	InputSchema SchemaText `yaml:"input_schema"`
}

const (
	maxMCPDescription = 1024
	maxMCPSchema      = 16 << 10
	maxMCPSchemaDepth = 8
)

// SchemaText is a JSON Schema written as YAML and kept as compact JSON, the
// form it travels in: a manifest's setting is a string, a number, a bool or a
// list of them, so an object crosses as text.
type SchemaText string

// UnmarshalYAML reads the mapping, holds it to the subset the engine
// checks, and keeps it as JSON with its keys in order: the same schema is
// the same text, so a publish with nothing changed is no new version.
func (s *SchemaText) UnmarshalYAML(n *yaml.Node) error {
	var doc map[string]any
	if err := n.Decode(&doc); err != nil {
		return fmt.Errorf("`mcp.input_schema` is not a mapping")
	}
	if doc["type"] != "object" {
		return fmt.Errorf("`mcp.input_schema` describes one event, so its `type` is object")
	}
	if err := checkSchema("mcp.input_schema", doc, 1); err != nil {
		return err
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return fmt.Errorf("`mcp.input_schema` cannot be written as JSON: %w", err)
	}
	if len(raw) > maxMCPSchema {
		return fmt.Errorf("`mcp.input_schema` is %d bytes as JSON; at most %d", len(raw), maxMCPSchema)
	}
	*s = SchemaText(raw)
	return nil
}

var schemaTypes = map[string]bool{"string": true, "integer": true, "number": true, "boolean": true, "array": true, "object": true}

// checkSchema refuses what the engine would not enforce. A keyword it does
// not check (pattern, oneOf, $ref, format) accepted here would be a rule the
// author believes in and nobody applies.
func checkSchema(where string, doc map[string]any, depth int) error {
	if depth > maxMCPSchemaDepth {
		return fmt.Errorf("`%s` nests deeper than %d levels", where, maxMCPSchemaDepth)
	}
	kind, _ := doc["type"].(string)
	if !schemaTypes[kind] {
		return fmt.Errorf("`%s.type` is %v (use string, integer, number, boolean, array or object)", where, doc["type"])
	}
	keys := make([]string, 0, len(doc))
	for k := range doc {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		v, at := doc[key], where+"."+key
		ok := true
		switch key {
		case "type":
		case "description":
			text, isText := v.(string)
			ok = isText && utf8.RuneCountInString(text) <= maxMCPDescription && !hasControl(text)
		case "properties":
			props, isMap := v.(map[string]any)
			if ok = isMap && kind == "object"; !ok {
				break
			}
			for name, p := range props {
				sub, isMap := p.(map[string]any)
				if !isMap {
					return fmt.Errorf("`%s.%s` is not a schema", at, name)
				}
				if err := checkSchema(at+"."+name, sub, depth+1); err != nil {
					return err
				}
			}
		case "required":
			names, isList := v.([]any)
			if ok = isList && kind == "object"; !ok {
				break
			}
			props, _ := doc["properties"].(map[string]any)
			for _, n := range names {
				name, isText := n.(string)
				if _, declared := props[name]; !isText || !declared {
					return fmt.Errorf("`%s` names %v, which `properties` does not declare", at, n)
				}
			}
		case "additionalProperties":
			_, isBool := v.(bool)
			ok = isBool && kind == "object"
		case "enum":
			values, isList := v.([]any)
			if ok = isList && kind == "string" && len(values) > 0; !ok {
				break
			}
			for _, e := range values {
				if _, isText := e.(string); !isText {
					return fmt.Errorf("`%s` lists %v; an enum is of strings", at, e)
				}
			}
		case "items":
			sub, isMap := v.(map[string]any)
			if ok = isMap && kind == "array"; !ok {
				break
			}
			if err := checkSchema(at, sub, depth+1); err != nil {
				return err
			}
		case "maxItems":
			ok = kind == "array" && isCount(v)
		case "maxLength":
			ok = kind == "string" && isCount(v)
		case "minimum", "maximum":
			ok = (kind == "integer" || kind == "number") && isNumber(v)
		default:
			return fmt.Errorf("`%s` is not checked by the engine, so it is not accepted "+
				"(type, description, properties, required, additionalProperties, enum, items, maxItems, maxLength, minimum, maximum)", at)
		}
		if !ok {
			return fmt.Errorf("`%s` does not fit a schema of type %s", at, kind)
		}
	}
	if kind == "array" && doc["items"] == nil {
		return fmt.Errorf("`%s` is an array with no `items`", where)
	}
	return nil
}

func isNumber(v any) bool {
	switch v.(type) {
	case int, int64, uint64, float64:
		return true
	}
	return false
}

func isCount(v any) bool {
	switch n := v.(type) {
	case int:
		return n > 0
	case int64:
		return n > 0
	case uint64:
		return n > 0
	}
	return false
}

func hasControl(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' })
}

// check holds the block to what an agent can be told.
func (m *StreamMCP) check() error {
	m.Description = strings.TrimSpace(m.Description)
	switch n := utf8.RuneCountInString(m.Description); {
	case n == 0:
		return fmt.Errorf("`mcp` needs a `description`: it is what an agent reads to decide when to send an event")
	case n > maxMCPDescription:
		return fmt.Errorf("`mcp.description` is %d characters; at most %d", n, maxMCPDescription)
	case hasControl(m.Description):
		return fmt.Errorf("`mcp.description` carries a control character")
	}
	return nil
}
