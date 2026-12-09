package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"brevis.sh/brevis/internal/auth"
	"brevis.sh/brevis/internal/mcp"
)

// MCPAuth tells which mcp token a bearer is (mcp.TokenAuth).
type MCPAuth interface {
	Authenticate(ctx context.Context, bearer string) (mcp.Principal, error)
}

// MCPMeter counts a request made with a console token
// (observability/metrics.Metrics).
type MCPMeter interface {
	TokenRequest(ctx context.Context, token, outcome string, elapsed time.Duration)
}

// WithMCPMeter counts every request to /mcp by token and outcome, the series
// the gateways and the SQL APIs already expose for theirs.
func (u *UI) WithMCPMeter(m MCPMeter) *UI {
	u.mcpMeter = m
	return u
}

// WithMCP turns /mcp on with what mcp.yml says. A nil cfg (no BREVIS_MCP_FILE)
// leaves the route answering 404: an engine nobody configured for agents has
// nothing there to probe.
//
// It panics on a tool table that is malformed. The tables are code, so that is
// a mistake of this package, and no engine should start serving half of them.
func (u *UI) WithMCP(cfg *mcp.Config, tokens MCPAuth) *UI {
	u.mcpConfig, u.mcpTokens, u.mcpTools = cfg, tokens, nil
	if cfg == nil {
		return u
	}
	u.mcpTools = mcp.NewRegistry(cfg, u.mcpDispatch, u.log)
	u.mcpTools.Observe = u.mcpAudit
	if err := u.mcpTools.Add(u.mcpStaticTools()...); err != nil {
		panic(err)
	}
	u.mcpTools.AddDynamic(u.mcpEndpointTools)
	u.mcpTools.AddDynamic(u.mcpIngestTools)
	return u
}

// mcpStaticTools is every tool that exists whatever is published.
func (u *UI) mcpStaticTools() []mcp.Tool {
	tools := append(mcpReadTools(), mcpEndpointsTools()...)
	tools = append(tools, mcpOperateTools()...)
	return append(tools, u.mcpSQLTools()...)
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
	if u.mcpConfig == nil || u.mcpTokens == nil || u.mcpTools == nil {
		fail(w, http.StatusNotFound, codeNotFound)
		return
	}
	// Counted by token, as a gateway counts its own. A bearer that is no
	// token is "unknown": the label never carries what somebody sent.
	start := time.Now()
	token := "unknown"
	seen := &mcpSeen{}
	rec := &statusWriter{ResponseWriter: w, status: http.StatusOK}
	defer func() {
		if u.mcpMeter != nil {
			u.mcpMeter.TokenRequest(r.Context(), token, seen.outcomeOr(rec.status), time.Since(start))
		}
	}()
	w = rec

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
	token = p.TokenID
	srv := &mcp.Server{Name: u.mcpConfig.Name, Version: u.version, Instructions: u.mcpConfig.Instructions, Tools: u.mcpTools}
	ctx := context.WithValue(mcp.WithPrincipal(r.Context(), p), mcpSeenKey{}, seen)
	srv.ServeHTTP(w, r.WithContext(ctx))
}

// mcpSeen is what one request to /mcp turned out to be, written by the audit
// of its tool call and read when the request is counted. A tool's refusal is a
// 200 of the protocol, so the status alone would count it as ok.
type mcpSeen struct{ outcome string }

type mcpSeenKey struct{}

// outcomeOr is the tool call's outcome, or the one the status says: ok below
// 400, error from 500, refused between.
func (s *mcpSeen) outcomeOr(status int) string {
	switch {
	case s.outcome != "":
		return s.outcome
	case status >= 500:
		return mcp.OutcomeError
	case status >= 400:
		return mcp.OutcomeRefused
	}
	return mcp.OutcomeOK
}

// statusWriter remembers the status a handler answered with.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (s *statusWriter) WriteHeader(status int) {
	s.status = status
	s.ResponseWriter.WriteHeader(status)
}

