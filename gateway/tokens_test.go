package gateway_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"brevis.sh/brevis/gateway"
)

const internalSecret = "internal-bearer-0123456789abcdef"

const (
	consoleKey = "console-key-0123456789abcdef012345"
	envKey     = "env-key-0123456789abcdef0123456789"
	ingestBody = `{"event_id":"a","occurred_at":"2026-09-24T10:00:00Z"}`
)

// fakeEngine is the engine's /api/internal/tokens: one list, a version, and a
// record of what the service asked.
type fakeEngine struct {
	mu       sync.Mutex
	version  string
	tokens   []map[string]string
	down     bool
	redirect bool
	asked    []syncAsk
	srv      *httptest.Server

	// published is every manifest POSTed to /api/internal/publish, with its
	// bearer.
	published []publishAsk
}

type publishAsk struct {
	Body []byte
	Auth string
}

type syncAsk struct {
	Kind, Owner, Instance, Have string
	Used                        []string
	Auth                        string
}

func newFakeEngine(t *testing.T) *fakeEngine {
	t.Helper()
	e := &fakeEngine{version: "v1"}
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.down {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/api/internal/publish" {
			e.published = append(e.published, publishAsk{body, r.Header.Get("Authorization")})
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var ask syncAsk
		_ = json.Unmarshal(body, &ask)
		ask.Auth = r.Header.Get("Authorization")
		e.asked = append(e.asked, ask)
		if len(ask.Used) > 1000 { // the real engine's limit
			http.Error(w, "too many", http.StatusBadRequest)
			return
		}
		if e.redirect {
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
			return
		}
		if r.URL.Path != "/api/internal/tokens" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		out := map[string]any{"version": e.version}
		if ask.Have != e.version {
			out["tokens"] = e.tokens
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(e.srv.Close)
	return e
}

func (e *fakeEngine) set(version string, toks ...map[string]string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.version, e.tokens = version, toks
}

func (e *fakeEngine) setDown(d bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.down = d
}

func (e *fakeEngine) last() syncAsk {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.asked[len(e.asked)-1]
}

func (e *fakeEngine) calls() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.asked)
}

func hashOf(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

func tok(id, key, tenant string) map[string]string {
	return map[string]string{"id": id, "hash": hashOf(key), "tenant": tenant}
}

// consoleConfig is a gateway that asks engineURL for tokens, with envKeys as
// its own list ("" is none).
func consoleConfig(t *testing.T, engineURL, envKeys, name string) (*gateway.Config, error) {
	t.Helper()
	t.Setenv("TEST_INTERNAL_TOKEN", internalSecret)
	auth := "type: bearer, tokens_from: " + engineURL + ", token_from: TEST_INTERNAL_TOKEN"
	if envKeys != "" {
		t.Setenv("GW_KEYS", envKeys)
		auth += ", keys_from: GW_KEYS"
	}
	dir := t.TempDir()
	tpl := strings.Replace(authed, "name: g", "name: "+name, 1)
	tpl = strings.Replace(tpl, "{type: bearer, keys_from: GW_KEYS}", "{"+auth+"}", 1)
	path := t.TempDir() + "/g.yaml"
	if err := os.WriteFile(path, []byte(fmtConfig(tpl, dir)), 0o600); err != nil {
		t.Fatal(err)
	}
	return gateway.Load(path)
}

func consoleGateway(t *testing.T, engineURL, envKeys string) (*gateway.Server, *httptest.Server) {
	t.Helper()
	cfg, err := consoleConfig(t, engineURL, envKeys, "ingest-gw")
	if err != nil {
		t.Fatal(err)
	}
	srv, err := gateway.New(cfg, nil, everything()...)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	// An accepted event is still being delivered into the temp dir; wait for
	// it, as servingAuthed does, before the dir is removed.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Close(ctx)
	})
	return srv, ts
}

// call sends a request carrying key ("" is no header) and returns the status.
func call(t *testing.T, ts *httptest.Server, method, path, key string) int {
	t.Helper()
	req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(ingestBody)) //nolint:noctx
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

func expose(srv *gateway.Server) string {
	var b strings.Builder
	_ = srv.Metrics().Render(&b)
	return b.String()
}

func capturedLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &buf
}

