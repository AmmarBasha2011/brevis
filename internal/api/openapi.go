package api

import (
	"context"
	_ "embed"
	"fmt"
	"net/http"
	"sort"
	"strconv"

	"gopkg.in/yaml.v3"

	"brevis.sh/brevis/internal/domain/catalog"
	"brevis.sh/brevis/internal/infrastructure/postgres"
	"brevis.sh/brevis/web/pages"
)

//go:embed openapi.yaml
var engineSpec []byte

// StreamsLister is every published gateway stream, for the OpenAPI document.
type StreamsLister interface {
	Streams(ctx context.Context) ([]postgres.PublishedStream, error)
}

// WithStreams puts the published gateway streams in /api/openapi.json.
func (u *UI) WithStreams(s StreamsLister) *UI {
	u.published = s
	return u
}

// apiOpenAPI is ONE document for everything Brevis serves: the engine's own
// routes, and every stream and endpoint as last published -- read per
// request, so a publish shows up without a restart of anything.
//
// A stream or endpoint goes to its own service's address (`servers` on the
// path, from its `public_url`); the engine proxies none of them. OpenAPI keeps
// one entry per path, so a path two services share is listed once and the
// others are named in x-brevis-conflicts.
func (u *UI) apiOpenAPI(w http.ResponseWriter, r *http.Request) {
	var doc map[string]any
	if err := yaml.Unmarshal(engineSpec, &doc); err != nil {
		apiError(w, http.StatusInternalServerError, codeUnavailable)
		return
	}
	paths := doc["paths"].(map[string]any)
	var conflicts []string
	add := func(path, owner string, item map[string]any) {
		if _, taken := paths[path]; taken {
			conflicts = append(conflicts, owner+" "+path)
			return
		}
		paths[path] = item
	}
	// A READ THAT FAILS LEAVES ITS PART OUT, said in x-brevis-partial, and
	// the rest is served: a generator or a docs page should not lose the
	// engine's routes because the streams could not be read this second.
	var partial []string
	if u.published != nil {
		streams, err := u.published.Streams(r.Context())
		if err != nil {
			u.log.Error("reading the streams for the OpenAPI document", "error", err)
			partial = append(partial, "streams")
		}
		for _, s := range streams {
			add(s.Path, "gateway "+s.Gateway, streamPathItem(s))
		}
	}
	if u.endpoints != nil {
		endpoints, err := u.endpoints.List(r.Context())
		if err != nil {
			u.log.Error("reading the endpoints for the OpenAPI document", "error", err)
			partial = append(partial, "endpoints")
		}
		for _, e := range endpoints {
			add(e.Path, "endpoints "+e.API, endpointPathItem(e))
		}
	}
	if len(conflicts) > 0 {
		doc["x-brevis-conflicts"] = conflicts
	}
	if len(partial) > 0 {
		doc["x-brevis-partial"] = partial
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, doc)
}

// servedAt is a path item's own servers and security: the service's address
// and the console-made token, never the engine's session.
func servedAt(item map[string]any, publicURL string) map[string]any {
	if publicURL != "" {
		item["servers"] = []map[string]any{{"url": publicURL}}
	}
	return item
}

var tokenSecurity = []map[string]any{{"token": []string{}}}

// streamPathItem is one stream's POST, from its published configuration.
// The body's shape is the customer's; what the gateway requires of it -- the
// identity fields -- is said unless a hook runs first and may add them.
func streamPathItem(s postgres.PublishedStream) map[string]any {
	field := map[string]any{}
	for _, f := range s.Fields {
		field[f.Path] = f.Value
	}
	format, _ := field["format"].(string)
	event := map[string]any{"type": "object", "additionalProperties": true}
	if hook, _ := field["hook"].(string); hook == "" {
		var required []string
		for _, k := range []string{"identity.source_key", "identity.record_ts"} {
			if v, _ := field[k].(string); v != "" {
				required = append(required, v)
			}
		}
		if required != nil {
			event["required"] = required
		}
	}
	body, media := event, "application/json"
	switch format {
	case "array":
		body = map[string]any{"type": "array", "items": event}
	case "ndjson":
		media = "application/x-ndjson"
	}
	name := s.Name
	if name == "" {
		name = s.Path
	}
	refusal := map[string]any{"description": "Refused (text/plain)"}
	return servedAt(map[string]any{"post": map[string]any{
		"tags":        []string{"gateway " + s.Gateway},
		"operationId": "stream_" + s.Gateway + "_" + name,
		"summary":     "Send events to the " + name + " stream",
		"description": fmt.Sprintf("Format: %s. A retry of the same body is the same record: the ingestion_id is a function of the event.", format),
		"security":    tokenSecurity,
		"requestBody": map[string]any{"required": true, "content": map[string]any{media: map[string]any{"schema": body}}},
		"responses": map[string]any{
			"202": map[string]any{"description": "Accepted", "content": map[string]any{"application/json": map[string]any{"schema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"accepted": map[string]any{"type": "integer"},
					"rejected": map[string]any{"type": []string{"array", "null"}, "items": map[string]any{"type": "string"}},
					"archived": map[string]any{"type": "integer"},
				},
			}}}},
			"400": refusal, "401": refusal, "413": refusal,
			"503": map[string]any{"description": "The buffer is full; send the same body again"},
		},
	}}, s.PublicURL)
}

