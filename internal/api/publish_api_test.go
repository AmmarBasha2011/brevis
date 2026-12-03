package api_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"brevis.sh/brevis/internal/api"
	"brevis.sh/brevis/internal/branding"
	"brevis.sh/brevis/internal/domain/catalog"
	"brevis.sh/brevis/internal/infrastructure/postgres"
)

type publishersFake struct {
	state     postgres.ManifestState // what Manifest answers
	stale     bool                   // every publish is refused as stale
	by        []postgres.By
	gateways  []catalog.Manifest
	endpoints []catalog.Endpoints
	actors    []string
}

func (f *publishersFake) PublishGateway(_ context.Context, m catalog.Manifest, _ time.Time, actor string, by postgres.By) error {
	if f.stale {
		return postgres.ErrStale
	}
	f.gateways, f.actors, f.by = append(f.gateways, m), append(f.actors, actor), append(f.by, by)
	return nil
}

func (f *publishersFake) PublishEndpoints(_ context.Context, m catalog.Endpoints, _ time.Time, actor string, by postgres.By) error {
	if f.stale {
		return postgres.ErrStale
	}
	f.endpoints, f.actors, f.by = append(f.endpoints, m), append(f.actors, actor), append(f.by, by)
	return nil
}

func (f *publishersFake) Manifest(context.Context, string, string) (postgres.ManifestState, error) {
	return f.state, nil
}

const (
	gatewayManifest   = `{"kind":"gateway-manifest","version":2,"gateway":"intake","public_url":"https://ingest.example.com","streams":[{"name":"clicks","path":"/v1/clicks","destinations":[]}]}`
	endpointsManifest = `{"kind":"endpoints","version":1,"name":"metrics-api","connection":"warehouse","dialect":"postgres","endpoints":[]}`
)

func publishCall(f *publishersFake, token, bearer, body string) int {
	return publishCallStarted(f, token, bearer, body, "")
}

func publishCallStarted(f *publishersFake, token, bearer, body, started string) int {
	ui := api.NewUI(nil, nil, nil, nil, nil, nil, branding.Default(), slog.New(slog.DiscardHandler)).
		WithInternalToken(token)
	if f != nil {
		ui = ui.WithPublishers(f)
	}
	mux := http.NewServeMux()
	ui.Registrar(mux)
	r := httptest.NewRequest("POST", "/api/internal/publish", strings.NewReader(body))
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	if started != "" {
		r.Header.Set("X-Brevis-Started", started)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, r)
	return rec.Code
}

// A RUNNING SERVICE PUBLISHES ITSELF, with its own sync credential: what
// the publish Job did, without anybody to remember it.
func TestAServicePublishesItsOwnManifest(t *testing.T) {
	f := &publishersFake{}
	if code := publishCall(f, internalToken, api.SyncCredential(internalToken, "gateway", "intake"), gatewayManifest); code != http.StatusNoContent {
		t.Fatalf("gateway = %d", code)
	}
	if code := publishCall(f, internalToken, api.SyncCredential(internalToken, "endpoints", "metrics-api"), endpointsManifest); code != http.StatusNoContent {
		t.Fatalf("endpoints = %d", code)
	}
	if len(f.gateways) != 1 || f.gateways[0].PublicURL != "https://ingest.example.com" || len(f.endpoints) != 1 {
		t.Errorf("published = %+v %+v", f.gateways, f.endpoints)
	}
	if strings.Join(f.actors, ",") != "gateway:intake,endpoints:metrics-api" {
		t.Errorf("actors = %v", f.actors)
	}
}

