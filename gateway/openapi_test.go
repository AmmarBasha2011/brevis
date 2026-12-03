package gateway_test

import (
	"encoding/json"
	"net/http"
	"testing"
)

// The document is the running config's streams, behind the same guard as the
// streams themselves: open, it would list the paths the guard keeps unknown.
func TestOpenAPIListsTheStreamsBehindTheGuard(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GW_KEYS", "k")
	ts := servingAuthed(t, dir)
	defer ts.Close()

	get := func(header string) *http.Response {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/openapi.json", nil) //nolint:noctx
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}
	if resp := get(""); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("without a token: %d, want 401", resp.StatusCode)
	}
	resp := get("Bearer k")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("with a token: %d, want 200", resp.StatusCode)
	}
	var doc struct {
		OpenAPI string `json:"openapi"`
		Servers []struct {
			URL string `json:"url"`
		} `json:"servers"`
		Paths map[string]struct {
			Post struct {
				OperationID string `json:"operationId"`
				RequestBody struct {
					Content map[string]struct {
						Schema struct {
							Required []string `json:"required"`
						} `json:"schema"`
					} `json:"content"`
				} `json:"requestBody"`
			} `json:"post"`
		} `json:"paths"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		t.Fatal(err)
	}
	op := doc.Paths["/v1/clicks"].Post
	req := op.RequestBody.Content["application/json"].Schema.Required
	if len(doc.Servers) != 1 || doc.Servers[0].URL != "https://ingest.example.com" {
		t.Errorf("servers: %+v, want the public_url", doc.Servers)
	}
	if doc.OpenAPI != "3.1.0" || op.OperationID != "clicks" || len(req) != 2 || req[0] != "event_id" || req[1] != "occurred_at" {
		t.Errorf("got %+v", doc)
	}
}