// mcpAudit is the audit trail of the tools: one line per call, with who
// called what and how it went, and the NAMES of the arguments. Their values
// stay out, except those a tool marks (mcp.Tool.Audit).
func (u *UI) mcpAudit(ctx context.Context, c mcp.Call) {
	if seen, ok := ctx.Value(mcpSeenKey{}).(*mcpSeen); ok {
		seen.outcome = c.Outcome
	}
	attrs := []any{"token", c.Principal.TokenID, "token_name", c.Principal.Name, "tool", c.Tool, "group", string(c.Group),
		"outcome", c.Outcome, "ms", c.Elapsed.Milliseconds(), "args", c.Args}
	names := make([]string, 0, len(c.Audited))
	for name := range c.Audited {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		attrs = append(attrs, "arg."+name, c.Audited[name])
	}
	if c.Err != nil {
		u.log.Error("mcp call", append(attrs, "error", c.Err)...)
		return
	}
	u.log.Info("mcp call", attrs...)
}

func mcpUnauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	fail(w, http.StatusUnauthorized, codeSignInRequired)
}

// mcpRoutesRegistered holds the tool tables to the engine's routes: a tool
// whose route is not in mux is an error, so a route that is renamed or removed
// takes its tool along in the same change instead of leaving one that always
// answers 404.
func mcpRoutesRegistered(mux *http.ServeMux, tools []mcp.Tool) error {
	for _, t := range tools {
		if _, pattern := mux.Handler(t.Route.Probe()); pattern != t.Route.Pattern() {
			return fmt.Errorf("mcp: tool %s names the route %q, which is not registered", t.Name, t.Route.Pattern())
		}
	}
	return nil
}

// mcpDispatch runs a tool: its route, asked of the engine's own mux in this
// process, as the operator "mcp:<token name>". A tool adds no behavior of its
// own, so an agent gets what the console gets, refusals included: a status
// that is not a success comes back as the route's body, marked isError.
//
// THE TOOL'S ROUTE AND NO OTHER. The request is checked against the mux
// before it is served: whatever the arguments are, the handler that runs is
// the one the tool was registered with. That is what makes a token's scopes
// mean something, since the inner request carries an operator and goes
// through neither the Gate nor the cross-site check.
func (u *UI) mcpDispatch(ctx context.Context, p mcp.Principal, t mcp.Tool, args json.RawMessage) (mcp.Result, error) {
	req, err := t.Route.Request(auth.ActingAs(ctx, "mcp:"+p.Name), args)
	if err != nil {
		return mcp.Result{}, err
	}
	if _, pattern := u.mux.Handler(req); pattern != t.Route.Pattern() {
		u.log.Error("mcp: a call did not reach its tool's route", "tool", t.Name, "route", t.Route.Pattern(), "reached", pattern)
		return mcp.Result{}, fmt.Errorf("mcp: tool %s reached %q, not its route", t.Name, pattern)
	}
	rec := &mcpCapture{header: http.Header{}, status: http.StatusOK}
	u.mux.ServeHTTP(rec, req)
	if rec.over {
		// Too large to hold, let alone to cut by rows.
		return mcp.TooLarge(rec.size, mcpCaptureBytes), nil
	}
	text := strings.TrimSpace(rec.body.String())
	if text == "" {
		// A route that answers with a status alone (a 204) still tells the
		// agent something: say which, so silence is not read as a failure.
		text = fmt.Sprintf(`{"status":%d}`, rec.status)
	}
	return mcp.Result{Text: text, IsError: rec.status >= 300, Status: rec.status}, nil
}

// mcpCaptureBytes is the most of a route's answer the engine holds in memory
// for one tool call. It is well over the ceiling of what a tool may answer
// (mcp.yml, at most 1 MiB): a list over that ceiling is read whole so it can
// be cut by rows, and this bounds what "whole" may cost.
const mcpCaptureBytes = 16 << 20

// mcpCapture is the ResponseWriter of an inner request: the status and the
// body, kept for the tool's answer.
type mcpCapture struct {
	header http.Header
	status int
	wrote  bool
	body   bytes.Buffer
	// size is every byte the route wrote; over is set once it passed
	// mcpCaptureBytes, and the body is dropped from then on.
	size int
	over bool
}

func (c *mcpCapture) Header() http.Header { return c.header }

func (c *mcpCapture) WriteHeader(status int) {
	if !c.wrote {
		c.status, c.wrote = status, true
	}
}

func (c *mcpCapture) Write(b []byte) (int, error) {
	c.wrote = true
	c.size += len(b)
	if c.over || c.size > mcpCaptureBytes {
		// The handler is told the write worked: it is not its mistake.
		c.over = true
		c.body.Reset()
		return len(b), nil
	}
	return c.body.Write(b)
}
