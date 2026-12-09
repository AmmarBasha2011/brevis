package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"brevis.sh/brevis/internal/mcp"
)

// MCPAuth tells which mcp token a bearer is (mcp.TokenAuth).
type MCPAuth interface {
	Authenticate(ctx context.Context, bearer string) (mcp.Principal, error)
}

// WithMCP turns /mcp on with what mcp.yml says. A nil cfg (no BREVIS_MCP_FILE)
// leaves the route answering 404: an engine nobody configured for agents has
// nothing there to probe.
func (u *UI) WithMCP(cfg *mcp.Config, tokens MCPAuth) *UI {
	u.mcpConfig, u.mcpTokens = cfg, tokens
	return u
}

func (u *UI) registerMCP(mux *http.ServeMux) {
	mux.HandleFunc("POST /mcp", u.mcp)
	// GET too, or "GET /" would answer it with the console's shell. An MCP
	// client sends one to open a stream, and 405 is what tells it there is none.
	mux.HandleFunc("GET /mcp", u.mcp)
}

// mcp is the Model Context Protocol endpoint. The Gate lets this path through
// without a session, so THIS handler is the whole check: 404 while no mcp.yml
// is loaded, 403 to a browser on another origin, and 401 unless the bearer is
// a live mcp token of the console. A console session is not one.
func (u *UI) mcp(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if u.mcpConfig == nil || u.mcpTokens == nil {
		fail(w, http.StatusNotFound, codeNotFound)
		return
	}
	// Server.crossSite already refuses this for a state-changing method; said
	// here again for every method, because the handler is the whole check.
	if !sameOrigin(r) {
		fail(w, http.StatusForbidden, codeCrossSiteRefused)
		return
	}
	bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || bearer == "" {
		mcpUnauthorized(w)
		return
	}
	p, err := u.mcpTokens.Authenticate(r.Context(), bearer)
	switch {
	case errors.Is(err, mcp.ErrNoToken):
		mcpUnauthorized(w)
		return
	case err != nil:
		// The list could not be read: nobody can be told apart, and that is
		// not the caller's token being wrong.
		u.log.Error("mcp: authenticating", "error", err)
		fail(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	}
	srv := &mcp.Server{Name: u.mcpConfig.Name, Version: u.version, Instructions: u.mcpConfig.Instructions, Tools: mcpNoTools{}}
	srv.ServeHTTP(w, r.WithContext(mcp.WithPrincipal(r.Context(), p)))
}

func mcpUnauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	fail(w, http.StatusUnauthorized, codeSignInRequired)
}

// mcpNoTools is the registry before any tool is registered.
type mcpNoTools struct{}

func (mcpNoTools) List(context.Context, mcp.Principal) []mcp.Listed { return nil }

func (mcpNoTools) Call(context.Context, mcp.Principal, string, json.RawMessage) (mcp.Result, error) {
	return mcp.Result{}, mcp.ErrUnknownTool
}
