package api_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"brevis.sh/brevis/internal/api"
	"brevis.sh/brevis/internal/auth"
	"brevis.sh/brevis/internal/branding"
	"brevis.sh/brevis/internal/infrastructure/postgres"
)

// tokensFake is the store the console reads and writes tokens through.
type tokensFake struct {
	tokens   []postgres.APIToken
	syncs    []postgres.TokenSync
	versions map[string]string // "kind/owner" -> current version
	created  []string          // "name|kind|owner|tenant|actor"
	rotated  error
	grace    time.Duration
	hashes   []postgres.TokenHash
	synced   []postgres.TokenSync
	current  []string // the version each sync was told is current
	usedIDs  []string
	pods     map[string]int
}

func (f *tokensFake) List(context.Context) ([]postgres.APIToken, error)   { return f.tokens, nil }
func (f *tokensFake) Syncs(context.Context) ([]postgres.TokenSync, error) { return f.syncs, nil }
func (f *tokensFake) Targets(context.Context) ([]string, []string, []string, error) {
	return []string{"intake"}, []string{"metrics-api"}, []string{"acme"}, nil
}
func (f *tokensFake) Active(_ context.Context, kind, owner string) (string, []postgres.TokenHash, error) {
	return f.versions[kind+"/"+owner], f.hashes, nil
}
func (f *tokensFake) LivePods(context.Context, time.Duration) (map[string]int, error) {
	return f.pods, nil
}
func (f *tokensFake) Sync(_ context.Context, s postgres.TokenSync, current string, used []string) error {
	f.synced = append(f.synced, s)
	f.current = append(f.current, current)
	f.usedIDs = append(f.usedIDs, used...)
	return nil
}
func (f *tokensFake) Create(_ context.Context, name, kind, owner, tenant, actor string) (postgres.APIToken, string, error) {
	f.created = append(f.created, strings.Join([]string{name, kind, owner, tenant, actor}, "|"))
	t := postgres.APIToken{ID: "tok_1", Name: name, Kind: kind, Owner: owner, Tenant: tenant, Prefix: "brv_abcdefgh"}
	f.tokens = append(f.tokens, t)
	return t, "brv_THE-SECRET", nil
}
func (f *tokensFake) CreateMCP(_ context.Context, name string, scopes []string, actor string) (postgres.APIToken, string, error) {
	f.created = append(f.created, strings.Join([]string{name, "mcp", strings.Join(scopes, "+"), actor}, "|"))
	t := postgres.APIToken{ID: "tok_1", Name: name, Kind: "mcp", Owner: "engine", Prefix: "brv_abcdefgh", Scopes: scopes}
	f.tokens = append(f.tokens, t)
	return t, "brv_THE-SECRET", nil
}
func (f *tokensFake) Rotate(_ context.Context, id string, grace time.Duration, _ string) (postgres.APIToken, string, error) {
	f.grace = grace
	if f.rotated != nil {
		return postgres.APIToken{}, "", f.rotated
	}
	return postgres.APIToken{ID: id, Name: "ci", Kind: "gateway", Owner: "intake", Prefix: "brv_newnewnew"}, "brv_NEW-SECRET", nil
}
func (f *tokensFake) Revoke(_ context.Context, id, _ string) error {
	if id == "tok_missing" {
		return postgres.ErrTokenNotFound
	}
	return nil
}

func tokensCall(t *testing.T, f *tokensFake, operator, method, target, body string) (int, map[string]any, string) {
	t.Helper()
	ui := api.NewUI(nil, nil, nil, nil, nil, nil, branding.Default(), slog.New(slog.DiscardHandler)).WithTokens(f)
	mux := http.NewServeMux()
	ui.Registrar(mux)
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r = r.WithContext(auth.IntoContext(r.Context(), operator))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, r)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out, rec.Body.String()
}

// AN OPEN CONSOLE HAS NO OPERATOR TO NAME in the audit trail, and its tokens
// would be anyone's to mint: it answers a code, not the list.
func TestTokensNeedALogin(t *testing.T) {
	for _, c := range [][2]string{{"GET", "/api/tokens"}, {"POST", "/api/tokens"}, {"POST", "/api/tokens/tok_1/rotate"}, {"POST", "/api/tokens/tok_1/revoke"}} {
		code, body, _ := tokensCall(t, &tokensFake{}, "", c[0], c[1], `{}`)
		if code != http.StatusForbidden || body["error"] != "tokens_need_login" {
			t.Errorf("%s %s = %d %v", c[0], c[1], code, body)
		}
	}
}

