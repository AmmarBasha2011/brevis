package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"brevis.sh/brevis/internal/domain/catalog"
	"brevis.sh/brevis/internal/infrastructure/postgres"
)

// maxPublishBody bounds a manifest: a gateway's or an API's whole
// configuration, comments included, and never a payload.
const maxPublishBody = 4 << 20

// Publishers store what a gateway or a SQL API publishes about itself.
type Publishers interface {
	PublishGateway(ctx context.Context, m catalog.Manifest, at time.Time, actor string, by postgres.By) error
	PublishEndpoints(ctx context.Context, m catalog.Endpoints, at time.Time, actor string, by postgres.By) error
	Manifest(ctx context.Context, kind, owner string) (postgres.ManifestState, error)
}

// The headers a service sends beside its sync and its publish. HEADERS AND
// NOT BODY FIELDS: an engine older than them refuses an unknown field in the
// sync's body, and ignores an unknown header -- so a service can be upgraded
// before or after the engine.
const (
	headerManifestHash = "X-Brevis-Manifest-Hash"
	headerStarted      = "X-Brevis-Started"
)

// startedOf is when the asking replica started, from its header; zero when it
// did not say or said something else.
func startedOf(r *http.Request) time.Time {
	t, err := time.Parse(time.RFC3339Nano, r.Header.Get(headerStarted))
	if err != nil {
		return time.Time{}
	}
	return t
}

// askToPublish is whether the token sync asks the replica for its manifest:
// when the console has none, or holds another one that a replica started
// earlier published. The replica started last wins, so two replicas of one
// service never take turns.
func askToPublish(st postgres.ManifestState, hash string, started time.Time) bool {
	if !st.Present {
		return true
	}
	return hash != "" && hash != st.Hash && !started.IsZero() && !started.Before(st.Started)
}

// WithPublishers lets the services publish their own manifests at start.
func (u *UI) WithPublishers(p Publishers) *UI {
	u.publishers = p
	return u
}

// servicePublish is what `brevis gateway publish` and `brevis endpoints
// publish` do, asked by the service itself when it starts: so a gateway or an
// API that is running is a gateway or an API the console and the OpenAPI
// document know, with nobody to remember a Job.
//
// The bearer is the service's own sync credential (SyncCredential of its kind
// and name) or, deprecated, BREVIS_INTERNAL_TOKEN: a credential publishes the
// manifest of the service it was made for, and no other. The manifest goes
// through the same parser as the CLI's, which refuses anything shaped like a
// credential.
func (u *UI) servicePublish(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if u.publishers == nil || u.internalToken == "" {
		fail(w, http.StatusNotFound, codeNotFound)
		return
	}
	bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || bearer == "" {
		fail(w, http.StatusUnauthorized, codeSignInRequired)
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxPublishBody))
	if err != nil {
		fail(w, http.StatusUnauthorized, codeSignInRequired)
		return
	}
	sum := sha256.Sum256(data)
	by := postgres.By{Hash: hex.EncodeToString(sum[:]), Started: startedOf(r)}
	if by.Started.IsZero() {
		by.Started = time.Now()
	}
	var head struct {
		Kind string `json:"kind"`
	}
	_ = json.Unmarshal(data, &head)
	shared := sameSecret(bearer, u.internalToken)
	// mine is whether the bearer is this service's: checked before the
	// manifest's parse can tell a stranger why it was refused.
	mine := func(kind, owner string) bool {
		return shared || sameSecret(bearer, SyncCredential(u.internalToken, kind, owner))
	}
	actor := func(kind, owner string) string { return kind + ":" + owner }
	now := time.Now()
	switch head.Kind {
	case "gateway-manifest":
		var name struct {
			Gateway string `json:"gateway"`
		}
		_ = json.Unmarshal(data, &name)
		if !mine(syncKindGate, name.Gateway) {
			fail(w, http.StatusUnauthorized, codeSignInRequired)
			return
		}
		m, err := catalog.ParseManifest(data)
		if err != nil {
			fail(w, http.StatusBadRequest, codeInvalidRequest, "detail", err.Error())
			return
		}
		err = u.publishers.PublishGateway(r.Context(), m, now, actor(syncKindGate, m.Gateway), by)
		u.answerPublish(w, err, syncKindGate, m.Gateway)
	case "endpoints":
		var name struct {
			Name string `json:"name"`
		}
		_ = json.Unmarshal(data, &name)
		if !mine(syncKindAPI, name.Name) {
			fail(w, http.StatusUnauthorized, codeSignInRequired)
			return
		}
		m, err := catalog.ParseEndpoints(data)
		if err != nil {
			fail(w, http.StatusBadRequest, codeInvalidRequest, "detail", err.Error())
			return
		}
		err = u.publishers.PublishEndpoints(r.Context(), m, now, actor(syncKindAPI, m.Name), by)
		u.answerPublish(w, err, syncKindAPI, m.Name)
	default:
		// No kind, no owner to check a credential against.
		fail(w, http.StatusUnauthorized, codeSignInRequired)
	}
}

func (u *UI) answerPublish(w http.ResponseWriter, err error, kind, owner string) {
	if errors.Is(err, postgres.ErrStale) {
		fail(w, http.StatusConflict, codeManifestStale)
		return
	}
	if err != nil {
		u.log.Error("a service's publish failed", "kind", kind, "owner", owner, "error", err)
		fail(w, http.StatusInternalServerError, codeUnavailable)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