func TestConsoleTokensAuthenticateAfterTheFirstSync(t *testing.T) {
	eng := newFakeEngine(t)
	eng.set("v1", tok("tok_1", consoleKey, ""))
	srv, ts := consoleGateway(t, eng.srv.URL, "")
	if got := call(t, ts, http.MethodPost, "/v1/clicks", consoleKey); got != http.StatusUnauthorized {
		t.Fatalf("before the first sync: %d", got)
	}
	srv.Prime(context.Background())
	if got := call(t, ts, http.MethodPost, "/v1/clicks", consoleKey); got != http.StatusAccepted {
		t.Fatalf("after the first sync: %d", got)
	}
	ask := eng.last()
	if ask.Kind != "gateway" || ask.Owner != "ingest-gw" || ask.Instance == "" ||
		ask.Auth != "Bearer "+internalSecret {
		t.Errorf("the sync asked %+v", ask)
	}
}

func TestEnvKeysKeepWorkingNextToConsoleTokens(t *testing.T) {
	eng := newFakeEngine(t)
	eng.set("v1", tok("tok_1", consoleKey, ""))
	srv, ts := consoleGateway(t, eng.srv.URL, envKey)
	srv.Prime(context.Background())
	for _, key := range []string{consoleKey, envKey} {
		if got := call(t, ts, http.MethodPost, "/v1/clicks", key); got != http.StatusAccepted {
			t.Errorf("%.8s: %d", key, got)
		}
	}
}

func TestAnUnreachableEngineKeepsTheLastList(t *testing.T) {
	eng := newFakeEngine(t)
	eng.set("v1", tok("tok_1", consoleKey, ""))
	srv, ts := consoleGateway(t, eng.srv.URL, "")
	srv.Prime(context.Background())
	eng.setDown(true)
	srv.Prime(context.Background())
	if got := call(t, ts, http.MethodPost, "/v1/clicks", consoleKey); got != http.StatusAccepted {
		t.Errorf("the last list was dropped: %d", got)
	}
	if !strings.Contains(expose(srv), "brevis_tokens_refresh_ok 0") {
		t.Errorf("the refresh gauge should say 0:\n%s", expose(srv))
	}
}

// The gateway is an open relay on somebody's topic the moment it says yes to
// a stranger, so console tokens must never read as "no auth".
func TestAGatewayWithOnlyConsoleTokensIsNeverOpen(t *testing.T) {
	eng := newFakeEngine(t)
	eng.setDown(true)
	srv, ts := consoleGateway(t, eng.srv.URL, "")
	srv.Prime(context.Background())
	for _, key := range []string{"", consoleKey} {
		if got := call(t, ts, http.MethodPost, "/v1/clicks", key); got != http.StatusUnauthorized {
			t.Errorf("key %q on ingest: %d", key, got)
		}
	}
	if got := call(t, ts, http.MethodGet, "/health", ""); got != http.StatusOK {
		t.Errorf("/health: %d", got)
	}
}

func TestStartingWithoutTheEngineAcceptsOnlyEnvKeys(t *testing.T) {
	eng := newFakeEngine(t)
	eng.setDown(true)
	srv, ts := consoleGateway(t, eng.srv.URL, envKey)
	srv.Prime(context.Background())
	if got := call(t, ts, http.MethodPost, "/v1/clicks", envKey); got != http.StatusAccepted {
		t.Errorf("env key: %d", got)
	}
	if got := call(t, ts, http.MethodPost, "/v1/clicks", consoleKey); got != http.StatusUnauthorized {
		t.Errorf("unknown key: %d", got)
	}
}

func TestARotatedTokenAcceptsBothSecretsUnderOneID(t *testing.T) {
	eng := newFakeEngine(t)
	eng.set("v1", tok("tok_1", "old-secret-0123456789abcdef012345", ""),
		tok("tok_1", "new-secret-0123456789abcdef012345", ""))
	srv, ts := consoleGateway(t, eng.srv.URL, "")
	srv.Prime(context.Background())
	for _, key := range []string{"old-secret-0123456789abcdef012345", "new-secret-0123456789abcdef012345"} {
		if got := call(t, ts, http.MethodPost, "/v1/clicks", key); got != http.StatusAccepted {
			t.Errorf("%.10s: %d", key, got)
		}
	}
	if out := expose(srv); strings.Count(out, `brevis_token_requests_total{token="tok_1",outcome="ok"} 2`) != 1 {
		t.Errorf("both secrets count under tok_1, got:\n%s", out)
	}
}

