package metrics

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

// t0 sits on a minute boundary so the arithmetic below is readable.
var t0 = time.Unix(1_700_000_040, 0)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newTest(owners ...string) (*Collector, *clock) {
	ck := &clock{t: t0}
	var ts []Target
	for _, o := range owners {
		ts = append(ts, Target{Kind: Gateway, Owner: o, url: "http://x/metrics"})
	}
	return New(Config{Targets: ts, Interval: 5 * time.Second, Now: ck.now}), ck
}

// feed is what scrape does on success: the attempt counts as reachable.
func feed(c *Collector, ck *clock, t *targetState, s []Sample) {
	t.lastTry, t.lastOK, t.lastErr = ck.t, ck.t, ""
	t.ingest(s, ck.t, c.maxGap)
}

func recv(stream string, v float64) Sample {
	return Sample{Name: "brevis_gateway_events_received_total", Labels: map[string]string{"stream": stream, "format": "json"}, Value: v}
}

func val(t *testing.T, c *Collector, want float64, minuteFromEnd int) {
	t.Helper()
	s := c.Snapshot(Gateway, 5, nil)
	got := s.Total.Values["received"]
	i := len(got) - 1 - minuteFromEnd
	if got[i] == nil || *got[i] != want {
		t.Fatalf("minute -%d = %v, want %v (all: %v)", minuteFromEnd, deref(got), want, deref(got))
	}
}

func deref(v []*float64) []any {
	out := make([]any, len(v))
	for i, p := range v {
		if p != nil {
			out[i] = *p
		}
	}
	return out
}

func TestDeltaResetAndNewSeries(t *testing.T) {
	c, ck := newTest("gw")
	tg := c.targets[0]
	feed(c, ck, tg, []Sample{recv("a", 100)}) // baseline: counts nothing
	if s := c.Snapshot(Gateway, 5, nil); s.Owners[0].State != "waiting" {
		t.Fatalf("after the baseline: %+v", s.Owners[0])
	}
	ck.t = t0.Add(5 * time.Second)
	feed(c, ck, tg, []Sample{recv("a", 130)})
	val(t, c, 30, 0)
	// Counter reset: the new value is the increase since the restart.
	ck.t = t0.Add(10 * time.Second)
	feed(c, ck, tg, []Sample{recv("a", 20)})
	val(t, c, 50, 0)
	// A series that was not there before is new and born at zero.
	ck.t = t0.Add(15 * time.Second)
	feed(c, ck, tg, []Sample{recv("a", 20), recv("b", 7)})
	val(t, c, 57, 0)
	// A process restart is seen by its start time even when the counter has
	// already passed its old value.
	start := func(v float64) Sample { return Sample{Name: "process_start_time_seconds", Value: v} }
	ck.t = t0.Add(20 * time.Second)
	feed(c, ck, tg, []Sample{start(1), recv("a", 25)}) // first sight of a start time: not a restart
	val(t, c, 62, 0)
	ck.t = t0.Add(25 * time.Second)
	feed(c, ck, tg, []Sample{start(2), recv("a", 40)}) // restarted AND already past 25
	val(t, c, 102, 0)

	s := c.Snapshot(Gateway, 5, nil)
	if s.Owners[0].State != "ok" {
		t.Fatalf("state %q", s.Owners[0].State)
	}
	if a := find2(s.Entities, "a"); a == nil || !a.Present {
		t.Fatal("entity a missing")
	}
}

func find2(es []Entity, name string) *Entity {
	for i := range es {
		if es[i].Name == name {
			return &es[i]
		}
	}
	return nil
}

func TestRateIsOverTheLastMinuteOfScrapes(t *testing.T) {
	c, ck := newTest("gw")
	tg := c.targets[0]
	feed(c, ck, tg, []Sample{recv("a", 0)})
	for i := 1; i <= 4; i++ {
		ck.t = t0.Add(time.Duration(i) * 5 * time.Second)
		feed(c, ck, tg, []Sample{recv("a", float64(i)*10)}) // 10 events / 5 s
	}
	s := c.Snapshot(Gateway, 5, nil)
	if r := s.Total.Rate["received"]; r == nil || math.Abs(*r-120) > 1e-9 {
		t.Fatalf("rate = %v, want 120/min", r)
	}
	// Silence for longer than the window: the rate is unknown, not 120.
	ck.t = t0.Add(5 * time.Minute)
	s = c.Snapshot(Gateway, 5, nil)
	if s.Total.Rate["received"] != nil {
		t.Fatalf("stale rate kept: %v", *s.Total.Rate["received"])
	}
}