// Whatever the content type: the login is asked before the request's shape.
func TestAnOpenConsoleAsksForALoginEvenWithoutAContentType(t *testing.T) {
	ui := api.NewUI(nil, nil, nil, nil, nil, nil, branding.Default(), slog.New(slog.DiscardHandler)).WithTokens(&tokensFake{})
	mux := http.NewServeMux()
	ui.Registrar(mux)
	for _, p := range []string{"/api/tokens", "/api/tokens/tok_1/rotate", "/api/tokens/tok_1/revoke"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("POST", p, strings.NewReader(`{}`)))
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "tokens_need_login") {
			t.Errorf("POST %s without a content type = %d %s", p, rec.Code, rec.Body.String())
		}
	}
}

// THE SECRET IS ANSWERED ONCE, by the call that made it. Nothing that lists
// tokens afterwards has it.
func TestCreatingATokenAnswersItsSecretOnce(t *testing.T) {
	f := &tokensFake{}
	code, body, _ := tokensCall(t, f, "ana", "POST", "/api/tokens", `{"name":"ci","kind":"gateway","owner":"intake","tenant":""}`)
	if code != http.StatusCreated || body["secret"] != "brv_THE-SECRET" {
		t.Fatalf("create = %d %v", code, body)
	}
	if tok := body["token"].(map[string]any); tok["id"] != "tok_1" || tok["prefix"] != "brv_abcdefgh" {
		t.Errorf("token = %v", tok)
	}
	if len(f.created) != 1 || f.created[0] != "ci|gateway|intake||ana" {
		t.Errorf("created = %v", f.created)
	}
	code, list, raw := tokensCall(t, f, "ana", "GET", "/api/tokens", "")
	if code != http.StatusOK || len(list["tokens"].([]any)) != 1 {
		t.Fatalf("list = %d %s", code, raw)
	}
	if strings.Contains(raw, "secret") || strings.Contains(raw, "THE-SECRET") {
		t.Errorf("the list carries a secret: %s", raw)
	}
	tg := list["targets"].(map[string]any)
	if tg["gateway"].([]any)[0] != "intake" || tg["endpoints"].([]any)[0] != "metrics-api" || list["tenants"].([]any)[0] != "acme" {
		t.Errorf("targets = %v tenants = %v", tg, list["tenants"])
	}
}

