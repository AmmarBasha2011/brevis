package sdk

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"brevis.sh/brevis/sdk/from"
	core "brevis.sh/brevis/sdk/internal/core"
)

// --- Key e Field ---------------------------------------------------------

func TestKeyJoinsInTheGivenOrder(t *testing.T) {
	// The order and the separator go into the ingestion_id. This test exists to
	// freeze them: if it breaks, the same reading starts landing twice.
	key := Key("latitude", "longitude", "time")
	got, err := key(map[string]any{
		"latitude": -23.55, "longitude": -46.63, "time": "2026-01-01T00:00",
	})
	if err != nil {
		t.Fatalf("Key: %v", err)
	}
	if got != "-23.55|-46.63|2026-01-01T00:00" {
		t.Errorf("Key = %q", got)
	}
}

func TestKeyAddsNoDecimalsToAnInteger(t *testing.T) {
	// JSON delivers every number as float64. An id of 42 becoming "42.0"
	// would change ingestion_id across the whole base.
	got, err := Key("id")(map[string]any{"id": float64(42)})
	if err != nil {
		t.Fatal(err)
	}
	if got != "42" {
		t.Errorf("Key = %q, expected \"42\"", got)
	}
}

func TestKeyFailsOnAMissingField(t *testing.T) {
	_, err := Key("id")(map[string]any{"other": 1})
	if err == nil {
		t.Fatal("a missing field must be an error, not a short key")
	}
	if !strings.Contains(err.Error(), `"id"`) || !strings.Contains(err.Error(), "other") {
		t.Errorf("the error must name the field and list what is available: %v", err)
	}
}

func TestFieldReadsATimestamp(t *testing.T) {
	got, err := Field("time")(map[string]any{"time": "2026-01-01T00:00"})
	if err != nil {
		t.Fatal(err)
	}
	if got != "2026-01-01T00:00" {
		t.Errorf("Field = %q", got)
	}
}

// --- Expansores ------------------------------------------------------------

func TestParallelArrays(t *testing.T) {
	doc := map[string]any{
		"latitude":  -23.55,
		"longitude": -46.63,
		"hourly": map[string]any{
			"time":           []any{"h1", "h2"},
			"temperature_2m": []any{20.0, 21.0},
		},
	}

	regs, err := ParallelArrays("hourly", "time", "temperature_2m")(doc)
	if err != nil {
		t.Fatalf("ParallelArrays: %v", err)
	}
	if len(regs) != 2 {
		t.Fatalf("expected 2 records, got %d", len(regs))
	}

	r0 := regs[0].(map[string]any)
	if r0["time"] != "h1" || r0["temperature_2m"] != 20.0 {
		t.Errorf("record 0 = %v", r0)
	}
	// Fields outside the block describe the series and go on every row.
	if r0["latitude"] != -23.55 {
		t.Errorf("latitude should be copied onto every record: %v", r0)
	}
}

func TestParallelArraysRefuseDifferentLengths(t *testing.T) {
	// Pairing by index with different lengths would join the wrong readings.
	_, err := ParallelArrays("h", "a", "b")(map[string]any{
		"h": map[string]any{"a": []any{1, 2, 3}, "b": []any{1}},
	})
	if err == nil {
		t.Fatal("arrays of different lengths must be an error")
	}
}

func TestArrayAt(t *testing.T) {
	regs, err := ArrayAt("data", "results")(map[string]any{
		"data": map[string]any{"results": []any{
			map[string]any{"id": 1.0}, map[string]any{"id": 2.0},
		}},
	})
	if err != nil {
		t.Fatalf("ArrayAt: %v", err)
	}
	if len(regs) != 2 {
		t.Errorf("expected 2, got %d", len(regs))
	}
}

// --- Guardas ---------------------------------------------------------------

func resp(status int, body string) Response {
	return core.NewResponse(status, nil, "http://example", []byte(body), false)
}

func TestRejectIf(t *testing.T) {
	guard := RejectIf("error")

	err := guard(resp(200, `{"error": true, "reason": "invalid parameter"}`))
	if err == nil {
		t.Fatal("a 200 flagged with error must be rejected")
	}
	if !strings.Contains(err.Error(), "invalid parameter") {
		t.Errorf("the API's reason must show up: %v", err)
	}
	if !errors.Is(err, ErrRejected) {
		t.Error("a refusal has to be distinguishable from a programming error")
	}

	if err := guard(resp(200, `{"temperature": 20}`)); err != nil {
		t.Errorf("a good response was refused: %v", err)
	}
}

