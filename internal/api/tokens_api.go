package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"brevis.sh/brevis/internal/auth"
	"brevis.sh/brevis/internal/infrastructure/postgres"
	"brevis.sh/brevis/internal/mcp"
)

// TokensStore is what the Tokens page reads and writes: the bearer tokens of
// the gateways, the SQL APIs and the engine's MCP endpoint, and what each
// replica reports having loaded.
type TokensStore interface {
	List(ctx context.Context) ([]postgres.APIToken, error)
	Syncs(ctx context.Context) ([]postgres.TokenSync, error)
	Targets(ctx context.Context) (gateway, endpoints, tenants []string, err error)
	Active(ctx context.Context, kind, owner string) (string, []postgres.TokenHash, error)
	Create(ctx context.Context, name, kind, owner, tenant, actor string) (postgres.APIToken, string, error)
	CreateMCP(ctx context.Context, name string, scopes []string, actor string) (postgres.APIToken, string, error)
	Rotate(ctx context.Context, id string, grace time.Duration, actor string) (postgres.APIToken, string, error)
	Revoke(ctx context.Context, id, actor string) error
	Sync(ctx context.Context, s postgres.TokenSync, current string, used []string) error
	LivePods(ctx context.Context, within time.Duration) (map[string]int, error)
}

// WithTokens turns on the Tokens page's API.
func (u *UI) WithTokens(s TokensStore) *UI {
	u.tokens = s
	return u
}

// WithInternalToken sets the bearer that /api/internal/tokens asks for; empty
// leaves that endpoint off.
func (u *UI) WithInternalToken(token string) *UI {
	u.internalToken = token
	return u
}

// staleAfter is how long a replica may be silent before the console says so: a
// replica asks for its tokens every 30 seconds. It is also what "live" means:
// only a live replica can hold a change pending, an older one is the stale
// banner's.
const staleAfter = 2 * time.Minute

// goneAfter is when a replica that stopped asking is a pod that was replaced,
// not one that is slow: api_token_syncs keeps its row, and it must not hold a
// revoke "pending" for good.
const goneAfter = 10 * time.Minute

// tokenTenant is what a tenant may be on an endpoints token: it ends up in a
// header and a SQL parameter of the API that serves it.
var tokenTenant = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)

// graceChoices are the overlaps a rotation offers, in seconds.
var graceChoices = map[int]bool{0: true, 3600: true, 86400: true, 604800: true}

type tokenView struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Kind   string `json:"kind"`
	Owner  string `json:"owner"`
	Tenant string `json:"tenant"`
	Prefix string `json:"prefix"`
	// Scopes are the groups of MCP tools an mcp token may call; empty for a
	// gateway's or an API's.
	Scopes        []string   `json:"scopes"`
	CreatedAt     time.Time  `json:"createdAt"`
	RotatedAt     *time.Time `json:"rotatedAt"`
	RevokedAt     *time.Time `json:"revokedAt"`
	LastUsedAt    *time.Time `json:"lastUsedAt"`
	PreviousUntil *time.Time `json:"previousUntil"`
	// Pending is the live replicas of this token's service that have not
	// confirmed a list newer than its last change: where it is not in force.
	Pending []string `json:"pending"`
}

// silentView is a service with more live pods than replicas that fetched
// their tokens lately: Count of them never ask, or ask and fail.
type silentView struct {
	Kind  string `json:"kind"`
	Owner string `json:"owner"`
	Count int    `json:"count"`
}

type syncView struct {
	Kind     string    `json:"kind"`
	Owner    string    `json:"owner"`
	Instance string    `json:"instance"`
	Version  string    `json:"version"`
	SeenAt   time.Time `json:"seenAt"`
	Stale    bool      `json:"stale"`
}

func toTokenView(t postgres.APIToken, pending []string) tokenView {
	if pending == nil {
		pending = []string{}
	}
	return tokenView{t.ID, t.Name, t.Kind, t.Owner, t.Tenant, t.Prefix, nonNil(t.Scopes), t.CreatedAt,
		t.RotatedAt, t.RevokedAt, t.LastUsedAt, t.PreviousUntil, pending}
}

func (u *UI) registerTokensAPI(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/tokens", u.tokensList)
	mux.HandleFunc("POST /api/tokens", u.tokensCreate)
	mux.HandleFunc("POST /api/tokens/{id}/rotate", u.tokensRotate)
	mux.HandleFunc("POST /api/tokens/{id}/revoke", u.tokensRevoke)
	mux.HandleFunc("GET /api/tokens/{id}/metrics", u.tokenMetrics)
	mux.HandleFunc("POST /api/internal/tokens", u.tokensSync)
	mux.HandleFunc("POST /api/internal/publish", u.servicePublish)
}

