package gateway

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	publishPath        = "/api/internal/publish"
	headerManifestHash = "X-Brevis-Manifest-Hash"
	headerStarted      = "X-Brevis-Started"
)

// publishSelf sends this gateway's manifest to the engine, once per process,
// from the token loop: a gateway that runs is a gateway the console and the
// OpenAPI document know, with no publish Job for anybody to remember. Retried
// every round until the engine takes it; an engine that answers 404 (too old,
// or no BREVIS_INTERNAL_TOKEN) is said once and left alone -- the Job still
// works there.
func (s *tokenSource) publishSelf(ctx context.Context) {
	s.mu.Lock()
	manifest, done := s.manifest, s.publishDone
	s.mu.Unlock()
	if manifest == nil || done {
		return
	}
	status, err := s.post(ctx, publishPath, manifest)
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case err == nil && status == http.StatusNoContent:
		s.publishDone, s.publishFailed = true, false
		s.say("published this gateway's manifest to the engine")
	case err == nil && status == http.StatusConflict:
		// A replica started later published its own: it wins, and this one
		// stops until the engine asks again.
		s.publishDone, s.publishFailed = true, false
	case err == nil && status == http.StatusNotFound:
		// Asked again by the token sync once the engine takes publishes.
		s.publishDone = true
		s.say("the engine does not take publishes yet (404); it will ask for the manifest once it does")
	case !s.publishFailed:
		s.publishFailed = true
		if err == nil {
			err = errors.New("the engine answered " + http.StatusText(status))
		}
		s.say("publishing this gateway's manifest failed, retrying: " + err.Error())
	}
}

// post is one call to the engine with the service bearer, its status, or an
// error that never carries the URL.
func (s *tokenSource) post(ctx context.Context, path string, body []byte) (int, error) {
	base := strings.TrimSuffix(s.url, tokensPath)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+path, bytes.NewReader(body)) // #nosec G704 -- tokens_from, the engine address in the operator's config
	if err != nil {
		return 0, errors.New("the request could not be built")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.bearer)
	req.Header.Set(headerStarted, s.started.UTC().Format(time.RFC3339Nano))
	resp, err := s.client.Do(req) // #nosec G704 -- tokens_from, the engine address in the operator's config
	if err != nil {
		return 0, errors.New("the engine could not be reached")
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}