// An HTML error page served with a 200 -- a portal under maintenance, a WAF, a
// proxy -- is exactly the case the guard exists for, and was the only one it
// let through.
func TestRejectIfDoesNotLetANonJSONBodyThrough(t *testing.T) {
	err := RejectIf("error")(resp(200, `<html><body>Under maintenance</body></html>`))
	if err == nil {
		t.Fatal("a body that is not JSON has to be refused, not accepted")
	}
	if !strings.Contains(err.Error(), "not a JSON object") {
		t.Errorf("the error must say the response is not JSON: %v", err)
	}
	if !errors.Is(err, ErrRejected) {
		t.Error("it is a refusal from the source, not a programming error")
	}
}

func TestRequireFields(t *testing.T) {
	guard := RequireFields("hourly")
	if err := guard(resp(200, `{"daily": {}}`)); err == nil {
		t.Fatal("a payload missing the required field must be rejected")
	}
	if err := guard(resp(200, `{"hourly": {}}`)); err != nil {
		t.Errorf("a correct payload was rejected: %v", err)
	}
}

// --- Secret redaction ------------------------------------------------------

func TestRedactRemovesSecrets(t *testing.T) {
	// An API key in the query string is the common case, and leaking one into
	// pod logs is an incident.
	cases := map[string]string{
		"https://api.x/v1?api_key=SECRET&lat=1": marker,
		"https://api.x/v1?token=SECRET":         marker,
		"https://api.x/v1?MAP_KEY=SECRET":       marker,
	}
	for raw, expected := range cases {
		got := redact(raw)
		if strings.Contains(got, "SECRET") {
			t.Errorf("secret leaked: %s -> %s", raw, got)
		}
		if !strings.Contains(got, expected) {
			t.Errorf("%s -> %s, expected it to contain %s", raw, got, expected)
		}
	}

	// The marker must not come out percent-encoded, or the log is unreadable.
	if got := redact("https://api.x/v1?api_key=X"); strings.Contains(got, "%2A") || strings.Contains(got, "%25") {
		t.Errorf("marker escaped in the log: %s", got)
	}

	// An ordinary parameter must be left alone.
	if got := redact("https://api.x/v1?lat=-23.5"); !strings.Contains(got, "-23.5") {
		t.Errorf("an ordinary parameter was redacted: %s", got)
	}
}

// --- Extract + Load end to end -----------------------------------------

func openMeteoServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{
			"latitude": -23.55, "longitude": -46.63,
			"hourly": {
				"time": ["2026-01-01T00:00", "2026-01-01T01:00"],
				"temperature_2m": [20.5, 21.0]
			}
		}`)
	}))
}

func TestExtractExpandsAndMaps(t *testing.T) {
	srv := openMeteoServer(t)
	defer srv.Close()

	data, err := Extract(context.Background(), Source{From: from.HTTP{
		URL:     srv.URL,
		Records: records(ParallelArrays("hourly", "time", "temperature_2m")),
	}})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}

	// The whole row is composed in the chain, ingestion_id included. Nothing is
	// stamped afterwards.
	data = Transform(data,
		Compute("provider", func(map[string]any) (any, error) { return "open_meteo", nil }),
		Compute("entity", func(map[string]any) (any, error) { return "hourly_temperature", nil }),
		Compute("source_key", func(r map[string]any) (any, error) {
			return Key("latitude", "longitude", "time")(r)
		}),
		IngestionID("provider", "entity", "source_key", "time"),
	)

	envelopes, err := collect(data, Target{})
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	if len(envelopes) != 2 {
		t.Fatalf("expected 2 readings, got %d", len(envelopes))
	}

	first := envelopes[0].Payload.(map[string]any)
	if first["source_key"] != "-23.55|-46.63|2026-01-01T00:00" {
		t.Errorf("source_key = %q", first["source_key"])
	}
	if first[ColumnIngestionID] == nil || first[ColumnIngestionID] == "" {
		t.Error("the chain did not write ingestion_id")
	}

	secondRun := envelopes[1].Payload.(map[string]any)
	if first[ColumnIngestionID] == secondRun[ColumnIngestionID] {
		t.Error("two different reads collided on the same id")
	}
}

func TestExtractRecordsRefusesBeforeDecoding(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"error": true, "reason": "latitude out of range"}`)
	}))
	defer srv.Close()

	_, err := Extract(context.Background(), Source{From: from.HTTP{
		URL:     srv.URL,
		Records: func(r Response) ([]any, error) { return nil, RejectIf("error")(r) },
	}})
	if err == nil {
		t.Fatal("Records should have rejected a 200 carrying an error")
	}
	// Without this, the error document would land in the warehouse as data.
	if !strings.Contains(err.Error(), "latitude out of range") {
		t.Errorf("the reason must reach the caller: %v", err)
	}
}

