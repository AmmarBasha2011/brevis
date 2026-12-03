package gateway_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

// A GATEWAY THAT RUNS PUBLISHES ITSELF: the manifest `gateway describe`
// prints reaches the engine once, with the sync credential, and nobody has
// to run a Job.
func TestARunningGatewayPublishesItsManifestOnce(t *testing.T) {
	e := newFakeEngine(t)
	srv, _ := consoleGateway(t, e.srv.URL, "")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { srv.Run(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for (e.calls() == 0 || e.publishes() == 0) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done

	sync := e.last()
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.published) != 1 {
		t.Fatalf("published %d times, want 1", len(e.published))
	}
	var m struct {
		Kind, Gateway string
		PublicURL     string `json:"public_url"`
		Streams       []struct{ Path string }
	}
	if err := json.Unmarshal(e.published[0].Body, &m); err != nil {
		t.Fatal(err)
	}
	if m.Kind != "gateway-manifest" || m.Gateway != "ingest-gw" || m.PublicURL != "https://ingest.example.com" ||
		len(m.Streams) != 1 || m.Streams[0].Path != "/v1/clicks" {
		t.Errorf("manifest = %+v", m)
	}
	if e.published[0].Auth != sync.Auth {
		t.Error("the publish did not carry the sync's bearer")
	}
}
