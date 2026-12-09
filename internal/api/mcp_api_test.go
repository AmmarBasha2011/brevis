package api_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"brevis.sh/brevis/internal/api"
	"brevis.sh/brevis/internal/auth"
	"brevis.sh/brevis/internal/branding"
	"brevis.sh/brevis/internal/mcp"
)

const mcpSecret = "brv_0000000000000000000000000000000000000000"

// mcpTokens is one live mcp token, or a table that cannot be read.
type mcpTokens struct {
	scopes []string
	down   bool
}

func (f mcpTokens) Authenticate(_ context.Context, bearer string) (mcp.Principal, error) {
	if f.down {
		return mcp.Principal{}, mcp.ErrTokensUnread
	}
	if bearer != mcpSecret {
		return mcp.Principal{}, mcp.ErrNoToken
	}
	return mcp.Principal{TokenID: "tok_1", Name: "analyst", Scopes: f.scopes}, nil
}

func mcpConfig(t *testing.T, file string) *mcp.Config {
	t.Helper()
	c, err := mcp.ParseConfig([]byte(file))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// mcpEngine is the engine as it listens: the cross-site check, the Gate with a
// console credential, and the routes. cfg nil is an engine with no mcp.yml.
func mcpEngine(t *testing.T, cfg *mcp.Config, tokens api.MCPAuth) *api.Server {
	t.Helper()
	hash, err := auth.GenerateHash("long-test-password")
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ui := api.NewUI(nil, nil, nil, nil, nil, catalogFake{}, branding.Default(), log).
		WithVersion("0.49.0", nil).
		WithMCP(cfg, tokens)
	return api.NewServerWithAuth(log, nil, ui,
		auth.Credential{User: "ana", Hash: hash, Secret: []byte("a-test-secret-with-more-than-32-bytes")}, true)
}

type mcpCall struct {
	method, bearer, body string
	header               map[string]string
}

func mcpDo(s *api.Server, c mcpCall) *httptest.ResponseRecorder {
	if c.method == "" {
		c.method = http.MethodPost
	}
	req := httptest.NewRequest(c.method, "/mcp", strings.NewReader(c.body))
	req.Header.Set("Content-Type", "application/json")
	if c.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearer)
	}
	for k, v := range c.header {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

const mcpPing = `{"jsonrpc":"2.0","id":1,"method":"ping"}`

// AN AGENT WITH A TOKEN CONNECTS, with no console session: the route is past
// the Gate, its bearer is the whole check, and the server it meets carries the
// operator's name for it and the engine's version.
func TestMCPATokenConnectsWithNoSession(t *testing.T) {
	s := mcpEngine(t, mcpConfig(t, "name: acme-data\ninstructions: Ask before writing.\n"), mcpTokens{scopes: []string{"workflows"}})
	rec := mcpDo(s, mcpCall{bearer: mcpSecret,
		body: `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	var out struct {
		Result struct {
			ServerInfo   struct{ Name, Version string }
			Instructions string
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Result.ServerInfo.Name != "acme-data" || out.Result.ServerInfo.Version != "0.49.0" || out.Result.Instructions != "Ask before writing." {
		t.Errorf("initialize = %s; want the file's name and instructions and the engine's version", rec.Body)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q; want no-store", cc)
	}

	rec = mcpDo(s, mcpCall{bearer: mcpSecret, body: `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`})
	if got := strings.TrimSpace(rec.Body.String()); got != `{"jsonrpc":"2.0","id":2,"result":{"tools":[]}}` {
		t.Errorf("tools/list = %s; want no tool yet", got)
	}
}

// WITHOUT A LIVE TOKEN THERE IS NOTHING TO TALK TO: 401 and the scheme, and
// not a word of the protocol.
func TestMCPWithoutALiveTokenIs401(t *testing.T) {
	s := mcpEngine(t, mcpConfig(t, "name: brevis\n"), mcpTokens{})
	for name, c := range map[string]mcpCall{
		"no Authorization":   {body: mcpPing},
		"a wrong token":      {body: mcpPing, bearer: "brv_wrong"},
		"another scheme":     {body: mcpPing, header: map[string]string{"Authorization": "Basic " + mcpSecret}},
		"an empty bearer":    {body: mcpPing, header: map[string]string{"Authorization": "Bearer "}},
		"a GET with nothing": {method: http.MethodGet},
	} {
		rec := mcpDo(s, c)
		if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") != "Bearer" {
			t.Errorf("%s: %d, WWW-Authenticate %q; want 401 and Bearer", name, rec.Code, rec.Header().Get("WWW-Authenticate"))
		}
		if strings.Contains(rec.Body.String(), "jsonrpc") {
			t.Errorf("%s: the protocol answered a stranger: %s", name, rec.Body)
		}
	}
}

// A console session is not a token: the operator's cookie opens the console,
// never /mcp.
func TestMCPAConsoleSessionIsNotAToken(t *testing.T) {
	s := mcpEngine(t, mcpConfig(t, "name: brevis\n"), mcpTokens{})
	login := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"user":"ana","password":"long-test-password"}`))
	req.Header.Set("Content-Type", "application/json")
	s.ServeHTTP(login, req)
	cookies := login.Result().Cookies()
	if login.Code != http.StatusOK || len(cookies) == 0 {
		t.Fatalf("login = %d with %d cookies", login.Code, len(cookies))
	}
	req = httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(mcpPing))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(cookies[0])
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d with a session and no token; want 401", rec.Code)
	}
}

