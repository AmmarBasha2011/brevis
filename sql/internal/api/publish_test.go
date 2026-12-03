package api

import (
	"context"
	"testing"
	"time"
)

// AN API THAT RUNS PUBLISHES ITSELF, once: after the engine took it, the
// loop sends nothing more; an engine without the route is told once, and
// the publish Job is still the way there.
func TestARunningAPIPublishesItsManifestOnce(t *testing.T) {
	for _, off := range []bool{false, true} {
		e := newFakeEngine(t)
		e.publishOff = off
		s := consoleServer(t, e.srv.URL, "")
		s.tokens.manifest = []byte(`{"kind":"endpoints","name":"metrics-api"}`)
		for range 3 {
			s.tokens.publishSelf(context.Background())
		}
		want := 1
		if off {
			want = 0
		}
		if len(e.published) != want || !s.tokens.publishDone {
			t.Errorf("off=%v: published %d times (want %d), still pending: %v", off, len(e.published), want, !s.tokens.publishDone)
		}
	}
}

// Until the engine takes it, every round tries again.
func TestAFailedPublishIsRetried(t *testing.T) {
	e := newFakeEngine(t)
	s := consoleServer(t, e.srv.URL, "")
	s.tokens.manifest = []byte(`{"kind":"endpoints"}`)
	e.setDown(true)
	s.tokens.publishSelf(context.Background())
	if s.tokens.publishDone {
		t.Fatal("a failed publish was given up")
	}
	e.setDown(false)
	s.tokens.publishSelf(context.Background())
	if len(e.published) != 1 || !s.tokens.publishDone {
		t.Errorf("published %d times after the engine came back", len(e.published))
	}
}

// Removed while it was silent, the API is asked by its next sync and
// publishes again: no restart.
func TestAnAPIRepublishesWhenTheSyncAsks(t *testing.T) {
	e := newFakeEngine(t)
	s := consoleServer(t, e.srv.URL, "")
	s.tokens.manifest = []byte(`{"kind":"endpoints"}`)
	s.tokens.publishSelf(context.Background())
	e.mu.Lock()
	e.askPublish = true
	e.mu.Unlock()
	syncOnce(t, s)
	s.tokens.publishSelf(context.Background())
	if len(e.published) != 2 {
		t.Errorf("published %d times, want 2: at start and when asked", len(e.published))
	}
}

// A 409 is a replica started later winning: this one stops trying.
func TestAStalePublishStopsTrying(t *testing.T) {
	e := newFakeEngine(t)
	e.stale = true
	s := consoleServer(t, e.srv.URL, "")
	s.tokens.manifest = []byte(`{"kind":"endpoints"}`)
	s.tokens.publishSelf(context.Background())
	if !s.tokens.publishDone {
		t.Error("a stale publish is retried")
	}
}

// The sync says which manifest this replica runs and when it started, in
// headers: an older engine ignores them where it would refuse a body field.
func TestTheSyncSaysTheManifestInHeaders(t *testing.T) {
	e := newFakeEngine(t)
	s := consoleServer(t, e.srv.URL, "")
	s.tokens.manifest = []byte(`{"kind":"endpoints"}`)
	syncOnce(t, s)
	e.mu.Lock()
	defer e.mu.Unlock()
	if h := e.headers.Get("X-Brevis-Manifest-Hash"); len(h) != 64 {
		t.Errorf("hash header = %q", h)
	}
	if _, err := time.Parse(time.RFC3339Nano, e.headers.Get("X-Brevis-Started")); err != nil {
		t.Errorf("started header: %v", err)
	}
}
