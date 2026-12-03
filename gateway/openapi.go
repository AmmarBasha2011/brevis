package gateway

import (
	"encoding/json"
	"net/http"
)

// openAPI is the gateway's streams as an OpenAPI 3.1 document, built from the
// config it runs: a client generated from it calls the paths that exist today.
//
// The event's own shape is the customer's, so a body is any object; what the
// gateway itself requires of it -- the identity fields -- is said, unless a
// hook runs first and may be the one that adds them.
func openAPI(cfg *Config) map[string]any {
	paths := map[string]any{}
	for _, st := range cfg.Streams {
		event := map[string]any{"type": "object", "additionalProperties": true}
		if st.Hook == "" {
			event["required"] = []string{st.Identity.SourceKey, st.Identity.RecordTS}
		}
		body := event
		media := "application/json"
		switch st.Format {
		case "array":
			body = map[string]any{"type": "array", "items": event}
		case "ndjson":
			media = "application/x-ndjson"
		}
		paths[st.Path] = map[string]any{"post": map[string]any{
			"operationId": st.Name,
			"summary":     "Send events to the " + st.Name + " stream",
			"description": "Format: " + st.Format + ". A retry of the same body is the same record: " +
				"the ingestion_id is a function of the event.",
			"requestBody": map[string]any{"required": true,
				"content": map[string]any{media: map[string]any{"schema": body}}},
			"responses": map[string]any{
				"202": map[string]any{"description": "Accepted",
					"content": map[string]any{"application/json": map[string]any{"schema": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"accepted": map[string]any{"type": "integer"},
							"rejected": map[string]any{"type": []string{"array", "null"}, "items": map[string]any{"type": "string"}},
							"archived": map[string]any{"type": "integer"},
						},
					}}}},
				"400": map[string]any{"description": "The body cannot be read in this stream's format"},
				"401": map[string]any{"description": "Missing or unknown token"},
				"413": map[string]any{"description": "The body is too large"},
				"503": map[string]any{"description": "The buffer is full; send the same body again"},
			},
		}}
	}
	title := cfg.Name
	if title == "" {
		title = "gateway"
	}
	doc := map[string]any{
		"openapi": "3.1.0",
		// The file carries no version of its own; a client regenerates from the live document.
		"info":  map[string]any{"title": title, "version": "1"},
		"paths": paths,
		"components": map[string]any{"securitySchemes": map[string]any{
			"bearer": map[string]any{"type": "http", "scheme": "bearer"}}},
		"security": []map[string]any{{"bearer": []string{}}},
	}
	if cfg.PublicURL != "" {
		doc["servers"] = []map[string]any{{"url": cfg.PublicURL}}
	}
	return doc
}

func serveOpenAPI(cfg *Config) http.HandlerFunc {
	doc, _ := json.Marshal(openAPI(cfg)) // maps of strings: cannot fail
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(doc)
	}
}
