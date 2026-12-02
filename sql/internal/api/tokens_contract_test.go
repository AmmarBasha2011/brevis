package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// contractDir is the goldens the engine tests its own side against: this
// module cannot import the engine, so the file is the contract. A file read,
// not an import.
var contractDir = filepath.Join("..", "..", "..", "testdata", "contracts", "internal-tokens")

func golden(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(contractDir, name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func jsonKeys(t *testing.T, raw []byte) []string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// THE SERVICE SPEAKS THE ENGINE'S CONTRACT: it sends exactly the request
// golden's keys, takes the engine's reply golden, and the golden's secret then
// authenticates under the golden's id.
func TestTheSyncSpeaksTheContractGoldens(t *testing.T) {
	reply := golden(t, "reply-endpoints.json")
	var mu sync.Mutex
	var sent []byte
	eng := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		sent = body
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(reply)
	}))
	t.Cleanup(eng.Close)
	s := consoleServer(t, eng.URL, "")
	syncOnce(t, s)

	mu.Lock()
	got, want := jsonKeys(t, sent), jsonKeys(t, golden(t, "request-endpoints.json"))
	mu.Unlock()
	if !slices.Equal(got, want) {
		t.Errorf("sent keys %v; the engine's golden has %v", got, want)
	}
	if rec := withKey(s, "/v1/clicks", "brv_contract_endpoints"); rec.Code != http.StatusOK {
		t.Fatalf("the golden's secret = %d", rec.Code)
	}
	if out := metricsText(s); !strings.Contains(out, `brevis_token_requests_total{token="tok_ContractEndp0001",outcome="ok"} 1`) {
		t.Errorf("not counted under the golden's id:\n%s", out)
	}
}
