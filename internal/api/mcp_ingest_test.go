package api_test

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"brevis.sh/brevis/internal/api"
	"brevis.sh/brevis/internal/domain/catalog"
	"brevis.sh/brevis/internal/infrastructure/ingestcall"
	"brevis.sh/brevis/internal/infrastructure/postgres"
)

const clickSchema = `{"properties":{"event_id":{"maxLength":8,"type":"string"},"kind":{"enum":["view","buy"],"type":"string"}},"required":["event_id"],"type":"object"}`

// ingestStream is a published stream as the engine keeps it: its settings.
func ingestStream(gateway, name, format string, more ...catalog.ManifestField) postgres.PublishedStream {
	fields := []catalog.ManifestField{{Path: "name", Value: name}, {Path: "format", Value: format}}
	sink := catalog.ManifestField{Path: "sink.type", Value: "pubsub"}
	for _, f := range more {
		if f.Path == sink.Path {
			sink = f
			continue
		}
		fields = append(fields, f)
	}
	return postgres.PublishedStream{Gateway: gateway, Name: name, Path: "/v1/" + name, Fields: append(fields, sink)}
}

func asTool(description string) catalog.ManifestField {
	return catalog.ManifestField{Path: "mcp.description", Value: description}
}

// mcpIngest is an engine that can send to the gateway "edge" at gatewayURL,
// with one mcp token of the given scopes.
func mcpIngest(t *testing.T, gatewayURL string, log *slog.Logger, scopes []string, streams ...postgres.PublishedStream) *api.Server {
	t.Helper()
	sends, err := ingestcall.New("edge="+gatewayURL, "engine-key")
	if err != nil {
		t.Fatal(err)
	}
	ui := dataUI(catalogFake{}).WithStreams(streamsFake(streams)).WithIngest(sends)
	if log != nil {
		ui = ui.WithLogger(log)
	}
	return mcpEngineOf(t, ui, mcpConfig(t, "name: brevis\ntools:\n  ingest: true\n  streams: true\n"), mcpTokens{scopes: scopes})
}

// A STREAM WITH AN `mcp:` BLOCK IS A TOOL, named for its gateway and itself,
// taking one event or a list as its format reads them, each event held to the
// schema its owner wrote. A stream with no block is never one.
func TestMCPAStreamWithAnMCPBlockIsATool(t *testing.T) {
	var log bytes.Buffer
	s := mcpIngest(t, "http://127.0.0.1:1", slog.New(slog.NewTextHandler(&log, nil)), []string{"ingest"},
		ingestStream("edge", "clicks", "json", asTool("Record one click."), catalog.ManifestField{Path: "mcp.input_schema", Value: clickSchema},
			catalog.ManifestField{Path: "identity.source_key", Value: "event_id"}),
		ingestStream("edge", "orders", "ndjson", asTool("Record orders.")),
		ingestStream("edge", "tables", "array", asTool("Land rows."), catalog.ManifestField{Path: "sink.type", Value: "auto_table"}),
		ingestStream("edge", "private", "json"),
		ingestStream("far", "clicks", "json", asTool("Record one click, elsewhere.")),
		ingestStream("edge", "odd", "json", asTool("Record."), catalog.ManifestField{Path: "mcp.input_schema", Value: `{"type":"object","oneOf":[]}`}),
	)
	tools := mcpListed(t, s)
	if len(tools) != 3 {
		t.Fatalf("%d tools: %v; want clicks, orders and tables of the gateway this engine reaches", len(tools), tools)
	}
	if !strings.Contains(log.String(), "/v1/odd") || !strings.Contains(log.String(), "cannot be enforced") {
		t.Errorf("the stream whose schema cannot be enforced was not logged:\n%s", log.String())
	}

	clicks := tools["ingest_edge_clicks"]
	schema, _ := json.Marshal(clicks["inputSchema"])
	want := `{"additionalProperties":false,"properties":{"event":{"additionalProperties":false,"properties":{` +
		`"event_id":{"maxLength":8,"type":"string"},"kind":{"enum":["view","buy"],"type":"string"}},"required":["event_id"],"type":"object"}},` +
		`"required":["event"],"type":"object"}`
	if clicks["description"] != "Record one click." || string(schema) != want {
		t.Errorf("clicks = %v\nschema %s\nwant   %s", clicks["description"], schema, want)
	}
	// With an identity the same event sent twice is one record.
	if h := clicks["annotations"].(map[string]any); h["readOnlyHint"] != false || h["idempotentHint"] != true || h["destructiveHint"] != false {
		t.Errorf("clicks' hints = %v", h)
	}

	orders, _ := json.Marshal(tools["ingest_edge_orders"]["inputSchema"])
	if string(orders) != `{"additionalProperties":false,"properties":{"events":{"description":"The events to send, 1 to 100.",`+
		`"items":{"additionalProperties":true,"properties":{},"type":"object"},"maxItems":100,"type":"array"}},"required":["events"],"type":"object"}` {
		t.Errorf("orders' schema = %s", orders)
	}
	if h := tools["ingest_edge_orders"]["annotations"].(map[string]any); h["idempotentHint"] != false {
		t.Errorf("orders has no identity and says a repeat is safe: %v", h)
	}

	// auto_table: the event names its table and may say DELETE.
	tables := tools["ingest_edge_tables"]
	if h := tables["annotations"].(map[string]any); h["destructiveHint"] != true || !strings.Contains(tables["description"].(string), "table_name") {
		t.Errorf("tables = %v, hints %v", tables["description"], h)
	}
}

