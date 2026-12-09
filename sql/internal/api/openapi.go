package api

import (
	"encoding/json"
	"net/http"
	"strconv"
)

// openAPI is the file's endpoints as an OpenAPI 3.1 document, built from the
// config the API runs. Like the manifest, it holds NO SQL TEXT: what a caller
// sends and what comes back, never how it is read.
func openAPI(cfg *Config) map[string]any {
	refusal := map[string]any{"description": "Refused",
		"content": map[string]any{"application/json": map[string]any{"schema": map[string]any{"$ref": "#/components/schemas/Error"}}}}
	paths := map[string]any{}
	for _, e := range cfg.Endpoints {
		params := []map[string]any{}
		for _, name := range sortedNames(e.Params) {
			p := e.Params[name]
			params = append(params, map[string]any{"name": name, "in": "query",
				"required": p.Required, "schema": paramSchema(p)})
			if p.Type == typePeriod {
				// Both, or neither and the period: explicit dates win.
				for _, d := range []string{startDate, endDate} {
					params = append(params, map[string]any{"name": d, "in": "query",
						"description": "Sent with " + map[string]string{startDate: endDate, endDate: startDate}[d] + ", it overrides " + name,
						"schema":      map[string]any{"type": "string", "format": "date"}})
				}
			}
		}
		paths[e.Path] = map[string]any{"get": map[string]any{
			"operationId": e.Name,
			"summary":     "Read the " + e.Name + " endpoint",
			"parameters":  params,
			"responses": map[string]any{
				"200": map[string]any{"description": "The rows",
					"content": map[string]any{"application/json": map[string]any{"schema": map[string]any{"$ref": "#/components/schemas/Rows"}}}},
				"400": refusal, "401": refusal, "429": refusal, "500": refusal,
			},
		}}
	}
	doc := map[string]any{
		"openapi": "3.1.0",
		// The file carries no version of its own; a client regenerates from the live document.
		"info":  map[string]any{"title": cfg.Name, "version": "1"},
		"paths": paths,
		"components": map[string]any{
			"securitySchemes": map[string]any{"bearer": map[string]any{"type": "http", "scheme": "bearer"}},
			"schemas": map[string]any{
				"Error": map[string]any{"type": "object", "required": []string{"error"},
					"properties": map[string]any{"error": map[string]any{"type": "string"}}},
				"Rows": map[string]any{"type": "object", "required": []string{"data", "truncated", "meta"},
					"properties": map[string]any{
						"data":      map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
						"truncated": map[string]any{"type": "boolean"},
						"meta": map[string]any{"type": "object", "properties": map[string]any{
							"endpoint":     map[string]any{"type": "string"},
							"rows":         map[string]any{"type": "integer"},
							"generated_at": map[string]any{"type": "string", "format": "date-time"},
						}},
					}},
			},
		},
		"security": []map[string]any{{"bearer": []string{}}},
	}
	if cfg.PublicURL != "" {
		doc["servers"] = []map[string]any{{"url": cfg.PublicURL}}
	}
	return doc
}

// paramSchema is a parameter's declaration as a JSON Schema: the bounds the
// API enforces are the ones a generated client is told.
func paramSchema(p Param) map[string]any {
	s := map[string]any{}
	switch p.Type {
	case typeString:
		s["type"], s["maxLength"] = "string", p.MaxLen
	case typeInt:
		s["type"] = "integer"
		if p.Min != nil {
			s["minimum"] = *p.Min
		}
		if p.Max != nil {
			s["maximum"] = *p.Max
		}
	case typeDate:
		s["type"], s["format"] = "string", "date"
	case typeBool:
		s["type"] = "boolean"
	case typeEnum:
		s["type"], s["enum"] = "string", p.Values
	case typePeriod:
		s["type"], s["enum"] = "string", periods
	}
	if p.Description != "" {
		s["description"] = p.Description
	}
	if p.Default != nil {
		// Load already parsed the default as its type, so these cannot fail.
		s["default"] = *p.Default
		if n, err := strconv.ParseInt(*p.Default, 10, 64); err == nil && p.Type == typeInt {
			s["default"] = n
		} else if b, err := strconv.ParseBool(*p.Default); err == nil && p.Type == typeBool {
			s["default"] = b
		}
	}
	return s
}

func serveOpenAPI(cfg *Config) http.HandlerFunc {
	doc, _ := json.Marshal(openAPI(cfg)) // maps of plain values: cannot fail
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(doc)
	}
}