// endpointPathItem is one endpoint's GET, each parameter with the bounds the
// API enforces.
func endpointPathItem(e postgres.PublishedEndpoint) map[string]any {
	params := []map[string]any{}
	ps := append([]catalog.EndpointParam(nil), e.Endpoint.Params...)
	sort.Slice(ps, func(i, j int) bool { return ps[i].Name < ps[j].Name })
	for _, p := range ps {
		params = append(params, map[string]any{"name": p.Name, "in": "query", "required": p.Required, "schema": paramSchema(p)})
		if p.Type == "period" {
			// Both, or neither and the period: explicit dates win.
			for _, d := range [][2]string{{"start_date", "end_date"}, {"end_date", "start_date"}} {
				params = append(params, map[string]any{"name": d[0], "in": "query",
					"description": "Sent with " + d[1] + ", it overrides " + p.Name,
					"schema":      map[string]any{"type": "string", "format": "date"}})
			}
		}
	}
	refusal := map[string]any{"description": "Refused", "content": map[string]any{"application/json": map[string]any{
		"schema": map[string]any{"$ref": "#/components/schemas/Error"}}}}
	return servedAt(map[string]any{"get": map[string]any{
		"tags":        []string{"endpoints " + e.API},
		"operationId": "endpoint_" + e.API + "_" + e.Name,
		"summary":     "Read the " + e.Name + " endpoint",
		"security":    tokenSecurity,
		"parameters":  params,
		"responses": map[string]any{
			"200": map[string]any{"description": "The rows", "content": map[string]any{"application/json": map[string]any{"schema": map[string]any{
				"type": "object", "required": []string{"data", "truncated", "meta"},
				"properties": map[string]any{
					"data":      map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
					"truncated": map[string]any{"type": "boolean"},
					"meta": map[string]any{"type": "object", "properties": map[string]any{
						"endpoint":     map[string]any{"type": "string"},
						"rows":         map[string]any{"type": "integer"},
						"generated_at": map[string]any{"type": "string", "format": "date-time"},
					}},
				},
			}}}},
			"400": refusal, "401": refusal, "429": refusal, "500": refusal,
		},
	}}, e.Manifest.PublicURL)
}

// paramSchema is a published parameter as a JSON Schema; brevis-sql-api's
// own document says the same (sql/internal/api/openapi.go).
func paramSchema(p catalog.EndpointParam) map[string]any {
	s := map[string]any{}
	switch p.Type {
	case "string":
		s["type"] = "string"
		if p.MaxLen > 0 {
			s["maxLength"] = p.MaxLen
		}
	case "int":
		s["type"] = "integer"
		if p.Min != nil {
			s["minimum"] = *p.Min
		}
		if p.Max != nil {
			s["maximum"] = *p.Max
		}
	case "date":
		s["type"], s["format"] = "string", "date"
	case "bool":
		s["type"] = "boolean"
	case "enum":
		s["type"], s["enum"] = "string", p.Values
	case "period":
		s["type"], s["enum"] = "string", pages.Periods
	default:
		s["type"] = "string"
	}
	if p.Default != nil {
		s["default"] = *p.Default
		if n, err := strconv.ParseInt(*p.Default, 10, 64); err == nil && p.Type == "int" {
			s["default"] = n
		} else if b, err := strconv.ParseBool(*p.Default); err == nil && p.Type == "bool" {
			s["default"] = b
		}
	}
	return s
}
