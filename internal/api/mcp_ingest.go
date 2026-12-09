package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"brevis.sh/brevis/internal/infrastructure/ingestcall"
	"brevis.sh/brevis/internal/infrastructure/postgres"
	"brevis.sh/brevis/internal/mcp"
)

// IngestSender posts events to a gateway the engine has an address for.
type IngestSender interface {
	Configured(gateway string) bool
	Send(ctx context.Context, gateway, path, format string, events []json.RawMessage) (ingestcall.Answer, error)
}

// WithIngest lets the engine send events to the gateways the operator listed
// (BREVIS_GATEWAY_URLS), for the streams that asked to be a tool.
func (u *UI) WithIngest(s IngestSender) *UI {
	u.sends = s
	return u
}

const (
	mcpIngestRoute = "/api/ingest/streams/{gateway}/{path...}"
	// maxIngestEvents is how many events one call carries; maxIngestBody
	// bounds what the engine reads. The gateway's own ceiling still applies.
	maxIngestEvents = 100
	maxIngestBody   = 4 << 20
)

// ingestStream is a published stream that asked to be a tool: an `mcp:`
// block in its gateway's file, which reaches the engine as two settings.
type ingestStream struct {
	postgres.PublishedStream
	format, description, sink string
	identity                  bool
	// schema is one event's shape; with none declared, any object.
	schema *mcp.Schema
}

// field is a setting of the stream as text; "" when it has none.
func streamField(s postgres.PublishedStream, path string) string {
	for _, f := range s.Fields {
		if f.Path == path {
			text, _ := f.Value.(string)
			return text
		}
	}
	return ""
}

// asIngest reads the block. ok is false for a stream that has none, and for
// one whose schema this engine cannot enforce: that stream is no tool, and
// err says why.
func asIngest(s postgres.PublishedStream) (ingestStream, bool, error) {
	in := ingestStream{PublishedStream: s, format: streamField(s, "format"), description: streamField(s, "mcp.description"),
		sink: streamField(s, "sink.type"), schema: &mcp.Schema{Type: "object", Open: true}}
	if in.description == "" {
		return in, false, nil
	}
	if in.format == "" {
		in.format = ingestcall.FormatJSON
	}
	for _, f := range s.Fields {
		if strings.HasPrefix(f.Path, "identity.") && f.Value != nil && f.Value != "" {
			in.identity = true
		}
	}
	if raw := streamField(s, "mcp.input_schema"); raw != "" {
		parsed, err := mcp.ParseSchema([]byte(raw))
		if err != nil || parsed.Type != "object" {
			if err == nil {
				err = errors.New("the schema of an event is an object")
			}
			return in, false, err
		}
		in.schema = parsed
	}
	return in, true, nil
}

// ingestStreams is every published stream that is a tool HERE: it asked to
// be, and the engine has an address for its gateway.
func (u *UI) ingestStreams(ctx context.Context) []ingestStream {
	if u.published == nil || u.sends == nil {
		return nil
	}
	all, err := u.published.Streams(ctx)
	if err != nil {
		u.log.Error("mcp: listing the streams for their tools", "error", err)
		return nil
	}
	var out []ingestStream
	for _, s := range all {
		if !u.sends.Configured(s.Gateway) {
			continue
		}
		in, ok, err := asIngest(s)
		if err != nil {
			u.log.Warn("mcp: a stream's input_schema cannot be enforced, so it is no tool",
				"gateway", s.Gateway, "stream", s.Path, "error", err)
		}
		if ok {
			out = append(out, in)
		}
	}
	return out
}

// sendView is the answer of a send: the gateway's own status and counts, or
// its refusal. Always a 200 from the engine, as an endpoint's call is: the
// status inside is the gateway's.
type sendView struct {
	Status   int             `json:"status"`
	Accepted int             `json:"accepted"`
	Rejected json.RawMessage `json:"rejected"`
	Archived int             `json:"archived,omitempty"`
	// RetryAfterSeconds is set when the gateway's buffer was full: sending
	// the same events again after it is safe on a stream with an identity.
	RetryAfterSeconds int    `json:"retryAfterSeconds,omitempty"`
	Error             string `json:"error,omitempty"`
}