// --- Typed errors ---------------------------------------------------------

func TestSourceErrorOnAMissingHost(t *testing.T) {
	_, err := Extract(context.Background(), Source{
		From: from.HTTP{
			URL:         "http://127.0.0.1:1/nothing",
			RetryConfig: &RetryConfig{MaxAttempts: 1},
		},
	})
	if err == nil {
		t.Fatal("expected an error")
	}

	var source *SourceError
	if !errors.As(err, &source) {
		t.Fatalf("expected *SourceError, got %T: %v", err, err)
	}
	if !errors.Is(err, ErrSource) {
		t.Error("errors.Is(err, ErrSource) must work")
	}
}

func TestSourceErrorCarriesTheStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	_, err := Extract(context.Background(), Source{From: from.HTTP{URL: srv.URL}})
	var source *SourceError
	if !errors.As(err, &source) {
		t.Fatalf("expected *SourceError, got %T", err)
	}
	if source.Status != 404 {
		t.Errorf("Status = %d, expected 404", source.Status)
	}
}

// A field that does not exist is a format error: the action is to fix the
// mapping, not to wait and try again. The error now comes from the chain, which
// is where the
// key came to be computed.
func TestFormatErrorOnAMissingKey(t *testing.T) {
	srv := openMeteoServer(t)
	defer srv.Close()

	data, err := Extract(context.Background(), Source{From: from.HTTP{
		URL:     srv.URL,
		Records: records(ParallelArrays("hourly", "time", "temperature_2m")),
	}})
	if err != nil {
		t.Fatal(err)
	}
	data = Transform(data, Compute("source_key", func(r map[string]any) (any, error) {
		return Key("campo_inexistente")(r)
	}))

	_, err = collect(data, Target{})
	var format *FormatError
	if !errors.As(err, &format) {
		t.Fatalf("expected *FormatError, got %T: %v", err, err)
	}
	if !errors.Is(err, ErrFormat) {
		t.Error("errors.Is(err, ErrFormat) must work")
	}
}

// --- Target ---------------------------------------------------------------

// Provenance is required exactly when the SDK is going to stamp an id, and
// not otherwise.
func TestAcceptFiltersVolatileFields(t *testing.T) {
	// generationtime_ms changes on every call: keeping it would make the same
	// reading write a different payload on every run.
	doc := map[string]any{
		"latitude":          -23.55,
		"generationtime_ms": 0.019,
		"hourly":            map[string]any{"time": []any{"h1"}, "temperature_2m": []any{20.0}},
	}

	raw, err := ParallelArrays("hourly", "time", "temperature_2m")(doc)
	if err != nil {
		t.Fatal(err)
	}
	if _, present := raw[0].(map[string]any)["generationtime_ms"]; !present {
		t.Fatal("precondition: ParallelArrays copies every top-level scalar")
	}

	// Only is a Transformer now: it projects a record, it does not expand a
	// document, so it belongs between Extract and Load.
	clean, err := Accept("time", "temperature_2m", "latitude")(raw[0])
	if err != nil {
		t.Fatal(err)
	}

	r := clean.(map[string]any)
	if _, present := r["generationtime_ms"]; present {
		t.Errorf("a volatile field survived the filter: %v", r)
	}
	if len(r) != 3 || r["latitude"] != -23.55 || r["time"] != "h1" {
		t.Errorf("filtered record = %v", r)
	}
}