func TestGapIsNotBridged(t *testing.T) {
	c, ck := newTest("gw")
	tg := c.targets[0]
	feed(c, ck, tg, []Sample{recv("a", 0)})
	ck.t = t0.Add(5 * time.Second)
	feed(c, ck, tg, []Sample{recv("a", 5)})
	// Ten minutes without a scrape, then a counter 6000 higher: that is not
	// a spike in one minute, it is an unobserved interval.
	ck.t = t0.Add(10*time.Minute + 5*time.Second)
	feed(c, ck, tg, []Sample{recv("a", 6005)})
	s := c.Snapshot(Gateway, 12, nil)
	last := s.Total.Values["received"]
	if last[len(last)-1] != nil && *last[len(last)-1] != 0 {
		t.Fatalf("spike invented: %v", deref(last))
	}
	if s.Total.Values["received"][5] != nil { // minutes in the middle: nobody watched
		t.Fatalf("unobserved minute reported as a number: %v", deref(last))
	}
	if *s.Total.Values["received"][len(last)-11] != 5 {
		t.Fatalf("what was seen before the gap changed: %v", deref(last))
	}
}

func TestReplicasAreSummedAndRestartAlone(t *testing.T) {
	c, ck := newTest("gw", "gw")
	a, b := c.targets[0], c.targets[1]
	feed(c, ck, a, []Sample{recv("s", 1000)})
	feed(c, ck, b, []Sample{recv("s", 50)})
	ck.t = t0.Add(5 * time.Second)
	feed(c, ck, a, []Sample{recv("s", 1010)})
	feed(c, ck, b, []Sample{recv("s", 5)}) // b restarted
	snap := c.Snapshot(Gateway, 3, nil)
	val(t, c, 15, 0)
	if o := snap.Owners[0]; o.Replicas != 2 || o.Reachable != 2 || o.State != "ok" {
		t.Fatalf("owner: %+v", o)
	}
	// Coverage does not double: two replicas watching the same 5 seconds.
	if got := snap.Total.Covered[len(snap.Total.Covered)-1]; got != 5 {
		t.Fatalf("covered %d s, want 5", got)
	}
	if r := snap.Total.Rate["received"]; r == nil || math.Abs(*r-180) > 1e-9 {
		t.Fatalf("rate %v, want 180/min (15 events in 5 s)", r)
	}
}

func TestMinuteRolloverAndRingWrap(t *testing.T) {
	c, ck := newTest("gw")
	tg := c.targets[0]
	feed(c, ck, tg, []Sample{recv("a", 0)})
	v := 0.0
	// 4 hours of one scrape every 5 s with 1 event: the ring (3 h) wraps.
	for i := 1; i <= 4*720; i++ {
		ck.t = t0.Add(time.Duration(i) * 5 * time.Second)
		v++
		feed(c, ck, tg, []Sample{recv("a", v)})
	}
	s := c.Snapshot(Gateway, Retention, nil)
	vals := s.Total.Values["received"]
	if len(vals) != Retention {
		t.Fatal("window size")
	}
	for i, p := range vals[:Retention-1] {
		if p == nil || *p != 12 {
			t.Fatalf("minute %d = %v, want 12", i, p)
		}
	}
	if s.Window.Start != (ck.t.Unix()/60-Retention+1)*60 {
		t.Fatal("window start")
	}
}

func TestQuantile(t *testing.T) {
	inf := math.Inf(1)
	b := map[float64]float64{0.1: 50, 0.5: 90, 1: 100, inf: 100}
	if q, ok := quantile(b, 0.5); !ok || math.Abs(q-0.1) > 1e-9 {
		t.Fatalf("p50 %v", q)
	}
	if q, _ := quantile(b, 0.95); math.Abs(q-0.75) > 1e-9 {
		t.Fatalf("p95 %v", q)
	}
	over := map[float64]float64{1: 10, inf: 100}
	if q, _ := quantile(over, 0.95); q != 1 {
		t.Fatalf("beyond the last bound: %v", q)
	}
	if _, ok := quantile(map[float64]float64{inf: 0}, 0.5); ok {
		t.Fatal("empty histogram has no percentile")
	}
}

