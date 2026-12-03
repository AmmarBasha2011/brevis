package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"brevis.sh/brevis/internal/infrastructure/postgres"
)

const (
	maxSyncBody  = 64 << 10
	maxSyncName  = 128
	maxSyncUsed  = 1000
	maxSyncHave  = 128 // a version is a hex digest
	maxSyncID    = 64
	syncKindGate = "gateway"
	syncKindAPI  = "endpoints"
)

type syncRequest struct {
	Kind     string   `json:"kind"`
	Owner    string   `json:"owner"`
	Instance string   `json:"instance"`
	Have     string   `json:"have"`
	Used     []string `json:"used"`
}

type syncToken struct {
	ID     string `json:"id"`
	Hash   string `json:"hash"`
	Tenant string `json:"tenant"`
}

// SyncCredential is the bearer one service presents to /api/internal/tokens:
// HMAC-SHA256(BREVIS_INTERNAL_TOKEN, kind|owner) in hex. It opens that
// service's list and no other, and the engine stores nothing to check it.
func SyncCredential(internalToken, kind, owner string) string {
	m := hmac.New(sha256.New, []byte(internalToken))
	m.Write([]byte(kind + "|" + owner))
	return hex.EncodeToString(m.Sum(nil))
}

// sameSecret compares in constant time whatever the lengths: both sides are
// hashed first.
func sameSecret(got, want string) bool {
	a, b := sha256.Sum256([]byte(got)), sha256.Sum256([]byte(want))
	return subtle.ConstantTimeCompare(a[:], b[:]) == 1
}

// tokensSync is what a gateway or a SQL API asks every few seconds: the hashes
// of the tokens it should accept, what it holds, and which ones it saw used.
// The Gate lets this path through without a session, so THIS handler is the
// whole check: off while no BREVIS_INTERNAL_TOKEN is set, 401 unless the
// bearer is the service's own credential (SyncCredential of the body's kind and
// owner) or, deprecated, BREVIS_INTERNAL_TOKEN itself.
func (u *UI) tokensSync(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if u.tokens == nil || u.internalToken == "" {
		fail(w, http.StatusNotFound, codeNotFound)
		return
	}
	bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || bearer == "" {
		fail(w, http.StatusUnauthorized, codeSignInRequired)
		return
	}
	shared := sameSecret(bearer, u.internalToken)
	// bad is the answer to a body it cannot serve: 400 to a caller already
	// known, 401 to one whose credential the body was needed to check.
	bad := func() {
		if shared {
			fail(w, http.StatusBadRequest, codeTokenInvalid)
		} else {
			fail(w, http.StatusUnauthorized, codeSignInRequired)
		}
	}
	var req syncRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSyncBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		bad()
		return
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		bad()
		return
	}
	if (req.Kind != syncKindGate && req.Kind != syncKindAPI) ||
		req.Owner == "" || len(req.Owner) > maxSyncName ||
		req.Instance == "" || len(req.Instance) > maxSyncName ||
		len(req.Have) > maxSyncHave || len(req.Used) > maxSyncUsed {
		bad()
		return
	}
	for _, id := range req.Used {
		if len(id) > maxSyncID {
			bad()
			return
		}
	}
	if !shared && !sameSecret(bearer, SyncCredential(u.internalToken, req.Kind, req.Owner)) {
		fail(w, http.StatusUnauthorized, codeSignInRequired)
		return
	}
	if shared {
		// Once per service and process: the service asks every 30 seconds.
		if _, seen := u.sharedSync.LoadOrStore(req.Kind+"/"+req.Owner, true); !seen {
			u.log.Warn("a service syncs its API tokens with the shared BREVIS_INTERNAL_TOKEN, which is deprecated; give it its own credential (brevis internal-token)",
				"kind", req.Kind, "owner", req.Owner)
		}
	}
	ctx := r.Context()
	version, hashes, err := u.tokens.Active(ctx, req.Kind, req.Owner)
	if err == nil {
		// What the replica held when it asked: holding the current version is
		// what confirms the changes made before now, and "pending" is what a
		// replica has not confirmed yet.
		err = u.tokens.Sync(ctx, postgres.TokenSync{Kind: req.Kind, Owner: req.Owner, Instance: req.Instance,
			Version: req.Have, SeenAt: time.Now()}, version, req.Used)
	}
	if err != nil {
		u.log.Error("syncing API tokens", "kind", req.Kind, "owner", req.Owner, "error", err)
		fail(w, http.StatusInternalServerError, codeUnavailable)
		return
	}
	out := map[string]any{"version": version}
	// A service that is not in the console -- never published, or removed
	// while it was silent -- is asked to publish itself again.
	// Its configuration changed is the same: the replica says its manifest's
	// hash. A read that fails asks nothing -- the sync is what must not fail.
	if u.publishers != nil {
		st, err := u.publishers.Manifest(ctx, req.Kind, req.Owner)
		if err == nil && askToPublish(st, r.Header.Get(headerManifestHash), startedOf(r)) {
			out["publish"] = true
		}
	}
	if req.Have != version {
		toks := make([]syncToken, 0, len(hashes))
		for _, h := range hashes {
			toks = append(toks, syncToken{h.ID, hex.EncodeToString(h.Hash[:]), h.Tenant})
		}
		out["tokens"] = toks
	}
	writeJSON(w, http.StatusOK, out)
}