// THE EVENT TAKES THE ROAD OF ANY PRODUCER'S: the stream's path, in the
// stream's format, with the engine's key. What the schema refuses never
// leaves the engine.
func TestMCPAnIngestToolPostsInTheStreamsFormat(t *testing.T) {
	var path, sent, key string
	calls := 0
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		path, sent, key = r.URL.Path, string(body), r.Header.Get("Authorization")
		calls++
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"accepted":2,"rejected":null}`))
	}))
	defer gw.Close()
	s := mcpIngest(t, gw.URL, nil, []string{"ingest"},
		ingestStream("edge", "clicks", "json", asTool("Record one click."), catalog.ManifestField{Path: "mcp.input_schema", Value: clickSchema}),
		ingestStream("edge", "orders", "ndjson", asTool("Record orders.")),
		ingestStream("edge", "rows", "array", asTool("Record rows.")))

	for tool, c := range map[string]struct{ args, path, body string }{
		"ingest_edge_clicks": {`{"event":{"event_id":"a1","kind":"buy"}}`, "/v1/clicks", `{"event_id":"a1","kind":"buy"}`},
		"ingest_edge_orders": {`{"events":[{"id":1},{"id":2}]}`, "/v1/orders", `{"id":1}` + "\n" + `{"id":2}` + "\n"},
		"ingest_edge_rows":   {`{"events":[{"id":1},{"id":2}]}`, "/v1/rows", `[{"id":1},{"id":2}]`},
	} {
		out, isError := mcpTool(t, s, tool, c.args)
		if isError || out["status"] != float64(202) || out["accepted"] != float64(2) {
			t.Errorf("%s: answer %v, error %v", tool, out, isError)
		}
		if path != c.path || sent != c.body || key != "Bearer engine-key" {
			t.Errorf("%s: the gateway got %s %q with %q; want %s %q", tool, path, sent, key, c.path, c.body)
		}
	}

	calls = 0
	for name, call := range map[string][2]string{
		"an event off its schema":     {"ingest_edge_clicks", `{"event":{"event_id":"a1","kind":"sell"}}`},
		"a field nobody declared":     {"ingest_edge_clicks", `{"event":{"event_id":"a1","user":"x"}}`},
		"a list where one event goes": {"ingest_edge_clicks", `{"events":[{"event_id":"a1"}]}`},
		"an event that is no object":  {"ingest_edge_orders", `{"events":["a"]}`},
		"more events than one call":   {"ingest_edge_orders", `{"events":[` + strings.Repeat(`{},`, 100) + `{}]}`},
	} {
		refused := rpc(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+call[0]+`","arguments":`+call[1]+`}}`)
		if e, _ := refused["error"].(map[string]any); e == nil || e["code"] != float64(-32602) {
			t.Errorf("%s: %v; want invalid params", name, refused)
		}
	}
	if out, isError := mcpTool(t, s, "ingest_edge_orders", `{"events":[]}`); !isError || out["error"] != "invalid_request" {
		t.Errorf("no events = %v, error %v", out, isError)
	}
	if calls != 0 {
		t.Errorf("%d refused requests reached the gateway", calls)
	}
}

// A full buffer is the gateway's 503: an error result that says how long to
// wait, and a gateway that is down is the engine's own refusal.
func TestMCPAnIngestToolRelaysTheGatewaysRefusal(t *testing.T) {
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "2")
		http.Error(w, "this stream's buffer is full", http.StatusServiceUnavailable)
	}))
	s := mcpIngest(t, gw.URL, nil, []string{"ingest"}, ingestStream("edge", "orders", "array", asTool("Record orders.")))
	out, isError := mcpTool(t, s, "ingest_edge_orders", `{"events":[{"id":1}]}`)
	if !isError || out["status"] != float64(503) || out["retryAfterSeconds"] != float64(2) || out["error"] != "this stream's buffer is full" {
		t.Errorf("a full buffer = %v, error %v", out, isError)
	}
	gw.Close()
	if out, isError := mcpTool(t, s, "ingest_edge_orders", `{"events":[{"id":1}]}`); !isError || out["error"] != "unavailable" {
		t.Errorf("a gateway that is down = %v, error %v", out, isError)
	}
}

// Without the ingest scope there is no stream to write to; and the route
// behind the tools reaches only a stream that asked to be one.
func TestMCPIngestNeedsItsScopeAndTheStreamsConsent(t *testing.T) {
	streams := []postgres.PublishedStream{
		ingestStream("edge", "orders", "array", asTool("Record orders.")), ingestStream("edge", "private", "array")}
	for name := range mcpListed(t, mcpIngest(t, "http://127.0.0.1:1", nil, []string{"streams"}, streams...)) {
		if strings.HasPrefix(name, "ingest_") {
			t.Errorf("%s is listed to a token with no ingest scope", name)
		}
	}

	called := false
	gw := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	defer gw.Close()
	sends, _ := ingestcall.New("edge="+gw.URL, "engine-key")
	mux := http.NewServeMux()
	dataUI(catalogFake{}).WithStreams(streamsFake(streams)).WithIngest(sends).Registrar(mux)
	for _, target := range []string{"/api/ingest/streams/edge/v1/private", "/api/ingest/streams/far/v1/orders", "/api/ingest/streams/edge/v1/ghost"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, target, strings.NewReader(`{"events":[{"id":1}]}`)))
		if rec.Code != http.StatusNotFound || called {
			t.Errorf("%s: %d, the gateway called: %v", target, rec.Code, called)
		}
	}
}