func TestEndpointClassification(t *testing.T) {
	sp := specs[Endpoints]
	cases := []struct {
		s    Sample
		want int
		ok   bool
	}{
		{Sample{Name: "brevis_sql_api_requests_total", Labels: map[string]string{"endpoint": "e", "status": "200"}}, 0, true},
		{Sample{Name: "brevis_sql_api_requests_total", Labels: map[string]string{"endpoint": "e", "status": "429"}}, 1, true},
		{Sample{Name: "brevis_sql_api_requests_total", Labels: map[string]string{"endpoint": "e", "status": "400"}}, 2, true},
		{Sample{Name: "brevis_sql_api_requests_total", Labels: map[string]string{"endpoint": "e", "status": "504"}}, 3, true},
		{Sample{Name: "brevis_sql_api_requests_total", Labels: map[string]string{"endpoint": "-", "status": "401"}}, 0, false},
		{Sample{Name: "brevis_sql_api_cache_requests_total", Labels: map[string]string{"endpoint": "e", "result": "hit"}}, 4, true},
		{Sample{Name: "brevis_sql_api_cache_requests_total", Labels: map[string]string{"endpoint": "e", "result": "miss"}}, 5, true},
		{Sample{Name: "brevis_sql_api_cache_requests_total", Labels: map[string]string{"endpoint": "e", "result": "error"}}, 6, true},
		{Sample{Name: "brevis_sql_api_hook_total", Labels: map[string]string{"endpoint": "e", "outcome": "ok"}}, 0, false},
		{Sample{Name: "brevis_sql_api_hook_total", Labels: map[string]string{"endpoint": "e", "outcome": "panic"}}, 7, true},
	}
	for _, tc := range cases {
		_, cl, idx := sp.classify(tc.s)
		if (cl == counter) != tc.ok || (tc.ok && idx != tc.want) {
			t.Errorf("%v: class %v idx %d", tc.s.Labels, cl, idx)
		}
	}
}

func TestScrapeOverHTTP(t *testing.T) {
	var n atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			_, _ = w.Write([]byte("# TYPE brevis_gateway_events_received_total counter\nbrevis_gateway_events_received_total{stream=\"a\",format=\"json\"} " +
				string(rune('0'+n.Add(1))) + "\n"))
		case "/500":
			http.Error(w, "boom", 500)
		case "/redirect":
			http.Redirect(w, r, "http://169.254.169.254/", http.StatusFound)
		case "/garbage":
			_, _ = w.Write([]byte("{{{"))
		}
	}))
	defer srv.Close()
	ck := &clock{t: t0}
	mk := func(path string) *Collector {
		return New(Config{Targets: []Target{{Kind: Gateway, Owner: "gw", url: srv.URL + path}}, Now: ck.now})
	}
	c := mk("/ok")
	c.scrape(context.Background(), c.targets[0])
	ck.t = t0.Add(5 * time.Second)
	c.scrape(context.Background(), c.targets[0])
	s := c.Snapshot(Gateway, 2, nil)
	if o := s.Owners[0]; o.State != "ok" || o.LastSuccess == nil {
		t.Fatalf("%+v", o)
	}
	if c.Seq(Gateway) != 2 || c.Seq(Endpoints) != 0 {
		t.Fatal("seq")
	}
	for path, why := range map[string]string{"/500": "status", "/redirect": "status", "/garbage": "unreadable"} {
		c := mk(path)
		c.scrape(context.Background(), c.targets[0])
		o := c.Snapshot(Gateway, 2, nil).Owners[0]
		if o.State != "unreachable" || o.Error != why {
			t.Errorf("%s: %+v", path, o)
		}
	}
	srv.Close()
	c = mk("/ok")
	c.scrape(context.Background(), c.targets[0])
	if o := c.Snapshot(Gateway, 2, nil).Owners[0]; o.Error != "unreachable" {
		t.Fatalf("closed server: %+v", o)
	}
}

func TestNotConfigured(t *testing.T) {
	c := New(Config{})
	s := c.Snapshot(Gateway, 30, nil)
	if s.Configured || len(s.Owners) != 0 {
		t.Fatalf("%+v", s)
	}
	var nilC *Collector
	if nilC.Configured(Gateway) || nilC.Seq(Gateway) != 0 {
		t.Fatal("nil collector")
	}
}

