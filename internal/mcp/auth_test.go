package mcp_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"brevis.sh/brevis/internal/infrastructure/postgres"
	"brevis.sh/brevis/internal/mcp"
)

// authStore is the token table as TokenAuth sees it: a list to read and a
// place to say what was used.
type authStore struct {
	mu      sync.Mutex
	version string
	list    []postgres.MCPToken
	readErr error
	syncErr error
	reads   int
	syncs   []authSync
}

type authSync struct {
	sync    postgres.TokenSync
	current string
	used    []string
}

func (s *authStore) ActiveMCP(context.Context) (string, []postgres.MCPToken, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads++
	if s.readErr != nil {
		return "", nil, s.readErr
	}
	return s.version, append([]postgres.MCPToken(nil), s.list...), nil
}

func (s *authStore) Sync(_ context.Context, ts postgres.TokenSync, current string, used []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.syncErr != nil {
		return s.syncErr
	}
	s.syncs = append(s.syncs, authSync{ts, current, append([]string(nil), used...)})
	return nil
}

func (s *authStore) set(version string, list ...postgres.MCPToken) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.version, s.list = version, list
}

func held(id, name, secret string, scopes ...string) postgres.MCPToken {
	return postgres.MCPToken{ID: id, Name: name, Scopes: scopes, Hash: sha256.Sum256([]byte(secret))}
}

func newAuth(s *authStore) *mcp.TokenAuth {
	return mcp.NewTokenAuth(s, "engine-1", slog.New(slog.NewTextHandler(io.Discard, nil)))
}

const (
	secretA = "brv_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	secretB = "brv_BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"
)

// THE BEARER IS THE WHOLE IDENTITY: the secret of a live mcp token answers
// with the token's id, its name and its scopes, and anything else is nobody.
func TestAuthAnswersWhoATokenIs(t *testing.T) {
	ctx := context.Background()
	store := &authStore{}
	store.set("v1", held("tok_1", "analyst", secretA, "runs", "sql"))
	auth := newAuth(store)

	p, err := auth.Authenticate(ctx, secretA)
	if err != nil {
		t.Fatal(err)
	}
	if p.TokenID != "tok_1" || p.Name != "analyst" || strings.Join(p.Scopes, ",") != "runs,sql" {
		t.Errorf("principal = %+v; want tok_1, analyst and its two scopes", p)
	}
	for name, bearer := range map[string]string{
		"another secret": secretB,
		"empty":          "",
		"a prefix":       secretA[:20],
		"with a suffix":  secretA + "x",
	} {
		if _, err := auth.Authenticate(ctx, bearer); !errors.Is(err, mcp.ErrNoToken) {
			t.Errorf("%s: err = %v; want ErrNoToken", name, err)
		}
	}
}

// The scopes a caller is handed are its own copy: nothing a handler does to
// them reaches the list every other request reads.
func TestAuthHandsOutACopyOfTheScopes(t *testing.T) {
	ctx := context.Background()
	store := &authStore{}
	store.set("v1", held("tok_1", "analyst", secretA, "runs", "sql"))
	auth := newAuth(store)
	p, _ := auth.Authenticate(ctx, secretA)
	p.Scopes[0] = "ingest"
	if again, _ := auth.Authenticate(ctx, secretA); again.Scopes[0] != "runs" {
		t.Errorf("scopes = %v; want the list untouched by a caller", again.Scopes)
	}
}

// A REVOKED TOKEN STOPS AT THE NEXT REFRESH, and not a request sooner: the
// list is read from memory, so the table is asked once per interval.
func TestAuthARevokedTokenStopsAtTheNextRefresh(t *testing.T) {
	ctx := context.Background()
	store := &authStore{}
	store.set("v1", held("tok_1", "analyst", secretA, "runs"))
	auth := newAuth(store)
	if _, err := auth.Authenticate(ctx, secretA); err != nil {
		t.Fatal(err)
	}
	store.set("v2")
	if _, err := auth.Authenticate(ctx, secretA); err != nil {
		t.Errorf("before the refresh: %v; want the list in memory to answer", err)
	}
	if store.reads != 1 {
		t.Errorf("the table was read %d times; want once, on the first use", store.reads)
	}
	if err := auth.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := auth.Authenticate(ctx, secretA); !errors.Is(err, mcp.ErrNoToken) {
		t.Errorf("after the refresh: err = %v; want ErrNoToken", err)
	}
}

// During a rotation's grace the old and the new secret are one token.
func TestAuthBothSecretsOfARotationAreTheSameToken(t *testing.T) {
	ctx := context.Background()
	store := &authStore{}
	store.set("v1", held("tok_1", "analyst", secretA, "runs"), held("tok_1", "analyst", secretB, "runs"))
	auth := newAuth(store)
	for _, s := range []string{secretA, secretB} {
		if p, err := auth.Authenticate(ctx, s); err != nil || p.TokenID != "tok_1" {
			t.Errorf("principal = %+v, %v; want tok_1 for either secret", p, err)
		}
	}
}