func TestRotateRefusesAGraceOutsideTheChoices(t *testing.T) {
	f := &tokensFake{}
	for _, g := range []string{"1", "60", "-1", "3601", "999999"} {
		code, body, _ := tokensCall(t, f, "ana", "POST", "/api/tokens/tok_1/rotate", `{"graceSeconds":`+g+`}`)
		if code != http.StatusBadRequest || body["error"] != "token_invalid" {
			t.Errorf("grace %s = %d %v", g, code, body)
		}
	}
	for _, g := range []int{0, 3600, 86400, 604800} {
		f.grace = -1
		code, body, _ := tokensCall(t, f, "ana", "POST", "/api/tokens/tok_1/rotate", `{"graceSeconds":`+itoa(g)+`}`)
		if code != http.StatusOK || body["secret"] != "brv_NEW-SECRET" || f.grace != time.Duration(g)*time.Second {
			t.Errorf("grace %d = %d %v (store saw %s)", g, code, body, f.grace)
		}
	}
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func TestRotatingARevokedTokenIsAConflict(t *testing.T) {
	f := &tokensFake{rotated: postgres.ErrTokenRevoked}
	code, body, _ := tokensCall(t, f, "ana", "POST", "/api/tokens/tok_1/rotate", `{"graceSeconds":0}`)
	if code != http.StatusConflict || body["error"] != "token_revoked" {
		t.Errorf("revoked = %d %v", code, body)
	}
	f.rotated = postgres.ErrTokenNotFound
	code, body, _ = tokensCall(t, f, "ana", "POST", "/api/tokens/tok_9/rotate", `{"graceSeconds":0}`)
	if code != http.StatusNotFound || body["error"] != "token_not_found" {
		t.Errorf("missing = %d %v", code, body)
	}
	code, body, _ = tokensCall(t, f, "ana", "POST", "/api/tokens/tok_missing/revoke", ``)
	if code != http.StatusNotFound || body["error"] != "token_not_found" {
		t.Errorf("revoke missing = %d %v", code, body)
	}
}

func TestAnInvalidTokenRequestIsRefusedWithACode(t *testing.T) {
	long := strings.Repeat("x", 81)
	cases := map[string]string{
		"empty name":           `{"name":"  ","kind":"gateway","owner":"intake"}`,
		"name too long":        `{"name":"` + long + `","kind":"gateway","owner":"intake"}`,
		"unknown kind":         `{"name":"ci","kind":"sql","owner":"intake"}`,
		"empty owner":          `{"name":"ci","kind":"gateway","owner":""}`,
		"owner too long":       `{"name":"ci","kind":"gateway","owner":"` + strings.Repeat("o", 129) + `"}`,
		"owner too many bytes": `{"name":"ci","kind":"gateway","owner":"` + strings.Repeat("\u00e9", 65) + `"}`,
		"tenant on a gateway":  `{"name":"ci","kind":"gateway","owner":"intake","tenant":"acme"}`,
		"endpoints no tenant":  `{"name":"ci","kind":"endpoints","owner":"metrics-api","tenant":""}`,
		"endpoints bad tenant": `{"name":"ci","kind":"endpoints","owner":"metrics-api","tenant":"-acme"}`,
		"tenant with a space":  `{"name":"ci","kind":"endpoints","owner":"metrics-api","tenant":"a b"}`,
	}
	for name, body := range cases {
		f := &tokensFake{}
		code, got, _ := tokensCall(t, f, "ana", "POST", "/api/tokens", body)
		if code != http.StatusBadRequest || got["error"] != "token_invalid" || len(f.created) != 0 {
			t.Errorf("%s = %d %v (created %v)", name, code, got, f.created)
		}
	}
	for name, body := range map[string]string{"unknown field": `{"name":"ci","kind":"gateway","owner":"intake","extra":1}`, "not json": `{`} {
		if code, got, _ := tokensCall(t, &tokensFake{}, "ana", "POST", "/api/tokens", body); code != http.StatusBadRequest || got["error"] != "malformed_request" {
			t.Errorf("%s = %d %v", name, code, got)
		}
	}
	if code, _, _ := tokensCall(t, &tokensFake{}, "ana", "POST", "/api/tokens", `{"name":"ci","kind":"endpoints","owner":"metrics-api","tenant":"acme"}`); code != http.StatusCreated {
		t.Errorf("a valid endpoints token = %d", code)
	}
	if code, _, _ := tokensCall(t, &tokensFake{}, "ana", "POST", "/api/tokens", `{"name":"ci","kind":"gateway","owner":"`+strings.Repeat("o", 128)+`"}`); code != http.StatusCreated {
		t.Errorf("a 128-byte owner = %d; the services take it", code)
	}
}

func TestAServiceSilentForTwoMinutesIsStale(t *testing.T) {
	now := time.Now()
	f := &tokensFake{syncs: []postgres.TokenSync{
		{Kind: "gateway", Owner: "intake", Instance: "a", Version: "v1", SeenAt: now.Add(-30 * time.Second)},
		{Kind: "gateway", Owner: "intake", Instance: "b", Version: "v1", SeenAt: now.Add(-3 * time.Minute)},
	}}
	_, body, _ := tokensCall(t, f, "ana", "GET", "/api/tokens", "")
	got := map[string]bool{}
	for _, s := range body["syncs"].([]any) {
		m := s.(map[string]any)
		got[m["instance"].(string)] = m["stale"].(bool)
	}
	if got["a"] || !got["b"] {
		t.Errorf("stale = %v", got)
	}
}

// A CHANGE IS PENDING ONLY WHERE A LIVE REPLICA HAS NOT CONFIRMED IT: a replica
// that confirmed the current list after the token's last change holds it, one
// that confirmed before does not, and a token nobody changed since is pending
// nowhere, whatever version each replica reports.
func TestPendingNamesOnlyReplicasThatConfirmedBeforeTheChange(t *testing.T) {
	now := time.Now()
	at := func(d time.Duration) *time.Time { v := now.Add(d); return &v }
	f := &tokensFake{
		tokens: []postgres.APIToken{
			{ID: "tok_revoked", Kind: "gateway", Owner: "intake", CreatedAt: now.Add(-time.Hour), RevokedAt: at(-time.Minute)},
			{ID: "tok_untouched", Kind: "gateway", Owner: "intake", CreatedAt: now.Add(-time.Hour)},
			// Its grace ended a moment ago: the version changed, nobody waits on it.
			{ID: "tok_grace_over", Kind: "gateway", Owner: "intake", CreatedAt: now.Add(-48 * time.Hour), RotatedAt: at(-25 * time.Hour)},
		},
		syncs: []postgres.TokenSync{
			{Kind: "gateway", Owner: "intake", Instance: "confirmed", Version: "v2", SeenAt: now, ConfirmedAt: at(-10 * time.Second)},
			{Kind: "gateway", Owner: "intake", Instance: "behind", Version: "v1", SeenAt: now, ConfirmedAt: at(-30 * time.Minute)},
			{Kind: "gateway", Owner: "intake", Instance: "never", Version: "", SeenAt: now},
			// Stale replicas are the banner's: they hold nothing pending.
			{Kind: "gateway", Owner: "intake", Instance: "stale", Version: "v0", SeenAt: now.Add(-3 * time.Minute), ConfirmedAt: at(-2 * time.Hour)},
			{Kind: "gateway", Owner: "other", Instance: "elsewhere", Version: "v0", SeenAt: now},
		},
	}
	_, body, raw := tokensCall(t, f, "ana", "GET", "/api/tokens", "")
	got := map[string]string{}
	for _, tok := range body["tokens"].([]any) {
		m := tok.(map[string]any)
		var names []string
		for _, p := range m["pending"].([]any) {
			names = append(names, p.(string))
		}
		got[m["id"].(string)] = strings.Join(names, ",")
	}
	want := map[string]string{"tok_revoked": "behind,never", "tok_untouched": "never", "tok_grace_over": "never"}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("%s pending = %q, want %q (%s)", id, got[id], w, raw)
		}
	}
}

