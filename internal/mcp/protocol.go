package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
)

// ProtocolVersions are the revisions this server speaks, newest first.
var ProtocolVersions = []string{"2025-06-18", "2025-03-26", "2024-11-05"}

// MaxRequestBytes bounds one request body.
const MaxRequestBytes = 1 << 20

// The JSON-RPC 2.0 error codes in use.
const (
	codeParseError     = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	codeInternalError  = -32603
)

// ErrUnknownTool is a tool that does not exist for this caller: one that is
// not registered, one whose group is off, and one the token's scopes do not
// reach are the same answer, so the answer never says that a tool exists.
var ErrUnknownTool = errors.New("mcp: unknown tool")

// ArgsError is arguments off a tool's schema; its text names what is wrong.
type ArgsError struct{ Msg string }

func (e *ArgsError) Error() string { return e.Msg }

// InvalidArgs is an ArgsError saying msg.
func InvalidArgs(msg string) error { return &ArgsError{Msg: msg} }

// Annotations are a tool's hints to the client. Each is always sent: the
// protocol's defaults assume the worst, and a default is not a statement.
type Annotations struct {
	ReadOnly    bool `json:"readOnlyHint"`
	Destructive bool `json:"destructiveHint"`
	Idempotent  bool `json:"idempotentHint"`
	// OpenWorld is false for every tool here: each acts on this deployment.
	OpenWorld bool `json:"openWorldHint"`
}

// Listed is a tool as tools/list describes it.
type Listed struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
	Annotations Annotations     `json:"annotations"`
}

// Result is what a tool answered: text, and whether it is a refusal. A route
// that refused is a Result with IsError, not an error.
type Result struct {
	Text    string
	IsError bool
	// Status is the HTTP status of the route behind the tool, for whoever
	// counts refusals apart from failures; zero when there was none.
	Status int
}

// Tools is the registry the protocol serves.
type Tools interface {
	// List is the tools p can call.
	List(ctx context.Context, p Principal) []Listed
	// Call runs one tool with args, a JSON object. ErrUnknownTool and an
	// *ArgsError are the caller's mistake; any other error is the server's.
	Call(ctx context.Context, p Principal, name string, args json.RawMessage) (Result, error)
}

type principalKey struct{}

// WithPrincipal is ctx carrying who the request acts as.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// PrincipalFrom is the principal WithPrincipal put in ctx.
func PrincipalFrom(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	return p, ok
}

