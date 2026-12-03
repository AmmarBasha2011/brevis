package api_test

import (
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"brevis.sh/brevis/internal/api"
	"brevis.sh/brevis/internal/auth"
	"brevis.sh/brevis/internal/branding"
	"brevis.sh/brevis/internal/infrastructure/postgres"
)

const internalToken = "an-internal-token-of-at-least-32-chars"

const syncBody = `{"kind":"gateway","owner":"intake","instance":"pod-1","have":"v0","used":["tok_1"]}`

func syncUI(f *tokensFake, token string) *api.UI {
	return api.NewUI(nil, nil, nil, nil, nil, nil, branding.Default(), slog.New(slog.DiscardHandler)).
		WithTokens(f).WithInternalToken(token)
}

func syncCall(t *testing.T, ui *api.UI, bearer, operator, body string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	ui.Registrar(mux)
	r := httptest.NewRequest("POST", "/api/internal/tokens", strings.NewReader(body))
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	r = r.WithContext(auth.IntoContext(r.Context(), operator))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, r)
	return rec
}

func TestTheSyncEndpointIsOffWithoutAnInternalToken(t *testing.T) {
	f := &tokensFake{}
	rec := syncCall(t, syncUI(f, ""), "", "", syncBody)
	if rec.Code != http.StatusNotFound {
		t.Errorf("no internal token = %d, want 404", rec.Code)
	}
	// An empty configured token must not be matched by an empty bearer either.
	if rec := syncCall(t, syncUI(f, ""), " ", "", syncBody); rec.Code != http.StatusNotFound {
		t.Errorf("empty token, blank bearer = %d, want 404", rec.Code)
	}
	if len(f.synced) != 0 {
		t.Error("a sync was recorded while the endpoint is off")
	}
}

func TestTheSyncEndpointRefusesAWrongBearer(t *testing.T) {
	f := &tokensFake{}
	for name, bearer := range map[string]string{"none": "", "wrong": "x" + internalToken, "prefix": internalToken[:20]} {
		rec := syncCall(t, syncUI(f, internalToken), bearer, "", syncBody)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s bearer = %d, want 401", name, rec.Code)
		}
		if strings.Contains(rec.Body.String(), internalToken) {
			t.Errorf("%s: the refusal quotes the token", name)
		}
	}
	if len(f.synced) != 0 {
		t.Error("a refused sync was recorded")
	}
}

// THE CONSOLE'S SESSION IS NOT THIS ENDPOINT'S KEY: an operator's cookie has
// no bearer, and the handler asks for its own.
func TestTheSyncEndpointIsNotOpenedByAConsoleSession(t *testing.T) {
	f := &tokensFake{}
	rec := syncCall(t, syncUI(f, internalToken), "", "ana", syncBody)
	if rec.Code != http.StatusUnauthorized || len(f.synced) != 0 {
		t.Errorf("session without bearer = %d, synced %d", rec.Code, len(f.synced))
	}
}

func TestASyncAnswersOnlyTheVersionWhenNothingChanged(t *testing.T) {
	f := &tokensFake{versions: map[string]string{"gateway/intake": "v1"}, hashes: []postgres.TokenHash{{ID: "tok_1", Tenant: "acme", Hash: [32]byte{1, 2}}}}
	rec := syncCall(t, syncUI(f, internalToken), internalToken, "", strings.Replace(syncBody, `"v0"`, `"v1"`, 1))
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != http.StatusOK || out["version"] != "v1" {
		t.Fatalf("same version = %d %s", rec.Code, rec.Body.String())
	}
	if _, has := out["tokens"]; has {
		t.Errorf("tokens sent although the replica holds the version: %s", rec.Body.String())
	}

	rec = syncCall(t, syncUI(f, internalToken), internalToken, "", syncBody)
	var full struct {
		Version string
		Tokens  []struct{ ID, Hash, Tenant string }
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &full)
	want := hex.EncodeToString(f.hashes[0].Hash[:])
	if full.Version != "v1" || len(full.Tokens) != 1 || full.Tokens[0].ID != "tok_1" || full.Tokens[0].Hash != want || full.Tokens[0].Tenant != "acme" {
		t.Errorf("changed version = %s", rec.Body.String())
	}
	if strings.Contains(rec.Header().Get("Cache-Control"), "public") || rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q", rec.Header().Get("Cache-Control"))
	}
}

func TestASyncRecordsTheInstanceAndTheUsedTokens(t *testing.T) {
	f := &tokensFake{versions: map[string]string{"gateway/intake": "v1"}}
	rec := syncCall(t, syncUI(f, internalToken), internalToken, "", syncBody)
	if rec.Code != http.StatusOK || len(f.synced) != 1 {
		t.Fatalf("sync = %d, recorded %d", rec.Code, len(f.synced))
	}
	s := f.synced[0]
	// It records what the replica HELD when it asked, next to the current
	// version: only holding that one confirms the changes made so far.
	if s.Kind != "gateway" || s.Owner != "intake" || s.Instance != "pod-1" || s.Version != "v0" || s.SeenAt.IsZero() {
		t.Errorf("recorded %+v", s)
	}
	if len(f.current) != 1 || f.current[0] != "v1" {
		t.Errorf("current told to the store = %v, want [v1]", f.current)
	}
	if len(f.usedIDs) != 1 || f.usedIDs[0] != "tok_1" {
		t.Errorf("used = %v", f.usedIDs)
	}
}