// An untouched token is pending nowhere once every live replica has confirmed
// a list since it was made, and the end of a grace shows nothing.
func TestAnUntouchedTokenAndAnEndedGraceShowNothingPending(t *testing.T) {
	now := time.Now()
	rotated, confirmed := now.Add(-25*time.Hour), now.Add(-time.Hour)
	f := &tokensFake{
		tokens: []postgres.APIToken{
			{ID: "tok_1", Kind: "gateway", Owner: "intake", CreatedAt: now.Add(-48 * time.Hour)},
			{ID: "tok_2", Kind: "gateway", Owner: "intake", CreatedAt: now.Add(-48 * time.Hour), RotatedAt: &rotated},
		},
		// "a" reports an older version than the current one: the grace of
		// tok_2 just ended. Its last confirmation is still after every change.
		syncs: []postgres.TokenSync{
			{Kind: "gateway", Owner: "intake", Instance: "a", Version: "v1", SeenAt: now, ConfirmedAt: &confirmed},
			{Kind: "gateway", Owner: "intake", Instance: "b", Version: "v2", SeenAt: now, ConfirmedAt: &confirmed},
		},
	}
	_, body, raw := tokensCall(t, f, "ana", "GET", "/api/tokens", "")
	for _, tok := range body["tokens"].([]any) {
		if p := tok.(map[string]any)["pending"].([]any); len(p) != 0 {
			t.Errorf("pending = %v: %s", p, raw)
		}
	}
}

// A pod that was replaced leaves its row behind. Past ten minutes it is gone,
// not silent: it is not listed, and past two it holds nothing pending.
func TestAnInstanceGoneForTenMinutesIsNeitherStaleNorPending(t *testing.T) {
	now := time.Now()
	f := &tokensFake{
		tokens: []postgres.APIToken{{ID: "tok_1", Name: "ci", Kind: "gateway", Owner: "intake", CreatedAt: now}},
		syncs: []postgres.TokenSync{
			{Kind: "gateway", Owner: "intake", Instance: "slow", Version: "v1", SeenAt: now.Add(-5 * time.Minute)},
			{Kind: "gateway", Owner: "intake", Instance: "gone", Version: "v1", SeenAt: now.Add(-11 * time.Minute)},
		},
	}
	_, body, _ := tokensCall(t, f, "ana", "GET", "/api/tokens", "")
	syncs := body["syncs"].([]any)
	if len(syncs) != 1 || syncs[0].(map[string]any)["instance"] != "slow" || syncs[0].(map[string]any)["stale"] != true {
		t.Errorf("syncs = %v", syncs)
	}
	if pending := body["tokens"].([]any)[0].(map[string]any)["pending"].([]any); len(pending) != 0 {
		t.Errorf("pending = %v; a stale replica is the banner's", pending)
	}
}