// tokenExposition is what a gateway or SQL API with console tokens on adds to
// its own series: counts per token id, "env" and "unknown", and a histogram.
func tokenExposition(n float64) []Sample {
	req := func(tok, outcome string, v float64) Sample {
		return Sample{Name: "brevis_token_requests_total", Labels: map[string]string{"token": tok, "outcome": outcome}, Value: v}
	}
	le := func(tok, b string, v float64) Sample {
		return Sample{Name: "brevis_token_request_seconds_bucket", Labels: map[string]string{"token": tok, "le": b}, Value: v}
	}
	return []Sample{
		req("tok_a", "ok", 10*n), req("tok_a", "refused", n), req("tok_a", "error", 2*n),
		req("env", "ok", 3*n), req("unknown", "refused", 4*n),
		le("tok_a", "0.1", 5*n), le("tok_a", "+Inf", 13*n),
		// Not a token series, and not a tenant either: skipped.
		{Name: "brevis_tokens_refresh_ok", Value: 1},
	}
}

func TestOneScrapeFeedsItsKindAndTheTokens(t *testing.T) {
	c, ck := newTest("edge")
	tg := c.targets[0]
	ingest := func(s []Sample) {
		tg.lastTry = ck.t
		c.ingestAll(tg, s, ck.t)
	}
	ingest(append([]Sample{recv("a", 100)}, tokenExposition(1)...))
	ck.t = t0.Add(5 * time.Second)
	ingest(append([]Sample{recv("a", 130)}, tokenExposition(2)...))
	// The first scrape of the pod was the baseline for both kinds, so the
	// token counts are the second scrape's increase.

	val(t, c, 30, 0) // the gateway's own kind is unchanged
	s := c.Snapshot(Tokens, 5, nil)
	if !s.Configured || len(s.Owners) != 1 || s.Owners[0].Name != "edge" {
		t.Fatalf("owners: %+v", s.Owners)
	}
	if len(s.Entities) != 3 {
		t.Fatalf("want tok_a, env and unknown, got %d entities", len(s.Entities))
	}
	a := find2(s.Entities, "tok_a")
	if a == nil || a.Owner != "edge" {
		t.Fatalf("tok_a: %+v", a)
	}
	for m, want := range map[string]float64{"ok": 10, "refused": 1, "error": 2} {
		v := a.Values[m]
		if got := v[len(v)-1]; got == nil || *got != want {
			t.Errorf("tok_a %s = %v, want %v", m, got, want)
		}
	}
	if find2(s.Entities, "env") == nil || find2(s.Entities, "unknown") == nil {
		t.Error("env and unknown are rows of their own")
	}
	if c.Seq(Tokens) != 0 {
		t.Error("seq moves on scrape(), not on ingestAll")
	}
	// The rows the store gets: one tokens row per token, owner = the pod's owner.
	rows := map[string]MinuteRow{}
	for _, m := range c.Export().Minutes {
		if m.Kind == Tokens && m.Entity != "" {
			rows[m.Entity] = m
		}
	}
	if r := rows["tok_a"]; r.Owner != "edge" || len(r.Counts) != 3 || r.Counts[0] != 10 || r.Latency["0.1"] != 5 {
		t.Errorf("tok_a row: %+v", r)
	}
}

func TestAPodWithoutTokenSeriesHasNoTokensRows(t *testing.T) {
	c, ck := newTest("edge")
	tg := c.targets[0]
	c.ingestAll(tg, []Sample{recv("a", 1)}, ck.t)
	ck.t = t0.Add(5 * time.Second)
	c.ingestAll(tg, []Sample{recv("a", 2)}, ck.t)
	if c.Configured(Tokens) {
		t.Error("tokens configured by a pod that exports none")
	}
	ex := c.Export()
	for _, m := range ex.Minutes {
		if m.Kind == Tokens {
			t.Fatalf("empty tokens row: %+v", m)
		}
	}
	for _, s := range ex.Sources {
		if s.Kind == Tokens {
			t.Fatalf("tokens source: %+v", s)
		}
	}
}

func TestTokenSeriesDoNotAppearAsStreamsOrEndpoints(t *testing.T) {
	for _, k := range []Kind{Gateway, Endpoints} {
		for _, s := range tokenExposition(1) {
			if ent, cl, _ := specs[k].classify(s); cl != skip {
				t.Errorf("%s took %s as %q", k, s.Name, ent)
			}
		}
	}
}