// With a token there is still only POST: the route opens no stream.
func TestMCPOnlyPostIsServed(t *testing.T) {
	s := mcpEngine(t, mcpConfig(t, "name: brevis\n"), mcpTokens{})
	rec := mcpDo(s, mcpCall{method: http.MethodGet, bearer: mcpSecret})
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodPost {
		t.Errorf("GET = %d, Allow %q; want 405 and POST", rec.Code, rec.Header().Get("Allow"))
	}
	if strings.Contains(rec.Body.String(), `id="root"`) {
		t.Error("GET /mcp served the console's shell")
	}
}

// NO FILE, NO ROUTE: an engine nobody configured for agents answers /mcp as
// it answers any path that does not exist, token or not.
func TestMCPWithoutAFileIsNotFound(t *testing.T) {
	s := mcpEngine(t, nil, mcpTokens{})
	for _, c := range []mcpCall{{body: mcpPing, bearer: mcpSecret}, {body: mcpPing}, {method: http.MethodGet}} {
		rec := mcpDo(s, c)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s with bearer %q = %d; want 404", c.method, c.bearer, rec.Code)
		}
		if strings.Contains(rec.Body.String(), `id="root"`) {
			t.Error("/mcp served the console's shell")
		}
	}
}

// A BROWSER ON ANOTHER ORIGIN IS REFUSED even with a good token: a page must
// not drive an agent's token. A client that is not a browser sends no Origin.
func TestMCPAForeignOriginIsRefused(t *testing.T) {
	s := mcpEngine(t, mcpConfig(t, "name: brevis\n"), mcpTokens{})
	for name, h := range map[string]map[string]string{
		"another origin":      {"Origin": "https://evil.example"},
		"a null origin":       {"Origin": "null"},
		"a cross-site fetch":  {"Sec-Fetch-Site": "cross-site"},
		"a sibling subdomain": {"Sec-Fetch-Site": "same-site"},
	} {
		rec := mcpDo(s, mcpCall{bearer: mcpSecret, body: mcpPing, header: h})
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s: %d; want 403", name, rec.Code)
		}
	}
	rec := mcpDo(s, mcpCall{bearer: mcpSecret, body: mcpPing, header: map[string]string{"Origin": "http://example.com"}})
	if rec.Code != http.StatusOK {
		t.Errorf("the engine's own origin: %d; want 200", rec.Code)
	}
}

// The token table unread is not "your token is wrong": 503, so a client
// retries instead of asking its user for another token.
func TestMCPATokenListThatCannotBeReadIs503(t *testing.T) {
	s := mcpEngine(t, mcpConfig(t, "name: brevis\n"), mcpTokens{down: true})
	rec := mcpDo(s, mcpCall{bearer: mcpSecret, body: mcpPing})
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("WWW-Authenticate") != "" {
		t.Errorf("%d, WWW-Authenticate %q; want 503 and no challenge", rec.Code, rec.Header().Get("WWW-Authenticate"))
	}
}