// Server answers the protocol over HTTP. The request's context must carry
// the principal (WithPrincipal): authenticating is the route's job.
type Server struct {
	// Name and Version are serverInfo; Instructions goes in initialize.
	Name, Version, Instructions string
	Tools                       Tools
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	Result  json.RawMessage `json:"result"`
	Error   json.RawMessage `json:"error"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

var nullID = json.RawMessage("null")

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p, ok := PrincipalFrom(r.Context())
	if !ok {
		w.Header().Set("WWW-Authenticate", "Bearer")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		// No GET: there is no server-to-client stream to open.
		w.Header().Set("Allow", http.MethodPost)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxRequestBytes))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			refuse(w, http.StatusRequestEntityTooLarge, nullID, codeInvalidRequest, "Invalid Request: the body is over 1 MiB")
			return
		}
		refuse(w, http.StatusBadRequest, nullID, codeParseError, "Parse error")
		return
	}
	body = bytes.TrimSpace(body)
	if len(body) > 0 && body[0] == '[' {
		// 2025-06-18 took batches out of the protocol.
		refuse(w, http.StatusBadRequest, nullID, codeInvalidRequest, "Invalid Request: batches are not supported")
		return
	}
	var req rpcRequest
	if err := json.Unmarshal(body, &req); err != nil {
		refuse(w, http.StatusBadRequest, nullID, codeParseError, "Parse error")
		return
	}
	id, hasID, ok := requestID(req.ID)
	if !ok {
		refuse(w, http.StatusBadRequest, nullID, codeInvalidRequest, "Invalid Request: id must be a string or a number")
		return
	}
	answerID := nullID
	if hasID {
		answerID = id
	}
	if req.JSONRPC != "2.0" {
		refuse(w, http.StatusBadRequest, answerID, codeInvalidRequest, `Invalid Request: jsonrpc must be "2.0"`)
		return
	}
	if req.Method == "" {
		if hasID && (req.Result != nil || req.Error != nil) {
			// A client's answer; this server asks nothing, so nothing waits for it.
			w.WriteHeader(http.StatusAccepted)
			return
		}
		refuse(w, http.StatusBadRequest, answerID, codeInvalidRequest, "Invalid Request: no method")
		return
	}
	if !hasID {
		// A notification: taken, and never answered.
		w.WriteHeader(http.StatusAccepted)
		return
	}
	result, rerr := s.handle(r.Context(), p, req)
	if rerr != nil {
		refuse(w, http.StatusOK, id, rerr.Code, rerr.Message)
		return
	}
	write(w, http.StatusOK, rpcResponse{JSONRPC: "2.0", ID: id, Result: result})
}

// requestID reads an id: absent (a notification), or a string or a number.
func requestID(raw json.RawMessage) (id json.RawMessage, has, ok bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil, false, true
	}
	if raw[0] == '"' || raw[0] == '-' || (raw[0] >= '0' && raw[0] <= '9') {
		return raw, true, true
	}
	return nil, false, false
}

func (s *Server) handle(ctx context.Context, p Principal, req rpcRequest) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		return s.initialize(req.Params), nil
	case "ping":
		return struct{}{}, nil
	case "tools/list":
		tools := s.Tools.List(ctx, p)
		if tools == nil {
			tools = []Listed{}
		}
		return map[string]any{"tools": tools}, nil
	case "tools/call":
		return s.call(ctx, p, req.Params)
	}
	return nil, &rpcError{codeMethodNotFound, "Method not found: " + req.Method}
}

func (s *Server) initialize(params json.RawMessage) any {
	var in struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	_ = json.Unmarshal(params, &in)
	// The client's revision when this server speaks it, the newest one this
	// server speaks when not: the client then stays or leaves.
	version := ProtocolVersions[0]
	for _, v := range ProtocolVersions {
		if v == in.ProtocolVersion {
			version = v
		}
	}
	out := map[string]any{
		"protocolVersion": version,
		"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
		"serverInfo":      map[string]any{"name": s.Name, "version": s.Version},
	}
	if s.Instructions != "" {
		out["instructions"] = s.Instructions
	}
	return out
}

type textContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type callResult struct {
	Content []textContent `json:"content"`
	IsError bool          `json:"isError"`
}

func (s *Server) call(ctx context.Context, p Principal, params json.RawMessage) (any, *rpcError) {
	var in struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(params, &in); err != nil && len(params) > 0 {
		return nil, &rpcError{codeInvalidParams, "Invalid params: params must be an object"}
	}
	if in.Name == "" {
		return nil, &rpcError{codeInvalidParams, "Invalid params: name is required"}
	}
	args := bytes.TrimSpace(in.Arguments)
	if len(args) == 0 || string(args) == "null" {
		args = []byte("{}")
	}
	if args[0] != '{' {
		return nil, &rpcError{codeInvalidParams, "Invalid params: arguments must be an object"}
	}
	res, err := s.Tools.Call(ctx, p, in.Name, json.RawMessage(args))
	var bad *ArgsError
	switch {
	case errors.Is(err, ErrUnknownTool):
		return nil, &rpcError{codeInvalidParams, "Unknown tool: " + in.Name}
	case errors.As(err, &bad):
		return nil, &rpcError{codeInvalidParams, "Invalid params: " + bad.Msg}
	case err != nil:
		// What broke is the engine's to log; the agent is told that it broke.
		return nil, &rpcError{codeInternalError, "Internal error"}
	}
	return callResult{Content: []textContent{{Type: "text", Text: res.Text}}, IsError: res.IsError}, nil
}

func refuse(w http.ResponseWriter, status int, id json.RawMessage, code int, msg string) {
	write(w, status, rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{code, msg}})
}

func write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