// --- Drivers ---------------------------------------------------------------

func TestSourceDriverDefaultsToHTTP(t *testing.T) {
	srv := openMeteoServer(t)
	defer srv.Close()

	// An empty Driver must not be an error: the common case sets nothing.
	if _, err := Extract(context.Background(), Source{From: from.HTTP{URL: srv.URL}}); err != nil {
		t.Fatalf("an empty Driver should default to HTTP: %v", err)
	}
	if _, err := Extract(context.Background(), Source{From: from.HTTP{URL: srv.URL}}); err != nil {
		t.Fatalf("DriverHTTP: %v", err)
	}
}

// An unimplemented source used to be a runtime error on Source.Driver. Now
// the driver is a value, so there is no field to write a wrong name into --
// it is a compile error, which is strictly better. What can still go wrong is
// forgetting the driver entirely.
func TestSourceRefusesNoDriver(t *testing.T) {
	_, err := Extract(context.Background(), Source{})
	if err == nil {
		t.Fatal("a Source with no From has nowhere to read from")
	}
	for _, want := range []string{"Source.From", "from.HTTP"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error should say what to pass (%q): %v", want, err)
		}
	}
}

func TestTargetRefusesNoDriver(t *testing.T) {
	err := Target{}.validate()
	if err == nil {
		t.Fatal("a Target with no To has nowhere to write to")
	}
	// "to.BigQuery" left the message because that type has not existed since
	// v0.19.0, when BigQuery became to/bigquery.Table. An error's suggestion
	// pointing at a removed API sends the consumer looking for something that is
	// not there -- and this test was pinning exactly that.
	for _, want := range []string{"Target.To", "bigquery.Table"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error should say what to pass (%q): %v", want, err)
		}
	}
}

func TestResultCountsPagesWalked(t *testing.T) {
	hits := 0
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if hits < 3 {
			w.Header().Set("Link", fmt.Sprintf(`<%s/?page=%d>; rel="next"`, srv.URL, hits+1))
		}
		_, _ = fmt.Fprintf(w, `{"id": %d}`, hits)
	}))
	defer srv.Close()

	data, err := Extract(context.Background(), Source{From: from.HTTP{URL: srv.URL, FollowLinks: true}})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := collect(data, Target{}); err != nil {
		t.Fatal(err)
	}

	if data.stats.Pages != 3 {
		t.Errorf("Pages = %d, walked %d", data.stats.Pages, hits)
	}
	if data.stats.Attempts != 3 {
		t.Errorf("Attempts = %d, expected one per page with no retries", data.stats.Attempts)
	}
}

