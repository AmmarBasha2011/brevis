package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"unicode/utf8"
)

// Schema is the part of JSON Schema a tool's input uses: enough to tell an
// agent what to send and to refuse what it should not have sent. What is not
// here (oneOf, pattern, $ref, formats) is not checked, so it is not offered.
//
// An object is CLOSED unless Open: an argument the schema does not name is
// refused, because an agent that invents a filter must learn that it was not
// applied, and not read an unfiltered answer as a filtered one.
type Schema struct {
	// Type is string, integer, number, boolean, array or object.
	Type        string
	Description string
	// Properties and Required are an object's; Open lets it carry any other key.
	Properties map[string]*Schema
	Required   []string
	Open       bool
	// Enum is the values a string may be.
	Enum []string
	// Items is what each element of an array is; MaxItems bounds it (0 is no bound).
	Items    *Schema
	MaxItems int
	// Minimum and Maximum bound an integer or a number.
	Minimum, Maximum *float64
	// MaxLength bounds a string, in characters (0 is no bound).
	MaxLength int
	// Format and Default are told to the caller and not enforced here: the
	// route behind the tool is what reads a date or applies a default.
	Format  string
	Default any
}

// Bound is a Minimum or a Maximum.
func Bound(v float64) *float64 { return &v }

// MarshalJSON writes the schema as JSON Schema.
func (s *Schema) MarshalJSON() ([]byte, error) {
	out := map[string]any{"type": s.Type}
	if s.Description != "" {
		out["description"] = s.Description
	}
	if s.Type == "object" {
		props := s.Properties
		if props == nil {
			props = map[string]*Schema{}
		}
		out["properties"] = props
		if len(s.Required) > 0 {
			out["required"] = s.Required
		}
		out["additionalProperties"] = s.Open
	}
	if len(s.Enum) > 0 {
		out["enum"] = s.Enum
	}
	if s.Items != nil {
		out["items"] = s.Items
	}
	if s.MaxItems > 0 {
		out["maxItems"] = s.MaxItems
	}
	if s.Minimum != nil {
		out["minimum"] = *s.Minimum
	}
	if s.Maximum != nil {
		out["maximum"] = *s.Maximum
	}
	if s.MaxLength > 0 {
		out["maxLength"] = s.MaxLength
	}
	if s.Format != "" {
		out["format"] = s.Format
	}
	if s.Default != nil {
		out["default"] = s.Default
	}
	return json.Marshal(out)
}

// check says whether the schema itself is one this package can honor, so a
// tool with a schema that validates nothing fails when it is registered.
func (s *Schema) check(path string) error {
	if s == nil {
		return fmt.Errorf("%s: no schema", path)
	}
	switch s.Type {
	case "string", "boolean":
	case "integer", "number":
		if s.Minimum != nil && s.Maximum != nil && *s.Minimum > *s.Maximum {
			return fmt.Errorf("%s: minimum is over maximum", path)
		}
	case "array":
		if s.Items == nil {
			return fmt.Errorf("%s: an array needs items", path)
		}
		return s.Items.check(path + "[]")
	case "object":
		for _, name := range s.Required {
			if _, ok := s.Properties[name]; !ok {
				return fmt.Errorf("%s: required %q is not a property", path, name)
			}
		}
		for name, p := range s.Properties {
			if err := p.check(join(path, name)); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("%s: unknown type %q", path, s.Type)
	}
	if len(s.Enum) > 0 && s.Type != "string" {
		return fmt.Errorf("%s: enum is for strings", path)
	}
	return nil
}

func join(path, name string) string {
	if path == "" {
		return name
	}
	return path + "." + name
}

// Validate checks args, a JSON value, against the schema. The error is an
// *ArgsError naming the argument and what is wrong with it: the agent reads
// it and sends the call again, right.
func (s *Schema) Validate(args json.RawMessage) error {
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return InvalidArgs("arguments must be JSON")
	}
	return s.validate("", v)
}

func (s *Schema) validate(path string, v any) error {
	bad := func(format string, a ...any) error {
		what := fmt.Sprintf(format, a...)
		if path == "" {
			return InvalidArgs("arguments " + what)
		}
		return InvalidArgs(path + " " + what)
	}
	switch s.Type {
	case "string":
		str, ok := v.(string)
		if !ok {
			return bad("must be a string")
		}
		if s.MaxLength > 0 && utf8.RuneCountInString(str) > s.MaxLength {
			return bad("must be at most %d characters", s.MaxLength)
		}
		if len(s.Enum) > 0 && !contains(s.Enum, str) {
			return bad("must be one of %s", strings.Join(s.Enum, ", "))
		}
	case "boolean":
		if _, ok := v.(bool); !ok {
			return bad("must be true or false")
		}
	case "integer", "number":
		n, ok := v.(json.Number)
		if !ok {
			return bad("must be %s", article(s.Type))
		}
		f, err := n.Float64()
		if err != nil || math.IsInf(f, 0) {
			return bad("must be %s", article(s.Type))
		}
		if s.Type == "integer" {
			if _, err := n.Int64(); err != nil {
				return bad("must be an integer")
			}
		}
		if s.Minimum != nil && f < *s.Minimum {
			return bad("must be at least %s", number(*s.Minimum))
		}
		if s.Maximum != nil && f > *s.Maximum {
			return bad("must be at most %s", number(*s.Maximum))
		}
	case "array":
		list, ok := v.([]any)
		if !ok {
			return bad("must be an array")
		}
		if s.MaxItems > 0 && len(list) > s.MaxItems {
			return bad("must have at most %d items", s.MaxItems)
		}
		for i, item := range list {
			if err := s.Items.validate(fmt.Sprintf("%s[%d]", path, i), item); err != nil {
				return err
			}
		}
	case "object":
		obj, ok := v.(map[string]any)
		if !ok {
			return bad("must be an object")
		}
		for _, name := range s.Required {
			if _, ok := obj[name]; !ok {
				return InvalidArgs(join(path, name) + " is required")
			}
		}
		// In name order, so the same mistake always reads the same.
		names := make([]string, 0, len(obj))
		for name := range obj {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			p, known := s.Properties[name]
			switch {
			case known:
				if err := p.validate(join(path, name), obj[name]); err != nil {
					return err
				}
			case !s.Open:
				return InvalidArgs(join(path, name) + " is not an argument of this tool")
			}
		}
	}
	return nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func article(typ string) string {
	if typ == "integer" {
		return "an integer"
	}
	return "a number"
}

func number(f float64) string {
	if f == math.Trunc(f) && math.Abs(f) < 1e15 {
		return fmt.Sprintf("%d", int64(f))
	}
	return fmt.Sprintf("%g", f)
}
