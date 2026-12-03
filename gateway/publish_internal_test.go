package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// Published at start, then again only when the engine's sync asks: removed
// while it was silent, the gateway comes back with no restart.
func TestAGatewayRepublishesWhenTheSyncAsks(t *testing.T) {
	var mu sync.Mutex
	published, ask := 0, false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == publishPath {
			published++
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"version": "v1", "tokens": []any{}, "publish": ask})
	}))
	defer srv.Close()
	s := newTokenSource(srv.URL, "b", tokensKind, "edge", "pod", ring{}, time.Hour, time.Now)
	s.manifest = []byte(`{"kind":"gateway-manifest"}`)
	ctx := context.Background()

	for range 2 {
		_ = s.sync(ctx)
		s.publishSelf(ctx)
	}
	mu.Lock()
	if published != 1 {
		t.Fatalf("published %d times before being asked, want 1", published)
	}
	ask = true
	mu.Unlock()
	_ = s.sync(ctx)
	s.publishSelf(ctx)
	mu.Lock()
	defer mu.Unlock()
	if published != 2 {
		t.Errorf("published %d times, want 2: at start and when asked", published)
	}
}
