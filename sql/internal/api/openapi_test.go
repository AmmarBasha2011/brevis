package api

import (
	"encoding/json"
	"net/http"
	"testing"
)

// The document needs a key like every endpoint it lists, and says each
// parameter with the bounds the API enforces, typed as JSON Schema.
func TestOpenAPIDescribesTheEndpointsBehindTheGuard(t *testing.T) {
	key := "a-key-long-enough-0123456789abcdef"
	s, err := guarded(t, &warehouse{cols: []string{"k"}}, hashOf(key)+"=acme")
	if err != nil {
		t.Fatal(err)
	}
	if rec := withKey(s, "/openapi.json", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("without a key: %d, want 401", rec.Code)
	}
	rec := withKey(s, "/openapi.json", key)
	if rec.Code != http.StatusOK {
		t.Fatalf("with a key: %d, want 200", rec.Code)
	}
	var doc struct {
		OpenAPI string `json:"openapi"`
		Paths   map[string]struct {
			Get struct {
				OperationID string `json:"operationId"`
			} `json:"get"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.OpenAPI != "3.1.0" || doc.Paths["/v1/clicks"].Get.OperationID != "clicks" {
		t.Errorf("got %s", rec.Body)
	}
}

func TestParamSchemaKeepsTheDeclaredBounds(t *testing.T) {
	one, ten, seven := int64(1), int64(10), "7"
	got, _ := json.Marshal(paramSchema(Param{Type: typeInt, Min: &one, Max: &ten, Default: &seven}))
	if want := `{"default":7,"maximum":10,"minimum":1,"type":"integer"}`; string(got) != want {
		t.Errorf("int: %s, want %s", got, want)
	}
	got, _ = json.Marshal(paramSchema(Param{Type: typePeriod}))
	if want := `{"enum":["today","yesterday","last_7_days","last_30_days","last_week","last_month","month_to_date"],"type":"string"}`; string(got) != want {
		t.Errorf("period: %s, want %s", got, want)
	}
}

// The engine's single document reads the API's address from the manifest,
// and the API's own document puts it in `servers`.
func TestThePublicURLIsTheServer(t *testing.T) {
	cfg := &Config{Name: "metrics-api", PublicURL: "https://api.example.com"}
	got, _ := json.Marshal(openAPI(cfg)["servers"])
	if want := `[{"url":"https://api.example.com"}]`; string(got) != want {
		t.Errorf("servers: %s, want %s", got, want)
	}
}