func TestResultCountsRetriedAttempts(t *testing.T) {
	// Attempts above Pages is the signal that the source was flaky. It only
	// carries that meaning if retries are actually counted.
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if hits == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = fmt.Fprint(w, `{"id": 1}`)
	}))
	defer srv.Close()

	data, err := Extract(context.Background(), Source{
		From: from.HTTP{
			URL: srv.URL,
			RetryConfig: &RetryConfig{
				MaxAttempts: 3, InitialBackoff: time.Millisecond,
				MaxBackoff: time.Millisecond, JitterFraction: 0.1,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := collect(data, Target{}); err != nil {
		t.Fatal(err)
	}

	if data.stats.Pages != 1 {
		t.Errorf("Pages = %d, expected 1", data.stats.Pages)
	}
	if data.stats.Attempts != 2 {
		t.Errorf("Attempts = %d, expected 2 (the 503 and the retry)", data.stats.Attempts)
	}
}

func TestTransformKeepsTheCounters(t *testing.T) {
	// Transform rebuilds Data; dropping the stats there would silently zero
	// the counters for every pipeline that transforms.
	srv := openMeteoServer(t)
	defer srv.Close()

	data, err := Extract(context.Background(), Source{From: from.HTTP{
		URL:     srv.URL,
		Records: records(ParallelArrays("hourly", "time", "temperature_2m")),
	}})
	if err != nil {
		t.Fatal(err)
	}

	data = Transform(data, Accept("time", "temperature_2m", "latitude"))
	if _, err := collect(data, Target{}); err != nil {
		t.Fatal(err)
	}

	if data.stats == nil || data.stats.Pages != 1 || data.stats.Attempts != 1 {
		t.Errorf("Transform lost the counters: %+v", data.stats)
	}
}

// --- Removed surface -------------------------------------------------------

func TestTheDefaultNamespacesIngestionIDDoesNotChange(t *testing.T) {
	// This test used to be called "NamespaceIsNotConfigurable", which went false
	// in v0.38.0: sdk.Namespace chooses another one. What it has ALWAYS asserted
	// still holds and is what matters -- the default's value, which is what
	// whoever already wrote has in the table.
	//
	// WithMetadataNamespace, before that, was accepted, validated, defaulted --
	// and then IGNORED: whoever set it got identical ids and believed the
	// opposite. It was removed, and that is why today's configuration goes in
	// through a path the test above proves is used.
	env := Envelope{
		Provider: "gov", Entity: "tx", SourceKey: "k1", RecordTS: "2026-01-01T00:00:00Z",
	}
	id, err := env.IngestionID()
	if err != nil {
		t.Fatal(err)
	}
	// Computed with Python, which is the whole point of the contract:
	//
	//	ns = uuid.UUID("e3a4f8c0-1b9d-4ea0-9c2e-77f6a6c4a4d7")
	//	uuid.uuid5(ns, "gov|tx|k1|2026-01-01T00:00:00Z")
	const fromPython = "93460f64-f56f-5209-a86e-6de9db9fd916"
	if id != fromPython {
		t.Errorf("ingestion_id = %s\nwant        = %s\nchanging this breaks every row already loaded", id, fromPython)
	}
}

func TestDataStatsIsReadableWithoutLoad(t *testing.T) {
	// A dry run, a validation pass, or an extract feeding something other
	// than Load still has to be able to see whether the source was flaky.
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if hits == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = fmt.Fprint(w, `{"id": 1}`)
	}))
	defer srv.Close()

	data, err := Extract(context.Background(), Source{
		From: from.HTTP{
			URL: srv.URL,
			RetryConfig: &RetryConfig{
				MaxAttempts: 3, InitialBackoff: time.Millisecond,
				MaxBackoff: time.Millisecond, JitterFraction: 0.1,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, err := range data.Records {
		if err != nil {
			t.Fatalf("reading: %v", err)
		}
	}

	stats := data.Stats()
	if stats.Pages != 1 || stats.Attempts != 2 {
		t.Errorf("Stats() = %+v, expected 1 page and 2 attempts", stats)
	}

	// Must not panic on a nil Data or one that never ran.
	var none *Data
	// reflect.DeepEqual and not ==: Stats gained a slice in v0.39.0, and a
	// struct with a slice is not comparable.
	if !reflect.DeepEqual(none.Stats(), Stats{}) {
		t.Error("Stats() on a nil Data should be the zero value")
	}
}

func TestEveryCoreOptionIsReachable(t *testing.T) {
	// The low-level options live in an internal package: without a re-export
	// here they exist and no consumer can call them. Three had shipped that
	// way -- WithCreateSQL, WithPartitionExpiration and
	// WithRequirePartitionFilter -- which is the same defect as a field that
	// does nothing, only harder to notice because the compiler is happy.
	//
	// Reading types.go is the only way to check: a compile-time reference
	// would be the very thing being tested.
	src, err := os.ReadFile("types.go")
	if err != nil {
		t.Fatal(err)
	}
	core, err := os.ReadFile(filepath.Join("internal", "core", "types.go"))
	if err != nil {
		t.Fatal(err)
	}

	declared := regexp.MustCompile(`(?m)^func (With[A-Za-z]+)\(`).FindAllStringSubmatch(string(core), -1)
	if len(declared) == 0 {
		t.Fatal("found no With* options in core; has the file moved?")
	}

	for _, m := range declared {
		name := m[1]
		if !regexp.MustCompile(`\b` + name + `\s*=\s*core\.` + name + `\b`).Match(src) {
			t.Errorf("core.%s is not re-exported in types.go, so no consumer can call it", name)
		}
	}
}

// --- the payload is the caller's, not the SDK's -------------------------

// With Metadata off the SDK has nothing to build out of the payload, so
// it must not read one field out of it. Proved with selectors that fail if
// they are ever called: a selector that runs is a selector whose failure can
// sink a load the caller never asked the SDK to inspect.
func TestEvery2xxReachesRecords(t *testing.T) {
	cases := []struct {
		status int
		body   string
		lines  int
	}{
		{200, `[{"a":1},{"a":2}]`, 2},
		{201, `[{"a":1}]`, 1},
		{204, ``, 0},
		{206, `[{"a":1}]`, 1},
	}

	for _, c := range cases {
		t.Run(fmt.Sprint(c.status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(c.status)
				_, _ = fmt.Fprint(w, c.body)
			}))
			defer srv.Close()

			seen := 0
			data, err := Extract(context.Background(), Source{From: from.HTTP{
				URL: srv.URL,
				Records: func(r Response) ([]any, error) {
					seen = r.Status
					if len(r.Bytes()) == 0 {
						return nil, nil // empty window
					}
					var docs []any
					return docs, r.JSON(&docs)
				},
			}})
			if err != nil {
				t.Fatalf("http %d brought the run down: %v", c.status, err)
			}
			if seen != c.status {
				t.Errorf("Records saw status %d, want %d", seen, c.status)
			}

			n := 0
			for _, err := range data.Records {
				if err != nil {
					t.Fatalf("iteration: %v", err)
				}
				n++
			}
			if n != c.lines {
				t.Errorf("http %d yielded %d records, want %d", c.status, n, c.lines)
			}
		})
	}
}

// A non-2xx stays as it was: an error with the status and the body.
func TestANon2xxStillFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(404)
		_, _ = fmt.Fprint(w, `does not exist`)
	}))
	defer srv.Close()

	called := false
	_, err := Extract(context.Background(), Source{From: from.HTTP{
		URL:     srv.URL,
		Records: func(Response) ([]any, error) { called = true; return nil, nil },
	}})
	if err == nil {
		t.Fatal("a 404 has to fail")
	}
	if called {
		t.Error("a non-2xx is not a success response; Records must not see it")
	}
	var se *SourceError
	if !errors.As(err, &se) || se.Status != 404 {
		t.Errorf("the status must reach the caller: %v", err)
	}
}