// A credential publishes the manifest of the service it was made for, and
// no other: a leaked gateway's credential cannot rewrite another gateway, nor
// an API, in the console and the OpenAPI document.
func TestACredentialPublishesOnlyItsOwnService(t *testing.T) {
	f := &publishersFake{}
	for name, c := range map[string]struct{ bearer, body string }{
		"another gateway's":         {api.SyncCredential(internalToken, "gateway", "other"), gatewayManifest},
		"the gateway's, for an API": {api.SyncCredential(internalToken, "gateway", "metrics-api"), endpointsManifest},
		"none":                      {"", gatewayManifest},
		"no kind":                   {api.SyncCredential(internalToken, "gateway", "intake"), `{"gateway":"intake"}`},
	} {
		if code := publishCall(f, internalToken, c.bearer, c.body); code != http.StatusUnauthorized {
			t.Errorf("%s: %d, want 401", name, code)
		}
	}
	if len(f.gateways)+len(f.endpoints) != 0 {
		t.Error("a refused publish was stored")
	}
	if code := publishCall(f, "", "x", gatewayManifest); code != http.StatusNotFound {
		t.Errorf("no internal token = %d, want 404", code)
	}
	if code := publishCall(f, internalToken, api.SyncCredential(internalToken, "gateway", "intake"),
		strings.Replace(gatewayManifest, `"version":2`, `"version":9`, 1)); code != http.StatusBadRequest {
		t.Errorf("a manifest the engine cannot read = %d, want 400", code)
	}
}

// The publish is stored as its replica: when it started, and the hash of what
// it sent. One from a replica older than the published one is refused, so an
// old pod restarting in a rollout does not put the old configuration back.
func TestAPublishIsStoredAsItsReplica(t *testing.T) {
	f := &publishersFake{}
	cred := api.SyncCredential(internalToken, "gateway", "intake")
	if code := publishCallStarted(f, internalToken, cred, gatewayManifest, "2026-12-03T10:00:00Z"); code != http.StatusNoContent {
		t.Fatalf("%d", code)
	}
	if by := f.by[0]; !by.Started.Equal(time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)) || len(by.Hash) != 64 {
		t.Errorf("by = %+v", by)
	}
	f.stale = true
	if code := publishCallStarted(f, internalToken, cred, gatewayManifest, "2026-12-03T09:00:00Z"); code != http.StatusConflict {
		t.Errorf("a stale publish = %d, want 409", code)
	}
}

// The sync asks for the manifest when the console has none, or has another
// one from a replica started no later than the asking one; never when the
// asking replica is older, or said nothing (a service before this release).
func TestTheSyncAsksForTheManifestOnlyWhenItShould(t *testing.T) {
	at := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	held := postgres.ManifestState{Present: true, Hash: "aaa", Started: at}
	for name, c := range map[string]struct {
		state   postgres.ManifestState
		hash    string
		started string
		ask     bool
	}{
		"not published":                {postgres.ManifestState{}, "", "", true},
		"the same manifest":            {held, "aaa", "2026-12-03T11:00:00Z", false},
		"another one, from a newer":    {held, "bbb", "2026-12-03T11:00:00Z", true},
		"another one, from an older":   {held, "bbb", "2026-12-03T09:00:00Z", false},
		"a service that says nothing":  {held, "", "", false},
		"a hash with no start time":    {held, "bbb", "", false},
		"published before it was kept": {postgres.ManifestState{Present: true}, "bbb", "2026-12-03T11:00:00Z", true},
	} {
		ui := syncUI(&tokensFake{}, internalToken).WithPublishers(&publishersFake{state: c.state})
		mux := http.NewServeMux()
		ui.Registrar(mux)
		r := httptest.NewRequest("POST", "/api/internal/tokens", strings.NewReader(syncBody))
		r.Header.Set("Authorization", "Bearer "+api.SyncCredential(internalToken, "gateway", "intake"))
		if c.hash != "" {
			r.Header.Set("X-Brevis-Manifest-Hash", c.hash)
		}
		if c.started != "" {
			r.Header.Set("X-Brevis-Started", c.started)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, r)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d", name, rec.Code)
		}
		if asked := strings.Contains(rec.Body.String(), `"publish":true`); asked != c.ask {
			t.Errorf("%s: asked = %v, want %v", name, asked, c.ask)
		}
	}
}