func TestAnEnvKeyThatTheEngineAlsoListsKeepsTheEnvID(t *testing.T) {
	eng := newFakeEngine(t)
	eng.set("v1", tok("tok_1", envKey, ""))
	srv, ts := consoleGateway(t, eng.srv.URL, envKey)
	srv.Prime(context.Background())
	call(t, ts, http.MethodPost, "/v1/clicks", envKey)
	if out := expose(srv); !strings.Contains(out, `brevis_token_requests_total{token="env",outcome="ok"} 1`) {
		t.Errorf("the environment wins a tie:\n%s", out)
	}
}

func TestUsedTokensAreReportedOnTheNextSync(t *testing.T) {
	eng := newFakeEngine(t)
	eng.set("v1", tok("tok_1", consoleKey, ""))
	srv, ts := consoleGateway(t, eng.srv.URL, envKey)
	srv.Prime(context.Background())
	call(t, ts, http.MethodPost, "/v1/clicks", consoleKey)
	call(t, ts, http.MethodPost, "/v1/clicks", envKey)
	eng.setDown(true)
	srv.Prime(context.Background())
	eng.setDown(false)
	srv.Prime(context.Background())
	if got := eng.last().Used; len(got) != 1 || got[0] != "tok_1" {
		t.Fatalf("used = %v (the env key has no id to report)", got)
	}
	srv.Prime(context.Background())
	if got := eng.last().Used; len(got) != 0 {
		t.Errorf("a 200 clears the set, used = %v", got)
	}
	if eng.last().Have != "v1" {
		t.Errorf("have = %q", eng.last().Have)
	}
}

func TestMoreThanAThousandUsedTokensAreReportedOverSeveralSyncs(t *testing.T) {
	eng := newFakeEngine(t)
	var toks []map[string]string
	keys := map[string]string{}
	for i := 0; i < 1500; i++ {
		id, key := fmt.Sprintf("tok_%d", i), fmt.Sprintf("bulk-key-%038d", i)
		toks, keys[id] = append(toks, tok(id, key, "")), key
	}
	eng.set("v1", toks...)
	srv, ts := consoleGateway(t, eng.srv.URL, "")
	srv.Prime(context.Background())
	for _, key := range keys {
		call(t, ts, http.MethodGet, "/nothing-here", key)
	}
	seen := map[string]bool{}
	for i := 0; i < 3; i++ {
		srv.Prime(context.Background())
		for _, id := range eng.last().Used {
			seen[id] = true
		}
	}
	if len(seen) != 1500 {
		t.Errorf("reported %d of 1500 ids over three syncs", len(seen))
	}
}

// ONE MALFORMED ENTRY IS SKIPPED, NOT THE LIST: the rest is in force (a revoke
// in it too), and the version is not taken, so the engine sends the list again
// and the console keeps this replica pending (it reports holding none). A tenant on a gateway token is
// one of the malformed cases.
func TestAMalformedEntryIsSkippedAndTheVersionIsNotTaken(t *testing.T) {
	eng := newFakeEngine(t)
	eng.set("v1", tok("tok_1", consoleKey, ""))
	srv, ts := consoleGateway(t, eng.srv.URL, "")
	srv.Prime(context.Background())
	other := "other-key-0123456789abcdef0123456"
	badKey := "bad-key-0123456789abcdef0123456789"
	for _, bad := range []map[string]string{
		{"id": "tok_2", "hash": "zz", "tenant": ""},
		{"id": strings.Repeat("i", 65), "hash": hashOf(badKey), "tenant": ""},
		{"id": "has space", "hash": hashOf(badKey), "tenant": ""},
		{"id": "tok_4", "hash": hashOf(badKey), "tenant": "acme"},
	} {
		// v2 revokes tok_1 and adds tok_3, next to one bad entry.
		eng.set("v2", tok("tok_3", other, ""), bad)
		srv.Prime(context.Background())
		if got := call(t, ts, http.MethodPost, "/v1/clicks", other); got != http.StatusAccepted {
			t.Errorf("%v: the good entry was not applied: %d", bad, got)
		}
		if got := call(t, ts, http.MethodPost, "/v1/clicks", consoleKey); got != http.StatusUnauthorized {
			t.Errorf("%v: the revoke next to a bad entry is not in force: %d", bad, got)
		}
		if got := call(t, ts, http.MethodPost, "/v1/clicks", badKey); got != http.StatusUnauthorized {
			t.Errorf("%v: the malformed entry authenticates: %d", bad, got)
		}
		srv.Prime(context.Background())
		if h := eng.last().Have; h != "" {
			t.Errorf("%v: the next sync says it holds %q; want none, the version is not taken", bad, h)
		}
	}
}

