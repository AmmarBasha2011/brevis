package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
)

// maxParsedSchema and maxParsedDepth bound a schema that arrives as data.
const (
	maxParsedSchema = 16 << 10
	maxParsedDepth  = 8
)

// ParseSchema reads a JSON Schema that came as DATA (a stream's
// `mcp.input_schema`, written by whoever owns the gateway) into the subset
// this package enforces. A keyword it does not check is refused rather than
// dropped: a tool must not show a rule nobody applies.
//
// An object is closed unless it says `additionalProperties: true`, which is
// this package's rule and not JSON Schema's default; the tool's listed
// schema says so explicitly, so the agent is told what is enforced.
func ParseSchema(raw []byte) (*Schema, error) {
	if len(raw) > maxParsedSchema {
		return nil, fmt.Errorf("the schema is %d bytes; at most %d", len(raw), maxParsedSchema)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("the schema is not a JSON object")
	}
	s, err := parseSchema("", doc, 1)
	if err != nil {
		return nil, err
	}
	if err := s.check(""); err != nil {
		return nil, err
	}
	return s, nil
}

func parseSchema(path string, doc map[string]any, depth int) (*Schema, error) {
	if depth > maxParsedDepth {
		return nil, fmt.Errorf("%s: nested deeper than %d levels", path, maxParsedDepth)
	}
	s := &Schema{}
	keys := make([]string, 0, len(doc))
	for k := range doc {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		v, at := doc[key], join(path, key)
		var ok bool
		switch key {
		case "type":
			s.Type, ok = v.(string)
		case "description":
			s.Description, ok = v.(string)
		case "additionalProperties":
			s.Open, ok = v.(bool)
		case "properties":
			props, isMap := v.(map[string]any)
			if ok = isMap; !ok {
				break
			}
			s.Properties = map[string]*Schema{}
			for name, p := range props {
				sub, isMap := p.(map[string]any)
				if !isMap {
					return nil, fmt.Errorf("%s.%s: not a schema", at, name)
				}
				parsed, err := parseSchema(join(at, name), sub, depth+1)
				if err != nil {
					return nil, err
				}
				s.Properties[name] = parsed
			}
		case "required", "enum":
			list, isList := v.([]any)
			if ok = isList; !ok {
				break
			}
			texts := make([]string, 0, len(list))
			for _, e := range list {
				text, isText := e.(string)
				if !isText {
					return nil, fmt.Errorf("%s: a list of strings", at)
				}
				texts = append(texts, text)
			}
			if key == "required" {
				s.Required = texts
			} else {
				s.Enum = texts
			}
		case "items":
			sub, isMap := v.(map[string]any)
			if ok = isMap; !ok {
				break
			}
			parsed, err := parseSchema(at, sub, depth+1)
			if err != nil {
				return nil, err
			}
			s.Items = parsed
		case "maxItems", "maxLength":
			n, isNumber := v.(json.Number)
			count, err := n.Int64()
			if ok = isNumber && err == nil && count > 0 && count < 1<<31; !ok {
				break
			}
			if key == "maxItems" {
				s.MaxItems = int(count)
			} else {
				s.MaxLength = int(count)
			}
		case "minimum", "maximum":
			n, isNumber := v.(json.Number)
			f, err := n.Float64()
			if ok = isNumber && err == nil; !ok {
				break
			}
			if key == "minimum" {
				s.Minimum = &f
			} else {
				s.Maximum = &f
			}
		default:
			return nil, fmt.Errorf("%s: a keyword this engine does not check", at)
		}
		if !ok {
			return nil, fmt.Errorf("%s: not what that keyword takes", at)
		}
	}
	return s, nil
}