// A POD CUT OFF FROM THE ENGINE DOES NOT VANISH once its row is past ten
// minutes: the collector still scrapes it, so the service has more live pods
// than replicas that fetched their tokens, and the page says how many.
func TestAServiceWithMoreLivePodsThanFreshSyncsIsFlagged(t *testing.T) {
	now := time.Now()
	f := &tokensFake{
		// keys-only: live pods, no token, no sync, the deployment of every service
		// that has not adopted console tokens. revoked-only: its one token is revoked.
		pods:   map[string]int{"gateway/intake": 2, "endpoints/sales": 1, "gateway/quiet": 1, "gateway/keys-only": 3, "gateway/revoked-only": 1},
		tokens: []postgres.APIToken{{ID: "tok_r", Kind: "gateway", Owner: "revoked-only", CreatedAt: now, RevokedAt: &now}},
		syncs: []postgres.TokenSync{
			{Kind: "gateway", Owner: "intake", Instance: "a", SeenAt: now},
			{Kind: "gateway", Owner: "intake", Instance: "old", SeenAt: now.Add(-11 * time.Minute)},
			{Kind: "endpoints", Owner: "sales", Instance: "s", SeenAt: now},
			{Kind: "gateway", Owner: "quiet", Instance: "q", SeenAt: now.Add(-3 * time.Minute)},
		},
	}
	_, body, raw := tokensCall(t, f, "ana", "GET", "/api/tokens", "")
	silent, _ := body["silent"].([]any)
	var got []string
	for _, s := range silent {
		m := s.(map[string]any)
		got = append(got, m["kind"].(string)+"/"+m["owner"].(string)+"="+itoa(int(m["count"].(float64))))
	}
	if strings.Join(got, ",") != "gateway/intake=1,gateway/quiet=1" {
		t.Errorf("silent = %v (%s)", got, raw)
	}
}

// AN MCP TOKEN NAMES ITS SCOPES AND NOTHING ELSE: it is the engine's own, so
// the request carries no service and no tenant, and the list says what the
// token may do.
func TestCreatingAnMCPTokenStoresItsScopes(t *testing.T) {
	f := &tokensFake{}
	code, body, _ := tokensCall(t, f, "ana", "POST", "/api/tokens", `{"name":"analyst","kind":"mcp","scopes":["sql","runs"]}`)
	if code != http.StatusCreated || body["secret"] != "brv_THE-SECRET" {
		t.Fatalf("create = %d %v", code, body)
	}
	if len(f.created) != 1 || f.created[0] != "analyst|mcp|runs+sql|ana" {
		t.Errorf("created = %v; want the scopes in the groups' order", f.created)
	}
	tok := body["token"].(map[string]any)
	if got := tok["scopes"].([]any); len(got) != 2 || got[0] != "runs" || got[1] != "sql" || tok["owner"] != "engine" {
		t.Errorf("token = %v", tok)
	}
	_, list, _ := tokensCall(t, f, "ana", "GET", "/api/tokens", "")
	if got := list["tokens"].([]any)[0].(map[string]any)["scopes"].([]any); len(got) != 2 {
		t.Errorf("listed scopes = %v", got)
	}
}

// A token of a service lists no scopes, as an empty array and never a null.
func TestATokenOfAServiceListsAnEmptyScopeArray(t *testing.T) {
	_, _, raw := tokensCall(t, &tokensFake{tokens: []postgres.APIToken{{ID: "tok_1", Kind: "gateway", Owner: "intake"}}}, "ana", "GET", "/api/tokens", "")
	if !strings.Contains(raw, `"scopes":[]`) {
		t.Errorf("list = %s; want an empty scopes array", raw)
	}
}