// A refusal from the source and a programming error ask different things of
// whoever is on call, so they have to be distinguishable.
func TestARejectionIsDistinctFromAProgrammingError(t *testing.T) {
	refused := Reject("open-meteo refused: %s", "invalid latitude")
	if !errors.Is(refused, ErrRejected) {
		t.Error("Reject has to match errors.Is(err, ErrRejected)")
	}
	if !strings.Contains(refused.Error(), "invalid latitude") {
		t.Errorf("the reason must survive: %v", refused)
	}

	if errors.Is(fmt.Errorf("nil map"), ErrRejected) {
		t.Error("an ordinary error must not pass as a refusal")
	}

	var r *Rejection
	if !errors.As(refused, &r) {
		t.Error("Rejection has to be reachable by errors.As")
	}
}

// And the rejection survives the crossing of the extract, which is where it
// needs to
// arrive to become a log line and an alert.
func TestTheRejectionSurvivesTheExtract(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"error":true,"reason":"latitude out of range"}`)
	}))
	defer srv.Close()

	_, err := Extract(context.Background(), Source{From: from.HTTP{
		URL:     srv.URL,
		Records: func(r Response) ([]any, error) { return nil, RejectIf("error")(r) },
	}})
	if err == nil {
		t.Fatal("the refusal did not arrive")
	}
	if !errors.Is(err, ErrRejected) {
		t.Errorf("the refusal lost its type in transit: %T %v", err, err)
	}
	if !strings.Contains(err.Error(), "latitude out of range") {
		t.Errorf("the vendor's reason was lost: %v", err)
	}
}

// Records and DataKey answer the same question, and with Records the DataKey
// would never be read -- a field that does nothing is worse than an error.
func TestRecordsWithDataKeyIsRefused(t *testing.T) {
	_, err := Extract(context.Background(), Source{From: from.HTTP{
		URL:     "http://example.invalid",
		DataKey: "results",
		Records: func(Response) ([]any, error) { return nil, nil },
	}})
	if err == nil {
		t.Fatal("Records together with DataKey would leave DataKey with no effect")
	}
	for _, want := range []string{"Reading", "DataKey", "results"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error does not mention %q: %v", want, err)
		}
	}
}

// A body that is not what was expected is the source sending something that is
// not data, and that holds when the fetcher calls the decoders directly too --
// which is what the spec's own example does.
func TestDecodingTheWrongBodyIsARejection(t *testing.T) {
	r := resp(200, `<html>Under maintenance</html>`)

	_, err := r.Object()
	if err == nil {
		t.Fatal("HTML is not a JSON object")
	}
	if !errors.Is(err, ErrRejected) {
		t.Errorf("Object() returned an ordinary error, not a refusal: %T %v", err, err)
	}

	var docs []any
	if err := r.JSON(&docs); err == nil {
		t.Fatal("HTML is not the expected JSON")
	} else if !errors.Is(err, ErrRejected) {
		t.Errorf("JSON() returned an ordinary error, not a refusal: %T %v", err, err)
	}
}

// records adapts an Expander for the Records field, which is where the decision
// of "what this response carries" lives.
func records(e Expander) func(Response) ([]any, error) {
	return func(r Response) ([]any, error) {
		doc, err := r.Object()
		if err != nil {
			return nil, err
		}
		return e(doc)
	}
}

// Merging the landing layout needs DedupKey, and without it there is no
// merge at all.
//
// The driver matches on `ingestion_id` unless told otherwise, and the
// layout's column is `brevis_ingestion_id`. Everything below Target has
// carried DedupKey since it was added for exactly this; Target was the one
// place that dropped it.
func TestTargetCarriesTheDedupKey(t *testing.T) {
	d := Target{
		To:       fakeTarget{},
		Schema:   LandingSchema(LandingOptions{UniqueID: true, Keyed: true}),
		Dedup:    DedupMerge,
		DedupKey: LandingColumnID,
	}
	if err := d.validate(); err != nil {
		t.Fatalf("a declared DedupKey was refused: %v", err)
	}
	if got := d.options(RunContext{}).DedupKey; got != LandingColumnID {
		t.Errorf("WriteOptions.DedupKey is %q, want %q -- the field exists on "+
			"Target and every driver reads it, and the fold between them is "+
			"the only place it can be lost", got, LandingColumnID)
	}
}

// Empty is today's behavior, exactly: the drivers default to ingestion_id.
func TestAnEmptyDedupKeyChangesNothing(t *testing.T) {
	d := Target{To: fakeTarget{}, Columns: []string{"ingestion_id", "id"}, Dedup: DedupMerge}
	if err := d.validate(); err != nil {
		t.Fatalf("a Target with no DedupKey was refused: %v", err)
	}
	if got := d.options(RunContext{}).DedupKey; got != "" {
		t.Errorf("WriteOptions.DedupKey is %q for a Target that named none", got)
	}
}

// A DedupKey nothing declares is refused, naming both sides.
//
// core.DedupKeyOf validates that the name is a legal identifier, not that it
// exists -- so a typo would merge on a column that is not there. The check
// belongs where the declaration is, which is the shape PartitionBy already
// uses one field up.
func TestADedupKeyNothingDeclaresIsRefused(t *testing.T) {
	for _, c := range []struct {
		name string
		d    Target
	}{
		{"schema", Target{
			To:       fakeTarget{},
			Schema:   LandingSchema(LandingOptions{}),
			DedupKey: "brevis_ingestionid", // the typo
		}},
		{"columns", Target{
			To:       fakeTarget{},
			Columns:  []string{"ingestion_id", "id"},
			DedupKey: "ingestionid",
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := c.d.validate()
			if err == nil {
				t.Fatal("a DedupKey the declaration does not carry was accepted: " +
					"the merge would match on a column that is not there")
			}
			for _, want := range []string{"DedupKey", c.d.DedupKey} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal does not name %q: %v", want, err)
				}
			}
		})
	}
}

// A Target that declares nothing checks nothing, which is the rule the rest
// of this struct already follows.
func TestADedupKeyWithNoDeclarationIsLeftAlone(t *testing.T) {
	d := Target{To: fakeTarget{}, DedupKey: "whatever_the_table_has"}
	if err := d.validate(); err != nil {
		t.Errorf("a Target declaring no columns was refused for its DedupKey: %v", err)
	}
}