// tokensOperator is who is asking, or the refusal already written. An open
// console has nobody to name in the audit trail, and its tokens would be
// anyone's to mint.
func (u *UI) tokensOperator(w http.ResponseWriter, r *http.Request) (string, bool) {
	if u.tokens == nil {
		fail(w, http.StatusNotFound, codeNotFound)
		return "", false
	}
	op := auth.OperatorOf(r.Context())
	if op == "" {
		fail(w, http.StatusForbidden, codeTokensNeedLogin)
		return "", false
	}
	return op, true
}

// tokensBody decodes a mutation's body as strictly as the login's: one JSON
// object, no unknown field, 8 KiB at most.
func tokensBody(w http.ResponseWriter, r *http.Request, into any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxLoginBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		fail(w, http.StatusBadRequest, codeMalformedRequest)
		return false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		fail(w, http.StatusBadRequest, codeMalformedRequest)
		return false
	}
	return true
}

func (u *UI) tokensList(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if _, ok := u.tokensOperator(w, r); !ok {
		return
	}
	ctx := r.Context()
	toks, err := u.tokens.List(ctx)
	var syncs []postgres.TokenSync
	if err == nil {
		syncs, err = u.tokens.Syncs(ctx)
	}
	var gateways, endpoints, tenants []string
	if err == nil {
		gateways, endpoints, tenants, err = u.tokens.Targets(ctx)
	}
	var pods map[string]int
	if err == nil {
		pods, err = u.tokens.LivePods(ctx, staleAfter)
	}
	if err != nil {
		u.log.Error("listing the API tokens", "error", err)
		fail(w, http.StatusInternalServerError, codeUnavailable)
		return
	}
	now := time.Now()
	sv := make([]syncView, 0, len(syncs))
	fresh := map[string]int{} // kind/owner -> replicas that synced within staleAfter
	for _, s := range syncs {
		if now.Sub(s.SeenAt) > goneAfter {
			continue
		}
		stale := now.Sub(s.SeenAt) > staleAfter
		if !stale {
			fresh[s.Kind+"/"+s.Owner]++
		}
		sv = append(sv, syncView{s.Kind, s.Owner, s.Instance, s.Version, s.SeenAt, stale})
	}
	// A pod cut off from the engine since before goneAfter has no row left to
	// be stale: the collector's count of live pods is what still sees it. A
	// service the collector does not scrape keeps the per-row rule alone.
	// Only a service that uses console tokens: one with a token not revoked, or
	// a replica that ever synced. A keys_from-only service never syncs, and
	// flagging it would flag every deployment that has not adopted tokens.
	uses := map[string]bool{}
	for _, t := range toks {
		if t.RevokedAt == nil {
			uses[t.Kind+"/"+t.Owner] = true
		}
	}
	for _, s := range syncs {
		uses[s.Kind+"/"+s.Owner] = true
	}
	silent := []silentView{}
	for _, k := range slices.Sorted(maps.Keys(pods)) {
		if missing := pods[k] - fresh[k]; missing > 0 && uses[k] {
			kind, owner, _ := strings.Cut(k, "/")
			silent = append(silent, silentView{kind, owner, missing})
		}
	}
	tv := make([]tokenView, 0, len(toks))
	for _, t := range toks {
		changed := lastChange(t)
		var pending []string
		for _, s := range syncs {
			if s.Kind == t.Kind && s.Owner == t.Owner && now.Sub(s.SeenAt) <= staleAfter &&
				(s.ConfirmedAt == nil || s.ConfirmedAt.Before(changed)) {
				pending = append(pending, s.Instance)
			}
		}
		tv = append(tv, toTokenView(t, pending))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"tokens":  tv,
		"syncs":   sv,
		"silent":  silent,
		"targets": map[string][]string{"gateway": nonNil(gateways), "endpoints": nonNil(endpoints)},
		"tenants": nonNil(tenants),
		"mcp":     u.mcpStatus(),
	})
}

// mcpStatusView is whether this engine serves /mcp, and which groups of tools
// its mcp.yml turns on: what the Tokens page shows beside the mcp tokens, so
// nobody mints one that reaches nothing without being told. Data, not a
// sentence; the groups are in the order the scopes are listed.
type mcpStatusView struct {
	Enabled bool     `json:"enabled"`
	Name    string   `json:"name"`
	Groups  []string `json:"groups"`
}

func (u *UI) mcpStatus() mcpStatusView {
	v := mcpStatusView{Groups: []string{}}
	if u.mcpConfig == nil {
		return v
	}
	v.Enabled, v.Name = true, u.mcpConfig.Name
	for _, g := range mcp.Groups {
		if u.mcpConfig.On(g) {
			v.Groups = append(v.Groups, string(g))
		}
	}
	return v
}