func TestARedirectIsNotFollowed(t *testing.T) {
	eng := newFakeEngine(t)
	eng.redirect = true
	srv, _ := consoleGateway(t, eng.srv.URL, "")
	logged := capturedLog(t)
	srv.Prime(context.Background())
	if !strings.Contains(logged.String(), "302") {
		t.Errorf("log = %q", logged)
	}
	if n := eng.calls(); n != 1 {
		t.Errorf("the engine was asked %d times; the bearer followed a redirect", n)
	}
}

func TestTheLogNeverHoldsTheBearerOrTheUserinfo(t *testing.T) {
	eng := newFakeEngine(t)
	eng.setDown(true)
	withInfo := strings.Replace(eng.srv.URL, "http://", "http://svc:hunter2pass@", 1)
	srv, _ := consoleGateway(t, withInfo, "")
	logged := capturedLog(t)
	srv.Prime(context.Background())
	srv.Prime(context.Background())
	eng.setDown(false)
	eng.set("v1")
	srv.Prime(context.Background())
	out := logged.String()
	if strings.Count(out, "failing") != 1 || !strings.Contains(out, "again") {
		t.Errorf("one line per state change expected:\n%s", out)
	}
	// And the unreachable case, where Go's own error carries the URL.
	srv2, _ := consoleGateway(t, "http://svc:hunter2pass@127.0.0.1:1", "")
	srv2.Prime(context.Background())
	out = logged.String()
	for _, secret := range []string{internalSecret, "hunter2pass", "svc:"} {
		if strings.Contains(out, secret) {
			t.Errorf("the log holds %q:\n%s", secret, out)
		}
	}
}

func TestAnUnknownKeyCountsOnlyAsUnknown(t *testing.T) {
	eng := newFakeEngine(t)
	eng.set("v1", tok("tok_1", consoleKey, ""))
	srv, ts := consoleGateway(t, eng.srv.URL, envKey)
	srv.Prime(context.Background())
	for _, guess := range []string{"guess-one", "guess-two", ""} {
		call(t, ts, http.MethodPost, "/v1/clicks", guess)
	}
	call(t, ts, http.MethodPost, "/v1/clicks", envKey)
	call(t, ts, http.MethodGet, "/health", "")
	out := expose(srv)
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, "brevis_token_") {
			continue
		}
		if i := strings.Index(line, `token="`); i >= 0 {
			v := line[i+7 : i+7+strings.Index(line[i+7:], `"`)]
			if v != "unknown" && v != "env" {
				t.Errorf("a token label value %q the caller did not earn: %s", v, line)
			}
		}
	}
	for _, want := range []string{
		`brevis_token_requests_total{token="unknown",outcome="refused"} 3`,
		`brevis_token_requests_total{token="env",outcome="ok"} 1`,
		`brevis_token_request_seconds_count{token="env"} 1`,
		"brevis_tokens_refresh_ok 1",
		"brevis_tokens_list_age_seconds",
		// The refusal the gateway always counted is still counted.
		`reason="unauthorized"} 3`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, `token="unknown",outcome="ok"`) {
		t.Errorf("/health is not a token request:\n%s", out)
	}
}

func TestAValidTokenWithTheWrongMethodIsCountedUnderItsID(t *testing.T) {
	eng := newFakeEngine(t)
	eng.set("v1", tok("tok_1", consoleKey, ""))
	srv, ts := consoleGateway(t, eng.srv.URL, "")
	srv.Prime(context.Background())
	if got := call(t, ts, http.MethodGet, "/v1/clicks", consoleKey); got != http.StatusMethodNotAllowed {
		t.Fatalf("status %d", got)
	}
	if out := expose(srv); !strings.Contains(out, `brevis_token_requests_total{token="tok_1",outcome="error"} 1`) {
		t.Errorf("405 not counted:\n%s", out)
	}
}

func TestWithoutTokensFromTheExpositionHasNoTokenFamilies(t *testing.T) {
	t.Setenv("GW_KEYS", "key-one")
	cfg, err := gateway.Load(writeConfig(t, fmtConfig(authed, t.TempDir())))
	if err != nil {
		t.Fatal(err)
	}
	srv, err := gateway.New(cfg, nil, everything()...)
	if err != nil {
		t.Fatal(err)
	}
	h := httptest.NewServer(srv.Handler())
	defer h.Close()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Close(ctx)
	}()
	call(t, h, http.MethodPost, "/v1/clicks", "key-one")
	if strings.Contains(expose(srv), "brevis_token") {
		t.Error("token families appeared without tokens_from")
	}
}

