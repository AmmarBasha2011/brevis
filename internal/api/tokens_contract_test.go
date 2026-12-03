package api_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"brevis.sh/brevis/internal/api"
	"brevis.sh/brevis/internal/auth"
	"brevis.sh/brevis/internal/branding"
	"brevis.sh/brevis/internal/infrastructure/postgres"
)

// contractDir holds the goldens the engine, the gateway and brevis-sql-api
// share: the three are separate modules that cannot import one another, so a
// renamed JSON key would pass each module's tests and break production. Each
// side tests itself against these files instead.
var contractDir = filepath.Join("..", "..", "testdata", "contracts", "internal-tokens")

var (
	contractID   = regexp.MustCompile(`^tok_[0-9A-Za-z]{16}$`)
	contractHash = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func readGolden(t *testing.T, name string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(contractDir, name))
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return out
}

func keysOf(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// THE ENGINE ANSWERS THE SHAPE THE SERVICES PARSE: a token made through the
// console's own handler, fetched with each service's request golden, comes
// back with the reply golden's keys and value shapes.
func TestTheSyncReplyMatchesTheContractGoldens(t *testing.T) {
	url := os.Getenv("BREVIS_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set BREVIS_TEST_DATABASE_URL to run the token contract test (make up)")
	}
	ctx := context.Background()
	pool, err := postgres.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	// The token tables AND NOTHING ELSE: the test database is shared.
	if _, err := pool.Exec(ctx, `TRUNCATE api_tokens, api_token_syncs`); err != nil {
		t.Fatal(err)
	}
	ui := api.NewUI(nil, nil, nil, nil, nil, nil, branding.Default(), slog.New(slog.DiscardHandler)).
		WithTokens(postgres.NewAPITokenRepo(pool)).WithInternalToken(internalToken)
	mux := http.NewServeMux()
	ui.Registrar(mux)

	for _, c := range []struct{ kind, tenant string }{{"gateway", ""}, {"endpoints", "acme"}} {
		t.Run(c.kind, func(t *testing.T) {
			request := readGolden(t, "request-"+c.kind+".json")
			reply := readGolden(t, "reply-"+c.kind+".json")
			owner, _ := request["owner"].(string)

			create, _ := json.Marshal(map[string]string{"name": "contract", "kind": c.kind, "owner": owner, "tenant": c.tenant})
			r := httptest.NewRequest("POST", "/api/tokens", strings.NewReader(string(create)))
			r.Header.Set("Content-Type", "application/json")
			r = r.WithContext(auth.IntoContext(r.Context(), "contract"))
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, r)
			if rec.Code != http.StatusCreated {
				t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
			}

			body, _ := json.Marshal(request)
			r = httptest.NewRequest("POST", "/api/internal/tokens", strings.NewReader(string(body)))
			r.Header.Set("Authorization", "Bearer "+api.SyncCredential(internalToken, c.kind, owner))
			rec = httptest.NewRecorder()
			mux.ServeHTTP(rec, r)
			if rec.Code != http.StatusOK {
				t.Fatalf("sync = %d %s", rec.Code, rec.Body.String())
			}
			var got map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}

			if g, w := keysOf(got), keysOf(reply); !slices.Equal(g, w) {
				t.Errorf("reply keys = %v, golden = %v", g, w)
			}
			for name, m := range map[string]map[string]any{"engine": got, "golden": reply} {
				if v, _ := m["version"].(string); !contractHash.MatchString(v) {
					t.Errorf("%s version %q is not a hex digest", name, v)
				}
				toks, _ := m["tokens"].([]any)
				if len(toks) != 1 {
					t.Fatalf("%s tokens = %v; want one", name, m["tokens"])
				}
				tok, _ := toks[0].(map[string]any)
				if g, w := keysOf(tok), keysOf(reply["tokens"].([]any)[0].(map[string]any)); !slices.Equal(g, w) {
					t.Errorf("%s token keys = %v, golden = %v", name, g, w)
				}
				id, _ := tok["id"].(string)
				hash, _ := tok["hash"].(string)
				tenant, isString := tok["tenant"].(string)
				if !contractID.MatchString(id) || !contractHash.MatchString(hash) || !isString || tenant != c.tenant {
					t.Errorf("%s token = %v; want a tok_ id, 64 lowercase hex and tenant %q", name, tok, c.tenant)
				}
			}
		})
	}
}
