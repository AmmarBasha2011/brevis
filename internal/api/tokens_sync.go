package api

import (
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

// internalBearer reports whether the request carries the service bearer. Both
// sides are hashed first so the compare is constant-time whatever the length.
func (u *UI) internalBearer(r *http.Request) bool {
	got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return false
	}
	a, b := sha256.Sum256([]byte(got)), sha256.Sum256([]byte(u.internalToken))
	return subtle.ConstantTimeCompare(a[:], b[:]) == 1
}

// tokensSync is what a gateway or a SQL API asks every few seconds: the hashes
// of the tokens it should accept, what it holds, and which ones it saw used.
// The Gate lets this path through without a session, so THIS handler is the
// whole check: off while no BREVIS_INTERNAL_TOKEN is set, 401 without it.
func (u *UI) tokensSync(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if u.tokens == nil || u.internalToken == "" {
		fail(w, http.StatusNotFound, codeNotFound)
		return
	}
	if !u.internalBearer(r) {
		fail(w, http.StatusUnauthorized, codeSignInRequired)
		return
	}
	var req syncRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSyncBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, codeTokenInvalid)
		return
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		fail(w, http.StatusBadRequest, codeTokenInvalid)
		return
	}
	if (req.Kind != syncKindGate && req.Kind != syncKindAPI) ||
		req.Owner == "" || len(req.Owner) > maxSyncName ||
		req.Instance == "" || len(req.Instance) > maxSyncName ||
		len(req.Have) > maxSyncHave || len(req.Used) > maxSyncUsed {
		fail(w, http.StatusBadRequest, codeTokenInvalid)
		return
	}
	for _, id := range req.Used {
		if len(id) > maxSyncID {
			fail(w, http.StatusBadRequest, codeTokenInvalid)
			return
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
	if req.Have != version {
		toks := make([]syncToken, 0, len(hashes))
		for _, h := range hashes {
			toks = append(toks, syncToken{h.ID, hex.EncodeToString(h.Hash[:]), h.Tenant})
		}
		out["tokens"] = toks
	}
	writeJSON(w, http.StatusOK, out)
}
