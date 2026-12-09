package mcp

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"log/slog"
	"sort"
	"sync"
	"time"

	"brevis.sh/brevis/internal/infrastructure/postgres"
)

// TokensEvery is how often the engine reads its mcp tokens again: a revoked
// token stops within it, the promise the gateways and the APIs already make.
const TokensEvery = 30 * time.Second

// missReread is how often a bearer that matches nothing may send the engine
// back to the table. A token minted a moment ago is not in a list read before
// it, and an operator who pastes it into a client must not get a 401 for half
// a minute; a stream of wrong bearers, on the other hand, costs one query per
// missReread and no more.
const missReread = 2 * time.Second

// maxUsedPerSync bounds one report of used tokens; the rest waits its turn.
const maxUsedPerSync = 1000

var (
	// ErrNoToken is a bearer that is no live mcp token: wrong, revoked, or of
	// another kind. The caller is told nothing more than that.
	ErrNoToken = errors.New("mcp: no such token")
	// ErrTokensUnread is the list never read: nobody can be told apart yet.
	ErrTokensUnread = errors.New("mcp: the token list has not been read")
)

// Principal is who an MCP request acts as: one console token and the groups
// of tools it may call.
type Principal struct {
	TokenID string
	Name    string
	Scopes  []string
}

// TokenStore is the part of the token table TokenAuth needs
// (postgres.APITokenRepo).
type TokenStore interface {
	ActiveMCP(ctx context.Context) (string, []postgres.MCPToken, error)
	Sync(ctx context.Context, s postgres.TokenSync, current string, used []string) error
}

// TokenAuth tells which mcp token a bearer is. It holds the active list in
// memory and reads it again every TokensEvery, and it reports itself to the
// table as a replica does, so the Tokens page shows where an mcp token is in
// force and when it was last used.
type TokenAuth struct {
	store    TokenStore
	instance string
	log      *slog.Logger

	// load serializes the reads of the table, so a burst of first requests
	// costs one query.
	load sync.Mutex

	now func() time.Time

	mu     sync.Mutex
	list   []postgres.MCPToken
	read   bool
	readAt time.Time
	used   map[string]bool
	failed bool // a failure has been logged and no success since
}

// NewTokenAuth is a TokenAuth over store. instance names this process among
// the engine's replicas.
func NewTokenAuth(store TokenStore, instance string, log *slog.Logger) *TokenAuth {
	return &TokenAuth{store: store, instance: instance, log: log, used: map[string]bool{}, now: time.Now}
}

// Authenticate answers which token bearer is, or ErrNoToken. It reads the
// active list at most every TokensEvery, so a revoked token stops within that.
func (a *TokenAuth) Authenticate(ctx context.Context, bearer string) (Principal, error) {
	a.mu.Lock()
	read := a.read
	a.mu.Unlock()
	if !read {
		// The first request can arrive before the first tick.
		if err := a.firstRead(ctx); err != nil {
			return Principal{}, err
		}
	}
	sum := sha256.Sum256([]byte(bearer))
	if p, ok := a.match(sum); ok {
		return p, nil
	}
	// Not in the list: wrong, or newer than the list.
	if a.rereadAfterMiss(ctx) {
		if p, ok := a.match(sum); ok {
			return p, nil
		}
	}
	return Principal{}, ErrNoToken
}

// match finds the token whose hash is sum and notes it as used.
func (a *TokenAuth) match(sum [32]byte) (Principal, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	// EVERY ENTRY IS COMPARED, in constant time each: how long the answer
	// takes says nothing about which token matched, or whether one did.
	found := -1
	for i := range a.list {
		if subtle.ConstantTimeCompare(sum[:], a.list[i].Hash[:]) == 1 {
			found = i
		}
	}
	if found < 0 {
		return Principal{}, false
	}
	t := a.list[found]
	a.used[t.ID] = true
	return Principal{TokenID: t.ID, Name: t.Name, Scopes: append([]string(nil), t.Scopes...)}, true
}

// rereadAfterMiss reads the list again unless it was read within missReread,
// and says whether it did.
func (a *TokenAuth) rereadAfterMiss(ctx context.Context) bool {
	a.load.Lock()
	defer a.load.Unlock()
	a.mu.Lock()
	fresh := a.now().Sub(a.readAt) < missReread
	a.mu.Unlock()
	if fresh {
		return false
	}
	_, err := a.readList(ctx)
	return err == nil
}

func (a *TokenAuth) firstRead(ctx context.Context) error {
	a.load.Lock()
	defer a.load.Unlock()
	a.mu.Lock()
	read := a.read
	a.mu.Unlock()
	if read {
		return nil
	}
	if _, err := a.readList(ctx); err != nil {
		return ErrTokensUnread
	}
	return nil
}

// readList swaps in the table's list and answers its version.
func (a *TokenAuth) readList(ctx context.Context) (string, error) {
	version, list, err := a.store.ActiveMCP(ctx)
	if err != nil {
		return "", err
	}
	a.mu.Lock()
	a.list, a.read, a.readAt = list, true, a.now()
	a.mu.Unlock()
	return version, nil
}

// Refresh is one cycle: read the list, then say which version this process
// holds and which tokens it saw used. On a failure the last list stays in
// force and the tokens used are said again next time.
func (a *TokenAuth) Refresh(ctx context.Context) error {
	a.load.Lock()
	defer a.load.Unlock()
	version, err := a.readList(ctx)
	if err != nil {
		return err
	}
	a.mu.Lock()
	used := make([]string, 0, len(a.used))
	for id := range a.used {
		used = append(used, id)
	}
	a.mu.Unlock()
	sort.Strings(used)
	if len(used) > maxUsedPerSync {
		used = used[:maxUsedPerSync]
	}
	// The list was swapped in above, so the version held is the current one.
	err = a.store.Sync(ctx, postgres.TokenSync{Kind: postgres.MCPKind, Owner: postgres.MCPOwner,
		Instance: a.instance, Version: version, SeenAt: time.Now()}, version, used)
	if err != nil {
		return err
	}
	a.mu.Lock()
	for _, id := range used {
		delete(a.used, id)
	}
	a.mu.Unlock()
	return nil
}

// Run refreshes now and then every TokensEvery, until ctx ends. A failure is
// logged once per run of failures.
func (a *TokenAuth) Run(ctx context.Context) {
	t := time.NewTicker(TokensEvery)
	defer t.Stop()
	for {
		err := a.Refresh(ctx)
		a.mu.Lock()
		was := a.failed
		a.failed = err != nil
		a.mu.Unlock()
		switch {
		case err != nil && !was && ctx.Err() == nil:
			a.log.Warn("mcp token list refresh failing, keeping the last list", "error", err)
		case err == nil && was:
			a.log.Info("mcp token list is being refreshed again")
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