// lastChange is when a token last changed what its service must hold. A grace
// that ends changes the version too, but nobody waits on that: it is not one.
func lastChange(t postgres.APIToken) time.Time {
	c := t.CreatedAt
	for _, at := range []*time.Time{t.RotatedAt, t.RevokedAt} {
		if at != nil && at.After(c) {
			c = *at
		}
	}
	return c
}

type createTokenRequest struct {
	Name   string   `json:"name"`
	Kind   string   `json:"kind"`
	Owner  string   `json:"owner"`
	Tenant string   `json:"tenant"`
	Scopes []string `json:"scopes"`
}

// valid says whether the request names a token the store may make. A gateway
// token has no tenant (its events carry their own); an endpoints token is
// always one tenant's. An mcp token is the engine's own: it names no service
// and no tenant, and carries the groups of tools it may call -- which no
// other kind has.
func (c *createTokenRequest) valid() bool {
	if n := utf8.RuneCountInString(c.Name); strings.TrimSpace(c.Name) == "" || n > 80 {
		return false
	}
	if c.Kind == postgres.MCPKind {
		scopes, err := mcp.CheckScopes(c.Scopes)
		if err != nil || c.Owner != "" || c.Tenant != "" {
			return false
		}
		c.Scopes = scopes
		return true
	}
	// An owner past maxSyncName bytes is one no service can sync as: the
	// token would exist and never work.
	if c.Owner == "" || len(c.Owner) > maxSyncName || len(c.Scopes) != 0 {
		return false
	}
	switch c.Kind {
	case "gateway":
		return c.Tenant == ""
	case "endpoints":
		return tokenTenant.MatchString(c.Tenant)
	}
	return false
}

func (u *UI) tokensCreate(w http.ResponseWriter, r *http.Request) {
	op, ok := u.tokensOperator(w, r)
	if !ok || !guardSession(w, r) {
		return
	}
	var req createTokenRequest
	if !tokensBody(w, r, &req) {
		return
	}
	if !req.valid() {
		fail(w, http.StatusBadRequest, codeTokenInvalid)
		return
	}
	var tok postgres.APIToken
	var secret string
	var err error
	if name := strings.TrimSpace(req.Name); req.Kind == postgres.MCPKind {
		tok, secret, err = u.tokens.CreateMCP(r.Context(), name, req.Scopes, op)
	} else {
		tok, secret, err = u.tokens.Create(r.Context(), name, req.Kind, req.Owner, req.Tenant, op)
	}
	if err != nil {
		u.log.Error("creating an API token", "kind", req.Kind, "owner", req.Owner, "error", err)
		fail(w, http.StatusInternalServerError, codeUnavailable)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"token": toTokenView(tok, nil), "secret": secret})
}

func (u *UI) tokensRotate(w http.ResponseWriter, r *http.Request) {
	op, ok := u.tokensOperator(w, r)
	if !ok || !guardSession(w, r) {
		return
	}
	var req struct {
		GraceSeconds int `json:"graceSeconds"`
	}
	if !tokensBody(w, r, &req) {
		return
	}
	if !graceChoices[req.GraceSeconds] {
		fail(w, http.StatusBadRequest, codeTokenInvalid)
		return
	}
	tok, secret, err := u.tokens.Rotate(r.Context(), r.PathValue("id"), time.Duration(req.GraceSeconds)*time.Second, op)
	if u.tokenFailed(w, err, "rotating") {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"token": toTokenView(tok, nil), "secret": secret})
}

func (u *UI) tokensRevoke(w http.ResponseWriter, r *http.Request) {
	op, ok := u.tokensOperator(w, r)
	if !ok || !guardSession(w, r) {
		return
	}
	id := r.PathValue("id")
	if u.tokenFailed(w, u.tokens.Revoke(r.Context(), id, op), "revoking") {
		return
	}
	// The token as the list shows it, so the page needs no second read.
	toks, err := u.tokens.List(r.Context())
	if err != nil {
		u.log.Error("reading the revoked API token", "error", err)
		fail(w, http.StatusInternalServerError, codeUnavailable)
		return
	}
	for _, t := range toks {
		if t.ID == id {
			writeJSON(w, http.StatusOK, map[string]any{"token": toTokenView(t, nil)})
			return
		}
	}
	fail(w, http.StatusNotFound, codeTokenNotFound)
}

// tokenFailed answers a store's failure as its code and says whether it did.
func (u *UI) tokenFailed(w http.ResponseWriter, err error, doing string) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, postgres.ErrTokenNotFound):
		fail(w, http.StatusNotFound, codeTokenNotFound)
	case errors.Is(err, postgres.ErrTokenRevoked):
		fail(w, http.StatusConflict, codeTokenRevoked)
	default:
		u.log.Error(doing+" an API token", "error", err)
		fail(w, http.StatusInternalServerError, codeUnavailable)
	}
	return true
}