// streamSend posts events to a published stream, as any producer does, with
// the engine's key. ONLY a stream that asked to be a tool is reached: the
// `mcp:` block is its owner saying the engine may write there. Body:
// {"event": {...}} or {"events": [{...}, ...]}, each held to the stream's
// input_schema before anything leaves the engine.
func (u *UI) streamSend(w http.ResponseWriter, r *http.Request) {
	gateway, path := r.PathValue("gateway"), "/"+r.PathValue("path")
	var stream *ingestStream
	for _, s := range u.ingestStreams(r.Context()) {
		if s.Gateway == gateway && s.Path == path {
			stream = &s
			break
		}
	}
	if stream == nil {
		ingestMissing(w)
		return
	}
	var body struct {
		Event  json.RawMessage   `json:"event"`
		Events []json.RawMessage `json:"events"`
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxIngestBody))
	if err != nil || json.Unmarshal(raw, &body) != nil {
		fail(w, http.StatusBadRequest, codeInvalidRequest)
		return
	}
	events := body.Events
	if len(body.Event) > 0 {
		events = append([]json.RawMessage{body.Event}, events...)
	}
	single := stream.format == ingestcall.FormatJSON
	if len(events) == 0 || len(events) > maxIngestEvents || (single && len(events) != 1) {
		fail(w, http.StatusBadRequest, codeInvalidRequest)
		return
	}
	for _, e := range events {
		if e = bytes.TrimSpace(e); len(e) == 0 || e[0] != '{' || stream.schema.Validate(e) != nil {
			fail(w, http.StatusBadRequest, codeInvalidRequest)
			return
		}
	}
	got, err := u.sends.Send(r.Context(), gateway, path, stream.format, events)
	if err != nil {
		u.log.Warn("sending events to a stream", "gateway", gateway, "stream", path, "error", err)
		fail(w, http.StatusBadGateway, codeUnavailable)
		return
	}
	u.log.Info("events sent to a stream", "gateway", gateway, "stream", path, "events", len(events), "status", got.Status)
	if got.Rejected == nil {
		got.Rejected = json.RawMessage("null")
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, sendView{Status: got.Status, Accepted: got.Accepted, Rejected: got.Rejected,
		Archived: got.Archived, RetryAfterSeconds: got.RetryAfter, Error: got.Error})
}

// mcpIngestTools is one tool per stream that asked to be one. Read at every
// tools/list and tools/call, so a publish is a tool with no restart.
//
// THE EVENT TAKES THE ROAD OF ANY PRODUCER'S: the stream's hook, identity,
// buffer and dead letter. The gateway sees the engine's key; which agent it
// was is in the engine's audit line, with the token and the tool.
func (u *UI) mcpIngestTools(ctx context.Context) []mcp.Tool {
	var out []mcp.Tool
	for _, s := range u.ingestStreams(ctx) {
		out = append(out, mcpIngestTool(s))
	}
	return out
}

// MCPIngestToolName is the tool a stream is: ingest_<gateway>_<stream>.
func MCPIngestToolName(gateway, stream string) string {
	norm := func(s string) string { return strings.Trim(notToolName.ReplaceAllString(strings.ToLower(s), "_"), "_") }
	return "ingest_" + norm(gateway) + "_" + norm(stream)
}

func mcpIngestTool(s ingestStream) mcp.Tool {
	name := s.Name
	if name == "" {
		name = s.Path
	}
	description := s.description
	autoTable := s.sink == "auto_table"
	if autoTable {
		description += " Each event is an envelope: `table_name`, `operation` (INSERT, UPDATE or DELETE) and `data`. " +
			"The table is created when it does not exist, under the name the event gives."
	}
	in := &mcp.Schema{Type: "object", Properties: map[string]*mcp.Schema{}}
	arg := "events"
	if s.format == ingestcall.FormatJSON {
		arg = "event"
		in.Properties[arg] = s.schema
	} else {
		in.Properties[arg] = &mcp.Schema{Type: "array", Items: s.schema, MaxItems: maxIngestEvents,
			Description: "The events to send, 1 to 100."}
	}
	in.Required = []string{arg}
	return mcp.Tool{
		Name:        MCPIngestToolName(s.Gateway, name),
		Group:       mcp.GroupIngest,
		Description: description,
		Input:       in,
		Route: mcp.Route{Method: "POST", Path: mcpIngestRoute, Body: []string{arg},
			Fixed: map[string]string{"gateway": s.Gateway, "path": s.Path}},
		// Sending twice is safe only where the stream derives each record's
		// id from the event; an auto_table envelope can say DELETE.
		Hints: &mcp.Hints{Idempotent: s.identity, Destructive: autoTable},
		After: mcpEndpointAnswer,
	}
}