func TestTokensFollowTheirPodsRetirement(t *testing.T) {
	c, ck := newTest("edge")
	tg := c.targets[0]
	c.ingestAll(tg, tokenExposition(1), ck.t)
	c.SetTargets(nil)
	if c.Configured(Tokens) || c.Configured(Gateway) {
		t.Fatal("a retired pod still counts as configured")
	}
	c.SetTargets([]Target{{Kind: Gateway, Owner: "edge", url: "http://x/metrics"}})
	if !c.Configured(Tokens) {
		t.Fatal("the pod is back and so are its tokens")
	}
}

func TestATokensFirstRequestsOnAPodAreCounted(t *testing.T) {
	c, ck := newTest("edge")
	tg := c.targets[0]
	c.ingestAll(tg, []Sample{recv("a", 100)}, ck.t) // baseline, no token series yet
	ck.t = t0.Add(5 * time.Second)
	c.ingestAll(tg, append([]Sample{recv("a", 100)}, tokenExposition(1)...), ck.t)
	a := find2(c.Snapshot(Tokens, 5, nil).Entities, "tok_a")
	if a == nil {
		t.Fatal("no tok_a")
	}
	v := a.Values["ok"]
	if got := v[len(v)-1]; got == nil || *got != 10 {
		t.Fatalf("first requests = %v, want 10", got)
	}
}

func TestCappingRetiredPodsKeepsCompanionsWithTheirParents(t *testing.T) {
	c, ck := newTest()
	c.targets = nil
	for i := 0; i < maxRetired+3; i++ {
		p := newTargetState(Target{Kind: Gateway, Owner: "g", url: "http://x/" + string(rune('a'+i%26)) + string(rune('a'+i/26))})
		c.targets = append(c.targets, p)
		c.ingestAll(p, tokenExposition(1), ck.t)
		p.retired = ck.t.Add(time.Duration(i) * time.Second)
		p.tokens.retired = p.retired
	}
	for _, p := range capRetired(c.targets) {
		if p.parent != nil && !slices.Contains(c.targets, p.parent) {
			t.Fatal("orphan companion")
		}
	}
	kept := capRetired(c.targets)
	prim := 0
	for _, p := range kept {
		if p.parent == nil {
			prim++
		}
	}
	if prim != maxRetired || len(kept) != 2*maxRetired {
		t.Fatalf("kept %d primaries, %d targets", prim, len(kept))
	}
}

func TestAnEngineScrapeFeedsOnlyTheTokens(t *testing.T) {
	ck := &clock{t: t0}
	c := New(Config{Targets: []Target{
		{Kind: Engine, Owner: EngineOwner, url: "http://a/metrics"},
		{Kind: Engine, Owner: EngineOwner, url: "http://b/metrics"},
	}, Interval: 5 * time.Second, Now: ck.now})
	pods := append([]*targetState(nil), c.targets...)
	// The engine's own series carry labels a gateway or an API would be read
	// by; none of them is a row anywhere.
	own := []Sample{
		{Name: "brevis_runs_total", Labels: map[string]string{"workflow": "w", "stream": "s", "endpoint": "e"}, Value: 7},
		{Name: "brevis_gateway_events_received_total", Labels: map[string]string{"stream": "s"}, Value: 7},
	}
	ingest := func(n float64) {
		for _, p := range pods {
			p.lastTry = ck.t
			c.ingestAll(p, append(append([]Sample(nil), own...), tokenExposition(n)...), ck.t)
		}
	}
	ingest(1)
	ck.t = t0.Add(5 * time.Second)
	ingest(2)

	s := c.Snapshot(Tokens, 5, nil)
	if !s.Configured || len(s.Owners) != 1 || s.Owners[0].Name != EngineOwner {
		t.Fatalf("owners: %+v", s.Owners)
	}
	a := find2(s.Entities, "tok_a")
	if a == nil || a.Owner != EngineOwner {
		t.Fatalf("tok_a: %+v", a)
	}
	// Two replicas, each counted 10 more: the token did 20.
	if v := a.Values["ok"]; v[len(v)-1] == nil || *v[len(v)-1] != 20 {
		t.Errorf("tok_a ok = %v, want 20", v[len(v)-1])
	}
	if e := c.Snapshot(Engine, 5, nil).Entities; len(e) != 0 {
		t.Errorf("the engine's own series became rows: %+v", e)
	}
	for _, m := range c.Export().Minutes {
		if m.Kind == Engine && m.Entity != "" {
			t.Errorf("engine row: %+v", m)
		}
	}
}
