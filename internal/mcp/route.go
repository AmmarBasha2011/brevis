package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// placeholder is {name} or {name...} in a route's path.
var placeholder = regexp.MustCompile(`\{(\w+)(\.\.\.)?\}`)

// Pattern is the route as the engine's mux registers it: "GET /api/runs/{id}".
func (rt Route) Pattern() string { return rt.Method + " " + rt.Path }

// check holds a route to the schema of its tool: every argument goes to
// exactly one place, and the path is filled only by arguments that are
// always there. An argument bound nowhere would be accepted and dropped,
// which an agent would read as applied.
func (rt Route) check(in *Schema) error {
	if rt.Method != http.MethodGet && rt.Method != http.MethodPost {
		return fmt.Errorf("route: the method is GET or POST, not %q", rt.Method)
	}
	if !strings.HasPrefix(rt.Path, "/") {
		return fmt.Errorf("route: the path %q must start with /", rt.Path)
	}
	if rt.Method == http.MethodGet && len(rt.Body) > 0 {
		return fmt.Errorf("route: a GET has no body")
	}
	for name := range rt.Set {
		if _, also := in.Properties[name]; also {
			return fmt.Errorf("route: %q is set by the tool and cannot be an argument too", name)
		}
	}
	if len(rt.Set) > 0 && (rt.Method != http.MethodPost || rt.BodyUnder != "") {
		return fmt.Errorf("route: only a POST with a plain body has fields the tool sets")
	}
	bound := map[string]int{}
	for _, m := range placeholder.FindAllStringSubmatch(rt.Path, -1) {
		name := m[1]
		if _, fixed := rt.Fixed[name]; fixed {
			// The tool's, not the caller's: an argument of the same name
			// (an endpoint's parameter called `name`) is another thing, and
			// is held to the rule below like any other.
			continue
		}
		p, ok := in.Properties[name]
		switch {
		case !ok:
			return fmt.Errorf("route: {%s} is not an argument", name)
		case p.Type != "string" && p.Type != "integer":
			return fmt.Errorf("route: {%s} must be a string or an integer", name)
		case !contains(in.Required, name):
			return fmt.Errorf("route: {%s} must be required", name)
		}
		bound[name]++
	}
	for _, name := range rt.Query {
		p, ok := in.Properties[name]
		if !ok {
			return fmt.Errorf("route: query %q is not an argument", name)
		}
		if p.Type == "object" || (p.Type == "array" && (p.Items.Type == "object" || p.Items.Type == "array")) {
			return fmt.Errorf("route: query %q must be a value or a list of values", name)
		}
		bound[name]++
	}
	for _, name := range rt.Body {
		if _, ok := in.Properties[name]; !ok {
			return fmt.Errorf("route: body %q is not an argument", name)
		}
		bound[name]++
	}
	for _, name := range rt.Local {
		if _, ok := in.Properties[name]; !ok {
			return fmt.Errorf("route: local %q is not an argument", name)
		}
		bound[name]++
	}
	for name := range rt.Rename {
		if !contains(rt.Query, name) && !contains(rt.Body, name) {
			return fmt.Errorf("route: rename %q is not a query or a body argument", name)
		}
	}
	for name := range in.Properties {
		if bound[name] != 1 {
			return fmt.Errorf("route: the argument %q must go to exactly one of the path, the query and the body", name)
		}
	}
	return nil
}

// Request is the route's request for args, which already passed the schema.
// An argument that cannot be a path segment is an *ArgsError.
//
// A PATH ARGUMENT NEVER CHANGES THE ROUTE: it is escaped whole, so a slash in
// it is a character of the value, and "." and ".." are refused instead of
// being left for a router to resolve.
func (rt Route) Request(ctx context.Context, args json.RawMessage) (*http.Request, error) {
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.UseNumber()
	var in map[string]any
	if err := dec.Decode(&in); err != nil {
		return nil, InvalidArgs("arguments must be an object")
	}
	var bad error
	path := placeholder.ReplaceAllStringFunc(rt.Path, func(ph string) string {
		m := placeholder.FindStringSubmatch(ph)
		name, rest := m[1], m[2] != ""
		value, fixed := rt.Fixed[name]
		if !fixed {
			value = scalar(in[name])
		}
		segments := []string{value}
		if rest {
			// A path is written with its leading slash ("/v1/orders"); the
			// route's own slash is already there.
			segments = strings.Split(strings.TrimPrefix(value, "/"), "/")
		}
		for i, s := range segments {
			if s == "" || s == "." || s == ".." {
				bad = InvalidArgs(name + " is not a valid path value")
				return ""
			}
			segments[i] = url.PathEscape(s)
		}
		return strings.Join(segments, "/")
	})
	if bad != nil {
		return nil, bad
	}
	query := url.Values{}
	for _, name := range rt.Query {
		switch v := in[name].(type) {
		case nil:
		case []any:
			for _, item := range v {
				query.Add(rt.wire(name), scalar(item))
			}
		default:
			query.Set(rt.wire(name), scalar(v))
		}
	}
	target := path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	var body []byte
	if rt.Method == http.MethodPost {
		fields := map[string]any{}
		for _, name := range rt.Body {
			if v, ok := in[name]; ok {
				fields[rt.wire(name)] = v
			}
		}
		if rt.BodyUnder != "" {
			texts := map[string]string{}
			for name, v := range fields {
				texts[name] = scalar(v)
			}
			body, _ = json.Marshal(map[string]any{rt.BodyUnder: texts})
		} else {
			for name, v := range rt.Set {
				fields[name] = v
			}
			body, _ = json.Marshal(fields)
		}
	}
	req, err := http.NewRequestWithContext(ctx, rt.Method, target, bytes.NewReader(body))
	if err != nil {
		return nil, InvalidArgs("the arguments do not make a request")
	}
	req.Header.Set("Accept", "application/json")
	if rt.Method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

// wire is the argument's name as the route reads it.
func (rt Route) wire(name string) string {
	if as, ok := rt.Rename[name]; ok {
		return as
	}
	return name
}

// Probe is a request that reaches the route with made-up path values, for
// asking a mux whether the route is registered.
func (rt Route) Probe() *http.Request {
	path := placeholder.ReplaceAllString(rt.Path, "x")
	req, _ := http.NewRequest(rt.Method, path, nil)
	return req
}

// scalar is a JSON value as a path segment or a query value.
func scalar(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	case bool:
		if x {
			return "true"
		}
		return "false"
	}
	return ""
}