// WHAT AN MCP TOKEN MAY NOT BE: without a scope, with one nobody declared,
// writing through SQL without reading through it, or bound to a service or a
// tenant. And a service's token has no scopes to carry.
func TestAnInvalidMCPTokenRequestIsRefusedWithACode(t *testing.T) {
	for name, body := range map[string]string{
		"no scopes":            `{"name":"a","kind":"mcp"}`,
		"empty scopes":         `{"name":"a","kind":"mcp","scopes":[]}`,
		"unknown scope":        `{"name":"a","kind":"mcp","scopes":["runs","tokens"]}`,
		"scope twice":          `{"name":"a","kind":"mcp","scopes":["runs","runs"]}`,
		"sql_write without it": `{"name":"a","kind":"mcp","scopes":["sql_write"]}`,
		"with an owner":        `{"name":"a","kind":"mcp","owner":"intake","scopes":["runs"]}`,
		"with a tenant":        `{"name":"a","kind":"mcp","tenant":"acme","scopes":["runs"]}`,
		"empty name":           `{"name":" ","kind":"mcp","scopes":["runs"]}`,
		"scopes on a gateway":  `{"name":"a","kind":"gateway","owner":"intake","scopes":["runs"]}`,
		"scopes on endpoints":  `{"name":"a","kind":"endpoints","owner":"metrics-api","tenant":"acme","scopes":["runs"]}`,
	} {
		f := &tokensFake{}
		code, got, _ := tokensCall(t, f, "ana", "POST", "/api/tokens", body)
		if code != http.StatusBadRequest || got["error"] != "token_invalid" || len(f.created) != 0 {
			t.Errorf("%s = %d %v (created %v)", name, code, got, f.created)
		}
	}
}

// NO SERVICE FETCHES THE ENGINE'S OWN TOKENS: the sync refuses the kind before
// it reads a credential, so a gateway's bearer cannot list them.
func TestTheServiceSyncRefusesTheMCPKind(t *testing.T) {
	ui := api.NewUI(nil, nil, nil, nil, nil, nil, branding.Default(), slog.New(slog.DiscardHandler)).
		WithTokens(&tokensFake{hashes: []postgres.TokenHash{{ID: "tok_1"}}}).WithInternalToken("shared-secret")
	mux := http.NewServeMux()
	ui.Registrar(mux)
	r := httptest.NewRequest("POST", "/api/internal/tokens", strings.NewReader(`{"kind":"mcp","owner":"engine","instance":"a","have":""}`))
	r.Header.Set("Authorization", "Bearer shared-secret")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, r)
	if rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), "tok_1") {
		t.Errorf("sync of kind mcp = %d %s; want a refusal and no token", rec.Code, rec.Body.String())
	}
}

// THE TOKENS PAGE IS TOLD WHETHER /mcp IS SERVED, and with which groups: an
// mcp token is minted there whatever mcp.yml says, so the page must be able
// to say when it would reach nothing. Data, in the groups' own order.
func TestTheTokensListSaysWhetherMCPIsOn(t *testing.T) {
	list := func(ui *api.UI) map[string]any {
		mux := http.NewServeMux()
		ui.Registrar(mux)
		r := httptest.NewRequest(http.MethodGet, "/api/tokens", nil)
		r = r.WithContext(auth.IntoContext(r.Context(), "ana"))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, r)
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("%d %v %s", rec.Code, err, rec.Body)
		}
		return out["mcp"].(map[string]any)
	}
	base := func() *api.UI {
		return api.NewUI(nil, nil, nil, nil, nil, nil, branding.Default(), slog.New(slog.DiscardHandler)).WithTokens(&tokensFake{})
	}
	if off := list(base()); off["enabled"] != false || off["name"] != "" || len(off["groups"].([]any)) != 0 {
		t.Errorf("an engine with no mcp.yml = %v", off)
	}
	on := list(base().WithMCP(mcpConfig(t, "name: brevis-prod\ntools:\n  sql: true\n  runs: true\n  trigger: false\n"), mcpTokens{}))
	groups, _ := json.Marshal(on["groups"])
	if on["enabled"] != true || on["name"] != "brevis-prod" || string(groups) != `["runs","sql"]` {
		t.Errorf("an engine with runs and sql on = %v", on)
	}
}