func TestASyncRefusesWhatItCannotServe(t *testing.T) {
	long := strings.Repeat("a", 129)
	ids := `"` + strings.Repeat(`t","`, 1000) + `t"` // 1002 ids
	for name, body := range map[string]string{
		"unknown kind":     `{"kind":"other","owner":"o","instance":"i","have":"","used":[]}`,
		"empty owner":      `{"kind":"gateway","owner":"","instance":"i","have":"","used":[]}`,
		"empty instance":   `{"kind":"endpoints","owner":"o","instance":"","have":"","used":[]}`,
		"long owner":       `{"kind":"gateway","owner":"` + long + `","instance":"i","have":"","used":[]}`,
		"long instance":    `{"kind":"gateway","owner":"o","instance":"` + long + `","have":"","used":[]}`,
		"too many used":    `{"kind":"gateway","owner":"o","instance":"i","have":"","used":[` + ids + `]}`,
		"long have":        `{"kind":"gateway","owner":"o","instance":"i","have":"` + long + `","used":[]}`,
		"long used id":     `{"kind":"gateway","owner":"o","instance":"i","have":"","used":["` + strings.Repeat("a", 65) + `"]}`,
		"unknown field":    `{"kind":"gateway","owner":"o","instance":"i","have":"","used":[],"extra":1}`,
		"trailing content": syncBody + `{}`,
		"not json":         `nope`,
		"too large":        `{"kind":"gateway","owner":"o","instance":"i","have":"` + strings.Repeat("a", 70<<10) + `","used":[]}`,
	} {
		f := &tokensFake{}
		rec := syncCall(t, syncUI(f, internalToken), internalToken, "", body)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"token_invalid"`) || len(f.synced) != 0 {
			t.Errorf("%s = %d %s", name, rec.Code, rec.Body.String())
		}
	}
}

// A gateway is not a browser: it sends no Origin and no Sec-Fetch-Site, and the
// cross-site guard must let it through, behind the console's login gate too.
func TestAServerToServerSyncPassesTheCrossSiteGuardAndTheLoginGate(t *testing.T) {
	f := &tokensFake{versions: map[string]string{"gateway/intake": "v1"}}
	cred := auth.Credential{User: "ana", Hash: "x", Secret: []byte("a-test-secret-with-more-than-32-bytes!!")}
	srv := api.NewServerWithAuth(slog.New(slog.DiscardHandler), nil, syncUI(f, internalToken), cred, false)
	do := func(h map[string]string) int {
		r := httptest.NewRequest("POST", "/api/internal/tokens", strings.NewReader(syncBody))
		for k, v := range h {
			r.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, r)
		return rec.Code
	}
	if c := do(map[string]string{"Authorization": "Bearer " + internalToken}); c != http.StatusOK {
		t.Errorf("service call = %d, want 200", c)
	}
	if c := do(nil); c != http.StatusUnauthorized {
		t.Errorf("no bearer = %d, want 401", c)
	}
	if c := do(map[string]string{"Authorization": "Bearer " + internalToken, "Sec-Fetch-Site": "cross-site"}); c != http.StatusForbidden {
		t.Errorf("a browser's cross-site post = %d, want 403", c)
	}
}

// A SERVICE'S OWN CREDENTIAL OPENS ITS OWN LIST AND NO OTHER: the bearer is
// HMAC(BREVIS_INTERNAL_TOKEN, kind|owner), so a gateway holding it cannot ask
// as another service, nor report syncs for one.
func TestASyncCredentialOpensOnlyItsOwnService(t *testing.T) {
	f := &tokensFake{versions: map[string]string{"gateway/intake": "v1"}}
	own := api.SyncCredential(internalToken, "gateway", "intake")
	if rec := syncCall(t, syncUI(f, internalToken), own, "", syncBody); rec.Code != http.StatusOK || len(f.synced) != 1 {
		t.Fatalf("own credential = %d %s", rec.Code, rec.Body.String())
	}
	for name, body := range map[string]string{
		"another owner": strings.Replace(syncBody, `"intake"`, `"orders"`, 1),
		"another kind":  strings.Replace(syncBody, `"gateway"`, `"endpoints"`, 1),
		"malformed":     `nope`,
	} {
		if rec := syncCall(t, syncUI(f, internalToken), own, "", body); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s = %d, want 401", name, rec.Code)
		}
	}
	other := api.SyncCredential("another-internal-token-of-32-chars-or-more", "gateway", "intake")
	if rec := syncCall(t, syncUI(f, internalToken), other, "", syncBody); rec.Code != http.StatusUnauthorized {
		t.Errorf("a credential from another engine's token = %d, want 401", rec.Code)
	}
	if len(f.synced) != 1 {
		t.Errorf("refused syncs were recorded: %d", len(f.synced))
	}
}

// The shared BREVIS_INTERNAL_TOKEN still works for one release, so services
// configured for 0.47.0 keep syncing while they move to their own credential.
func TestTheSharedInternalTokenStillSyncs(t *testing.T) {
	f := &tokensFake{versions: map[string]string{"gateway/intake": "v1"}}
	if rec := syncCall(t, syncUI(f, internalToken), internalToken, "", syncBody); rec.Code != http.StatusOK {
		t.Errorf("shared token = %d, want 200", rec.Code)
	}
}