// THE ENGINE IS A REPLICA LIKE ANY OTHER to the Tokens page: each refresh
// says which version it holds and which tokens it saw used, once.
func TestAuthReportsTheVersionItHoldsAndTheTokensUsed(t *testing.T) {
	ctx := context.Background()
	store := &authStore{}
	store.set("v1", held("tok_1", "analyst", secretA, "runs"), held("tok_2", "idle", secretB, "runs"))
	auth := newAuth(store)
	if err := auth.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := auth.Authenticate(ctx, secretA); err != nil {
		t.Fatal(err)
	}
	if _, err := auth.Authenticate(ctx, "brv_nobody"); err == nil {
		t.Fatal("a wrong secret authenticated")
	}
	if err := auth.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if err := auth.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if len(store.syncs) != 3 {
		t.Fatalf("%d syncs; want one per refresh", len(store.syncs))
	}
	first, second, third := store.syncs[0], store.syncs[1], store.syncs[2]
	if first.sync.Kind != "mcp" || first.sync.Owner != "engine" || first.sync.Instance != "engine-1" ||
		first.sync.Version != "v1" || first.current != "v1" {
		t.Errorf("sync = %+v (current %q); want mcp/engine/engine-1 holding v1", first.sync, first.current)
	}
	if len(first.used) != 0 || strings.Join(second.used, ",") != "tok_1" || len(third.used) != 0 {
		t.Errorf("used = %v, %v, %v; want tok_1 said once, after it was used", first.used, second.used, third.used)
	}
}

// A use is not lost to a write that failed: it is said again next time.
func TestAuthKeepsTheUsedTokensWhenTheSyncFails(t *testing.T) {
	ctx := context.Background()
	store := &authStore{}
	store.set("v1", held("tok_1", "analyst", secretA, "runs"))
	auth := newAuth(store)
	if _, err := auth.Authenticate(ctx, secretA); err != nil {
		t.Fatal(err)
	}
	store.syncErr = errors.New("database is down")
	if err := auth.Refresh(ctx); err == nil {
		t.Fatal("a failed sync was reported as a success")
	}
	store.syncErr = nil
	if err := auth.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if last := store.syncs[len(store.syncs)-1]; strings.Join(last.used, ",") != "tok_1" {
		t.Errorf("used = %v; want tok_1 kept for the sync that worked", last.used)
	}
}

// A DATABASE BLIP LOCKS NOBODY OUT: the last list read stays in force.
func TestAuthAFailedRefreshKeepsTheLastList(t *testing.T) {
	ctx := context.Background()
	store := &authStore{}
	store.set("v1", held("tok_1", "analyst", secretA, "runs"))
	auth := newAuth(store)
	if err := auth.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	store.readErr = errors.New("database is down")
	if err := auth.Refresh(ctx); err == nil {
		t.Fatal("a failed read was reported as a success")
	}
	if _, err := auth.Authenticate(ctx, secretA); err != nil {
		t.Errorf("err = %v; want the last list to keep answering", err)
	}
}

// With no list ever read, nothing is known: the answer is an error that is
// not "no such token", so the route can say 503 instead of 401.
func TestAuthWithNoListSaysItCannotTell(t *testing.T) {
	ctx := context.Background()
	store := &authStore{readErr: errors.New("database is down")}
	auth := newAuth(store)
	_, err := auth.Authenticate(ctx, secretA)
	if err == nil || errors.Is(err, mcp.ErrNoToken) {
		t.Errorf("err = %v; want an error that is not ErrNoToken", err)
	}
}

// A TOKEN MINTED A MOMENT AGO WORKS WITHIN SECONDS, not at the next 30 s
// refresh: a bearer that matches nothing sends the engine back to the table.
// At most once per two seconds, so a stream of wrong bearers is one query per
// two seconds and not one per request.
func TestAuthANewTokenIsFoundOnAMissWithoutAQueryPerWrongBearer(t *testing.T) {
	ctx := context.Background()
	store := &authStore{}
	store.set("v1", held("tok_1", "analyst", secretA, "runs"))
	auth := newAuth(store)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	auth.SetNow(func() time.Time { return now })
	if _, err := auth.Authenticate(ctx, secretA); err != nil {
		t.Fatal(err)
	}

	store.set("v2", held("tok_1", "analyst", secretA, "runs"), held("tok_2", "fresh", secretB, "workflows"))
	// Right after a read, a miss is believed: the list is as new as it gets.
	if _, err := auth.Authenticate(ctx, secretB); !errors.Is(err, mcp.ErrNoToken) {
		t.Errorf("within two seconds of a read: err = %v; want ErrNoToken", err)
	}
	now = now.Add(3 * time.Second)
	p, err := auth.Authenticate(ctx, secretB)
	if err != nil || p.Name != "fresh" {
		t.Fatalf("three seconds later: %+v, %v; want the new token found", p, err)
	}
	if store.reads != 2 {
		t.Errorf("the table was read %d times; want the first read and one for the miss", store.reads)
	}

	now = now.Add(3 * time.Second)
	for i := 0; i < 50; i++ {
		if _, err := auth.Authenticate(ctx, "brv_wrong"); !errors.Is(err, mcp.ErrNoToken) {
			t.Fatalf("a wrong bearer: %v", err)
		}
	}
	if store.reads != 3 {
		t.Errorf("fifty wrong bearers read the table %d times in all; want one more read, not fifty", store.reads)
	}
	// A hit never goes to the table.
	for i := 0; i < 10; i++ {
		now = now.Add(5 * time.Second)
		if _, err := auth.Authenticate(ctx, secretA); err != nil {
			t.Fatal(err)
		}
	}
	if store.reads != 3 {
		t.Errorf("hits read the table: %d reads", store.reads)
	}
}