func writeConfig(t *testing.T, yaml string) string {
	t.Helper()
	path := t.TempDir() + "/g.yaml"
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestTokensFromIsCheckedAtLoad(t *testing.T) {
	cases := []struct {
		name, auth, want string
	}{
		{"the name is the owner, at most 128", "", "128"},
		{"a URL that is not http(s)", "type: bearer, tokens_from: engine:8080, token_from: X", "http(s)"},
		{"token_from is required", "type: bearer, tokens_from: http://e", "token_from"},
		{"tokens_from without a type is not an open door", "tokens_from: http://e, token_from: X", "type"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			tpl := strings.Replace(authed, "{type: bearer, keys_from: GW_KEYS}", "{"+c.auth+"}", 1)
			if c.auth == "" {
				tpl = strings.Replace(authed, "name: g", "name: "+strings.Repeat("n", 129), 1)
				tpl = strings.Replace(tpl, "{type: bearer, keys_from: GW_KEYS}",
					"{type: bearer, tokens_from: http://e, token_from: X}", 1)
			}
			_, err := gateway.Load(writeConfig(t, fmtConfig(tpl, dir)))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v, want it to mention %q", err, c.want)
			}
		})
	}

	// And keys_from is optional next to tokens_from.
	if _, err := consoleConfig(t, "http://engine:8080", "", strings.Repeat("n", 128)); err != nil {
		t.Errorf("a 128-character name with tokens_from only: %v", err)
	}
}

func TestTokensFromRequiresTheBearerVariable(t *testing.T) {
	eng := newFakeEngine(t)
	cfg, err := consoleConfig(t, eng.srv.URL, "", "ingest-gw")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_INTERNAL_TOKEN", "")
	if _, err := gateway.New(cfg, nil, everything()...); err == nil || !strings.Contains(err.Error(), "TEST_INTERNAL_TOKEN") {
		t.Errorf("err = %v", err)
	}
}

func TestPrimeReturnsAndStaysClosedWhenTheEngineIsDown(t *testing.T) {
	eng := newFakeEngine(t)
	eng.setDown(true)
	srv, ts := consoleGateway(t, eng.srv.URL, "")
	srv.Prime(context.Background())
	if got := call(t, ts, http.MethodPost, "/v1/clicks", consoleKey); got != http.StatusUnauthorized {
		t.Errorf("%d", got)
	}
	if srv.TokensFrom() == "" {
		t.Error("the banner needs to know console tokens are on")
	}
}

// A PARTIAL LIST MUST NOT LEAVE AN OLD VERSION TO MATCH: versions are content
// hashes, so once a token made in a partial list is revoked the engine's
// version can return to the one before it. The gateway must still fetch and
// apply that list, and the revoked token must be refused.
func TestAVersionThatReturnsAfterAPartialListStillRevokes(t *testing.T) {
	eng := newFakeEngine(t)
	second := "second-key-0123456789abcdef0123456"
	eng.set("v0", tok("tok_1", consoleKey, ""))
	srv, ts := consoleGateway(t, eng.srv.URL, "")
	srv.Prime(context.Background())
	eng.set("v1", tok("tok_1", consoleKey, ""), tok("tok_2", second, ""), map[string]string{"id": "bad", "hash": "zz", "tenant": ""})
	srv.Prime(context.Background())
	if got := call(t, ts, http.MethodPost, "/v1/clicks", second); got != http.StatusAccepted {
		t.Fatalf("the partial list was not applied: %d", got)
	}
	// tok_2 revoked and the bad entry gone: the set, and so the version, is v0 again.
	eng.set("v0", tok("tok_1", consoleKey, ""))
	srv.Prime(context.Background())
	if got := call(t, ts, http.MethodPost, "/v1/clicks", second); got != http.StatusUnauthorized {
		t.Errorf("the revoked token still authenticates after the version returned: %d", got)
	}
	if got := call(t, ts, http.MethodPost, "/v1/clicks", consoleKey); got != http.StatusAccepted {
		t.Errorf("the remaining token = %d", got)
	}
	srv.Prime(context.Background())
	if h := eng.last().Have; h != "v0" {
		t.Errorf("after a whole list the gateway holds %q; want v0", h)
	}
}

func (e *fakeEngine) publishes() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.published)
}
