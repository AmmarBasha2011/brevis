package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"brevis.sh/brevis/sql/internal/dialect"
	"brevis.sh/brevis/sql/internal/dialect/postgres"
)

const internalSecret = "internal-bearer-0123456789abcdef"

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

	// published is every body POSTed to /api/internal/publish; publishOff
	// answers 404 there, as an engine without the route does.
	published  [][]byte
	publishOff bool
	askPublish bool // the sync answers publish: true
	stale      bool // the publish answers 409
	headers    http.Header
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
			if e.stale {
				w.WriteHeader(http.StatusConflict)
				return
			}
			if e.publishOff {
				http.NotFound(w, r)
				return
			}
			e.published = append(e.published, body)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		e.headers = r.Header.Clone()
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
		if e.askPublish {
			out["publish"] = true
		}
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

func tok(id, key, tenant string) map[string]string {
	return map[string]string{"id": id, "hash": hashOf(key), "tenant": tenant}
}

// consoleServer is a sql-api that asks engineURL for tokens, with envKeys as
// its own list ("" is none).
func consoleServer(t *testing.T, engineURL, envKeys string) *Server {
	t.Helper()
	t.Setenv("TEST_INTERNAL_TOKEN", internalSecret)
	a := &Auth{Type: "bearer", TokensFrom: engineURL, TokenFrom: "TEST_INTERNAL_TOKEN"}
	if envKeys != "" {
		t.Setenv("TEST_API_KEYS", envKeys)
		a.KeysFrom = "TEST_API_KEYS"
	}
	e := &Endpoint{Name: "clicks", Path: "/v1/clicks", SQL: "select k from t where w = {{ tenant }}"}
	if err := e.parse(postgres.Dialect{}); err != nil {
		t.Fatal(err)
	}
	w := &warehouse{cols: []string{"k"}}
	s, err := New(&Config{
		Name: "metrics-api", Env: "production", Listen: Listen{Auth: a},
		Dialect: postgres.Dialect{}, MaxRows: 10, Endpoints: []*Endpoint{e},
		Open: func(context.Context) (dialect.Conn, error) { return w, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func syncOnce(t *testing.T, s *Server) {
	t.Helper()
	if err := s.tokens.sync(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestConsoleTokensAuthenticateAfterTheFirstSync(t *testing.T) {
	eng := newFakeEngine(t)
	eng.set("v1", tok("tok_1", "console-key-0123456789abcdef012345", "acme"))
	s := consoleServer(t, eng.srv.URL, "")
	if rec := withKey(s, "/v1/clicks", "console-key-0123456789abcdef012345"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("before the first sync: %d", rec.Code)
	}
	syncOnce(t, s)
	if rec := withKey(s, "/v1/clicks", "console-key-0123456789abcdef012345"); rec.Code != http.StatusOK {
		t.Fatalf("after the first sync: %d %s", rec.Code, rec.Body)
	}
	ask := eng.last()
	if ask.Kind != "endpoints" || ask.Owner != "metrics-api" || ask.Instance == "" ||
		ask.Auth != "Bearer "+internalSecret {
		t.Errorf("the sync asked %+v", ask)
	}
}

func TestEnvKeysKeepWorkingNextToConsoleTokens(t *testing.T) {
	eng := newFakeEngine(t)
	eng.set("v1", tok("tok_1", "console-key-0123456789abcdef012345", "acme"))
	s := consoleServer(t, eng.srv.URL, hashOf("env-key-0123456789abcdef0123456789")+"=globex")
	syncOnce(t, s)
	for _, key := range []string{"console-key-0123456789abcdef012345", "env-key-0123456789abcdef0123456789"} {
		if rec := withKey(s, "/v1/clicks", key); rec.Code != http.StatusOK {
			t.Errorf("%.8s: %d", key, rec.Code)
		}
	}
}

func TestAnUnreachableEngineKeepsTheLastList(t *testing.T) {
	eng := newFakeEngine(t)
	eng.set("v1", tok("tok_1", "console-key-0123456789abcdef012345", "acme"))
	s := consoleServer(t, eng.srv.URL, "")
	syncOnce(t, s)
	eng.setDown(true)
	if err := s.tokens.sync(context.Background()); err == nil {
		t.Fatal("a 502 is not a sync")
	}
	if rec := withKey(s, "/v1/clicks", "console-key-0123456789abcdef012345"); rec.Code != http.StatusOK {
		t.Errorf("the last list was dropped: %d", rec.Code)
	}
}

func TestStartingWithoutTheEngineAcceptsOnlyEnvKeys(t *testing.T) {
	eng := newFakeEngine(t)
	eng.setDown(true)
	s := consoleServer(t, eng.srv.URL, hashOf("env-key-0123456789abcdef0123456789")+"=globex")
	_ = s.tokens.sync(context.Background())
	if rec := withKey(s, "/v1/clicks", "env-key-0123456789abcdef0123456789"); rec.Code != http.StatusOK {
		t.Errorf("env key: %d", rec.Code)
	}
	if rec := withKey(s, "/v1/clicks", "console-key-0123456789abcdef012345"); rec.Code != http.StatusUnauthorized {
		t.Errorf("unknown key: %d", rec.Code)
	}

	none := consoleServer(t, eng.srv.URL, "")
	if rec := withKey(none, "/v1/clicks", "env-key-0123456789abcdef0123456789"); rec.Code != http.StatusUnauthorized {
		t.Errorf("no keys at all, a request got %d", rec.Code)
	}
	if rec := withKey(none, "/health", ""); rec.Code != http.StatusOK {
		t.Errorf("/health: %d", rec.Code)
	}
}

func TestARotatedTokenAcceptsBothSecretsUnderOneID(t *testing.T) {
	eng := newFakeEngine(t)
	eng.set("v1", tok("tok_1", "old-secret-0123456789abcdef012345", "acme"),
		tok("tok_1", "new-secret-0123456789abcdef012345", "acme"))
	s := consoleServer(t, eng.srv.URL, "")
	syncOnce(t, s)
	for _, key := range []string{"old-secret-0123456789abcdef012345", "new-secret-0123456789abcdef012345"} {
		if rec := withKey(s, "/v1/clicks", key); rec.Code != http.StatusOK {
			t.Errorf("%.10s: %d", key, rec.Code)
		}
	}
	out := metricsText(s)
	if n := strings.Count(out, `brevis_token_requests_total{token="tok_1",outcome="ok"} 2`); n != 1 {
		t.Errorf("both secrets count under tok_1, got:\n%s", out)
	}
}

func TestUsedTokensAreReportedOnTheNextSync(t *testing.T) {
	eng := newFakeEngine(t)
	eng.set("v1", tok("tok_1", "console-key-0123456789abcdef012345", "acme"))
	s := consoleServer(t, eng.srv.URL, hashOf("env-key-0123456789abcdef0123456789")+"=globex")
	syncOnce(t, s)
	withKey(s, "/v1/clicks", "console-key-0123456789abcdef012345")
	withKey(s, "/v1/clicks", "env-key-0123456789abcdef0123456789")
	eng.setDown(true)
	_ = s.tokens.sync(context.Background())
	eng.setDown(false)
	syncOnce(t, s)
	if got := eng.last().Used; len(got) != 1 || got[0] != "tok_1" {
		t.Fatalf("used = %v (the env key has no id to report)", got)
	}
	syncOnce(t, s)
	if got := eng.last().Used; len(got) != 0 {
		t.Errorf("a 200 clears the set, used = %v", got)
	}
	if eng.last().Have != "v1" {
		t.Errorf("have = %q", eng.last().Have)
	}
}

func metricsText(s *Server) string {
	rec := httptest.NewRecorder()
	s.Metrics().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return rec.Body.String()
}

func TestAnUnknownKeyCountsOnlyAsUnknown(t *testing.T) {
	eng := newFakeEngine(t)
	eng.set("v1", tok("tok_1", "console-key-0123456789abcdef012345", "acme"))
	s := consoleServer(t, eng.srv.URL, hashOf("env-key-0123456789abcdef0123456789")+"=globex")
	syncOnce(t, s)
	for _, guess := range []string{"guess-one", "guess-two", ""} {
		withKey(s, "/v1/clicks", guess)
	}
	withKey(s, "/v1/clicks", "env-key-0123456789abcdef0123456789")
	out := metricsText(s)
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
	if !strings.Contains(out, `brevis_token_requests_total{token="unknown",outcome="refused"} 3`) {
		t.Errorf("unknown refusals:\n%s", out)
	}
	if !strings.Contains(out, `brevis_token_requests_total{token="env",outcome="ok"} 1`) {
		t.Errorf("env:\n%s", out)
	}
	if !strings.Contains(out, "brevis_tokens_refresh_ok 1") {
		t.Errorf("refresh gauge:\n%s", out)
	}
}

func TestTokensFromRequiresAName(t *testing.T) {
	a := &Auth{Type: "bearer", TokensFrom: "http://engine:8080", TokenFrom: "X"}
	if err := a.check(""); err == nil || !strings.Contains(err.Error(), "name") {
		t.Errorf("err = %v", err)
	}
	if err := a.check("metrics-api"); err != nil {
		t.Errorf("keys_from is optional next to tokens_from: %v", err)
	}
	if err := (&Auth{Type: "bearer", TokensFrom: "http://e"}).check("n"); err == nil {
		t.Error("token_from is required with tokens_from")
	}
}

func TestTokensFromRequiresTheBearerVariable(t *testing.T) {
	t.Setenv("TEST_INTERNAL_TOKEN", "")
	e := &Endpoint{Name: "clicks", Path: "/v1/clicks", SQL: "select 1"}
	_ = e.parse(postgres.Dialect{})
	_, err := New(&Config{Name: "m", Env: "production", Dialect: postgres.Dialect{},
		Listen: Listen{Auth: &Auth{Type: "bearer", TokensFrom: "http://e", TokenFrom: "TEST_INTERNAL_TOKEN"}}})
	if err == nil || !strings.Contains(err.Error(), "TEST_INTERNAL_TOKEN") {
		t.Errorf("err = %v", err)
	}
}

func TestWithoutTokensFromTheExpositionHasNoTokenFamilies(t *testing.T) {
	w := &warehouse{cols: []string{"k"}}
	h, err := guarded(t, w, hashOf("a-key-long-enough-0123456789abcdef")+"=acme")
	if err != nil {
		t.Fatal(err)
	}
	withKey(h, "/v1/clicks", "a-key-long-enough-0123456789abcdef")
	if strings.Contains(metricsText(h), "brevis_token") {
		t.Error("token families appeared without tokens_from")
	}
}

func TestMoreThanAThousandUsedTokensAreReportedOverSeveralSyncs(t *testing.T) {
	eng := newFakeEngine(t)
	s := consoleServer(t, eng.srv.URL, "")
	for i := 0; i < 2500; i++ {
		s.tokens.Used(fmt.Sprintf("tok_%d", i))
	}
	seen := map[string]bool{}
	for i := 0; i < 3; i++ {
		syncOnce(t, s)
		for _, id := range eng.last().Used {
			seen[id] = true
		}
	}
	if len(seen) != 2500 {
		t.Errorf("reported %d of 2500 ids over three syncs", len(seen))
	}
}

func TestANameLongerThanTheEnginesOwnerLimitIsRefused(t *testing.T) {
	a := &Auth{Type: "bearer", TokensFrom: "http://e", TokenFrom: "X"}
	if err := a.check(strings.Repeat("n", 129)); err == nil {
		t.Error("a 129-character owner would be a 400 on every sync")
	}
	if err := a.check(strings.Repeat("n", 128)); err != nil {
		t.Error(err)
	}
}

// ONE MALFORMED ENTRY IS SKIPPED, NOT THE LIST: the rest is in force (a revoke
// in it too), and the version is not taken, so the engine sends the list again
// and the console keeps this replica pending (it reports holding none).
func TestAMalformedEntryIsSkippedAndTheVersionIsNotTaken(t *testing.T) {
	eng := newFakeEngine(t)
	eng.set("v1", tok("tok_1", "console-key-0123456789abcdef012345", "acme"))
	s := consoleServer(t, eng.srv.URL, "")
	var log bytes.Buffer
	s.tokens.log = &log
	syncOnce(t, s)
	badKey := "bad-key-0123456789abcdef0123456789"
	for _, bad := range []map[string]string{
		{"id": "tok_2", "hash": "zz", "tenant": "acme"},
		{"id": strings.Repeat("i", 65), "hash": hashOf(badKey), "tenant": "acme"},
		{"id": "has space", "hash": hashOf(badKey), "tenant": "acme"},
	} {
		log.Reset()
		// v2 revokes tok_1 and adds tok_3, next to one bad entry.
		eng.set("v2", tok("tok_3", "other-key-0123456789abcdef0123456", "acme"), bad)
		syncOnce(t, s)
		if rec := withKey(s, "/v1/clicks", "other-key-0123456789abcdef0123456"); rec.Code != http.StatusOK {
			t.Errorf("%v: the good entry was not applied: %d", bad, rec.Code)
		}
		if rec := withKey(s, "/v1/clicks", "console-key-0123456789abcdef012345"); rec.Code != http.StatusUnauthorized {
			t.Errorf("%v: the revoke next to a bad entry is not in force: %d", bad, rec.Code)
		}
		if rec := withKey(s, "/v1/clicks", badKey); rec.Code != http.StatusUnauthorized {
			t.Errorf("%v: the malformed entry authenticates: %d", bad, rec.Code)
		}
		if !strings.Contains(log.String(), "malformed") {
			t.Errorf("%v: the skip was not logged: %q", bad, log.String())
		}
		syncOnce(t, s)
		if h := eng.last().Have; h != "" {
			t.Errorf("%v: the next sync says it holds %q; want none, the version is not taken", bad, h)
		}
	}
}

func TestARedirectIsNotFollowed(t *testing.T) {
	eng := newFakeEngine(t)
	eng.redirect = true
	s := consoleServer(t, eng.srv.URL, "")
	if err := s.tokens.sync(context.Background()); err == nil || !strings.Contains(err.Error(), "302") {
		t.Errorf("err = %v", err)
	}
	eng.mu.Lock()
	n := len(eng.asked)
	eng.mu.Unlock()
	if n != 1 {
		t.Errorf("the engine was asked %d times; the bearer followed a redirect", n)
	}
}

func TestTheLogNeverHoldsTheBearerOrTheUserinfo(t *testing.T) {
	eng := newFakeEngine(t)
	eng.setDown(true)
	withInfo := strings.Replace(eng.srv.URL, "http://", "http://svc:hunter2pass@", 1)
	s := consoleServer(t, withInfo, "")
	var log bytes.Buffer
	s.tokens.log = &log
	_ = s.tokens.sync(context.Background())
	_ = s.tokens.sync(context.Background())
	eng.setDown(false)
	eng.set("v1")
	syncOnce(t, s)
	out := log.String()
	if strings.Count(out, "failing") != 1 || !strings.Contains(out, "again") {
		t.Errorf("one line per state change expected:\n%s", out)
	}
	for _, secret := range []string{internalSecret, "hunter2pass", "svc:"} {
		if strings.Contains(out, secret) {
			t.Errorf("the log holds %q", secret)
		}
	}
	// And the unreachable case, where Go's own error carries the URL.
	s2 := consoleServer(t, "http://svc:hunter2pass@127.0.0.1:1", "")
	s2.tokens.log = &log
	log.Reset()
	_ = s2.tokens.sync(context.Background())
	if log.Len() == 0 || strings.Contains(log.String(), "hunter2pass") || strings.Contains(log.String(), internalSecret) {
		t.Errorf("log: %q", log.String())
	}
}

func TestAValidTokenWithTheWrongMethodIsCountedUnderItsID(t *testing.T) {
	eng := newFakeEngine(t)
	eng.set("v1", tok("tok_1", "console-key-0123456789abcdef012345", "acme"))
	s := consoleServer(t, eng.srv.URL, "")
	syncOnce(t, s)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/clicks", nil)
	req.Header.Set("Authorization", "Bearer console-key-0123456789abcdef012345")
	s.ServeHTTP(rec, req)
	if !strings.Contains(metricsText(s), `brevis_token_requests_total{token="tok_1",outcome="error"} 1`) {
		t.Errorf("405 not counted:\n%s", metricsText(s))
	}
}

func TestPrimeLetsConsoleKeysInBeforeTheFirstRequest(t *testing.T) {
	eng := newFakeEngine(t)
	eng.set("v1", tok("tok_1", "console-key-0123456789abcdef012345", "acme"))
	s := consoleServer(t, eng.srv.URL, "")
	s.Prime(context.Background())
	if rec := withKey(s, "/v1/clicks", "console-key-0123456789abcdef012345"); rec.Code != http.StatusOK {
		t.Errorf("%d", rec.Code)
	}
	eng.setDown(true)
	dead := consoleServer(t, eng.srv.URL, "")
	dead.Prime(context.Background()) // must return, and stay closed
	if rec := withKey(dead, "/v1/clicks", "console-key-0123456789abcdef012345"); rec.Code != http.StatusUnauthorized {
		t.Errorf("%d", rec.Code)
	}
}

// A PARTIAL LIST MUST NOT LEAVE AN OLD VERSION TO MATCH: versions are content
// hashes, so once a token made in a partial list is revoked the engine's
// version can return to the one before it. The service must still fetch and
// apply that list, and the revoked token must be refused.
func TestAVersionThatReturnsAfterAPartialListStillRevokes(t *testing.T) {
	eng := newFakeEngine(t)
	first, second := "console-key-0123456789abcdef012345", "second-key-0123456789abcdef0123456"
	eng.set("v0", tok("tok_1", first, "acme"))
	s := consoleServer(t, eng.srv.URL, "")
	s.tokens.log = io.Discard
	syncOnce(t, s)
	eng.set("v1", tok("tok_1", first, "acme"), tok("tok_2", second, "acme"), map[string]string{"id": "bad", "hash": "zz", "tenant": "acme"})
	syncOnce(t, s)
	if rec := withKey(s, "/v1/clicks", second); rec.Code != http.StatusOK {
		t.Fatalf("the partial list was not applied: %d", rec.Code)
	}
	// tok_2 revoked and the bad entry gone: the set, and so the version, is v0 again.
	eng.set("v0", tok("tok_1", first, "acme"))
	syncOnce(t, s)
	if rec := withKey(s, "/v1/clicks", second); rec.Code != http.StatusUnauthorized {
		t.Errorf("the revoked token still authenticates after the version returned: %d", rec.Code)
	}
	if rec := withKey(s, "/v1/clicks", first); rec.Code != http.StatusOK {
		t.Errorf("the remaining token = %d", rec.Code)
	}
	syncOnce(t, s)
	if h := eng.last().Have; h != "v0" {
		t.Errorf("after a whole list the service holds %q; want v0", h)
	}
}
