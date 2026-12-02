package gateway

import (
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
)

// Auth is who may write.
//
// It mirrors what the engine does rather than inventing a second rule:
// BREVIS_ENV=local leaves the endpoint open, because asking for a token on
// every `docker compose up` only teaches a team to turn authentication off --
// and outside local the process REFUSES TO START without one.
//
// An ingestion endpoint is a write endpoint on somebody's topic or table. An
// unauthenticated one on a routable address is not a gateway with a gap, it is
// an open relay.
type Auth struct {
	// Type is `bearer` today. Empty means none, which is only allowed locally.
	Type string `yaml:"type"`

	// KeysFrom names the ENVIRONMENT VARIABLE holding the accepted keys, comma
	// separated. The keys themselves are never in the file, which is the rule
	// `secrets:` follows in a workflow and for the same reason: the file is in
	// git.
	KeysFrom string `yaml:"keys_from"`

	// TokensFrom is the engine's base URL. Set, the gateway also accepts the
	// tokens managed in the console, fetched from the engine every 30
	// seconds; KeysFrom is then optional. TokenFrom names the ENVIRONMENT
	// VARIABLE holding the service bearer the engine wants for that.
	TokensFrom string `yaml:"tokens_from"`
	TokenFrom  string `yaml:"token_from"`
}

const AuthBearer = "bearer"

// EnvLocal is the value that leaves the endpoint open, and it is spelled the
// same as the engine's so an operator learns one word.
const EnvLocal = "local"

// EnvProduction is what an unset BREVIS_ENV means.
const EnvProduction = "production"

// BREVIS_COMMUNICATION says which side of the network the gateway serves.
// Internal makes `listen.auth` optional -- declared, it is still enforced --
// because a gateway only the cluster reaches is one internal teams integrate
// with without anybody handing out keys. External, the default, is the rule
// above. Like BREVIS_ENV it comes from the deployment and never from the file.
const (
	CommunicationInternal = "internal"
	CommunicationExternal = "external"
)

// communication reads BREVIS_COMMUNICATION. Unset is external; anything that
// is neither value refuses to start, because a typo that fell silently to
// either side would be a door nobody decided on.
func communication() (string, error) {
	v := strings.TrimSpace(os.Getenv("BREVIS_COMMUNICATION"))
	switch v {
	case "":
		return CommunicationExternal, nil
	case CommunicationInternal, CommunicationExternal:
		return v, nil
	}
	return "", fmt.Errorf("BREVIS_COMMUNICATION is %q: use %s (the cluster "+
		"alone reaches this gateway, so `listen.auth` is optional) or %s "+
		"(the default: `listen.auth` is required outside BREVIS_ENV=%s)",
		v, CommunicationInternal, CommunicationExternal, EnvLocal)
}

// check refuses a half-configured auth. `name` is the OWNER the engine files
// this gateway's console tokens under.
func (a *Auth) check(env, communication, name string) error {
	switch a.Type {
	case "":
		if strings.TrimSpace(a.TokensFrom) != "" || strings.TrimSpace(a.TokenFrom) != "" {
			// Console tokens with no type would be read as no auth at all, and
			// the door would be open while the file says it is not.
			return fmt.Errorf("`listen.auth.tokens_from` is set and `type` is not: " +
				"declare `type: bearer`, or the gateway would be open")
		}
		if env != EnvLocal && communication != CommunicationInternal {
			return fmt.Errorf("BREVIS_ENV=%s requires `listen.auth`: an ingestion "+
				"endpoint with no authentication is an open relay on somebody's "+
				"topic. Declare `{type: bearer, keys_from: <env var>}`, run with "+
				"BREVIS_COMMUNICATION=%s if only the cluster reaches it, or with "+
				"BREVIS_ENV=%s if this is a laptop", env, CommunicationInternal, EnvLocal)
		}
		return nil
	case AuthBearer:
		if strings.TrimSpace(a.TokensFrom) != "" {
			if strings.TrimSpace(name) == "" {
				return fmt.Errorf("`listen.auth.tokens_from` is set and `name` is empty: the " +
					"engine knows this gateway's tokens by its name")
			}
			if len(name) > maxSyncName {
				return fmt.Errorf("`name` is longer than %d bytes, which the engine refuses as an owner", maxSyncName)
			}
			if u, err := url.Parse(a.TokensFrom); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return fmt.Errorf("`listen.auth.tokens_from` is not an http(s) URL")
			}
			if strings.TrimSpace(a.TokenFrom) == "" {
				return fmt.Errorf("`listen.auth.tokens_from` is set and `token_from` is empty: " +
					"it names the environment variable holding the engine's service token")
			}
			return nil
		}
		if strings.TrimSpace(a.KeysFrom) == "" {
			// Half configured is worse than nothing: whoever wrote `bearer`
			// believes they closed the door.
			return fmt.Errorf("`listen.auth.type` is %q and `keys_from` is empty, "+
				"so nothing would be accepted -- and whoever wrote the type believes "+
				"the door is closed", AuthBearer)
		}
		return nil
	}
	return fmt.Errorf("`listen.auth.type` is %q (use %s)", a.Type, AuthBearer)
}

// entry is one accepted key: its hash, and the token id it counts under.
type entry struct {
	id   string
	hash [sha256.Size]byte
}

// ring is every key accepted now: the environment's and the engine's. Several
// entries may share an id (a rotation).
type ring []entry

// envTokenID labels every key that came from the environment.
const envTokenID = "env"

// tenantShape is what the engine's ids and tenants look like: never something
// that needs quoting in a log line or a label.
var tenantShape = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)

// keys reads the accepted keys out of the environment at START, not per
// request: a key list that changes under a running process is a door that opens
// without anybody deciding it should. They are hashed here, so the ring holds
// no plaintext. The list that does change is the console's, and only when an
// operator acts there.
func (a Auth) keys() (ring, error) {
	if a.Type == "" || (a.KeysFrom == "" && a.TokensFrom != "") {
		return nil, nil
	}
	raw, set := os.LookupEnv(a.KeysFrom)
	if !set || strings.TrimSpace(raw) == "" {
		return nil, fmt.Errorf("`listen.auth.keys_from` names %s and it is empty, so "+
			"every request would be refused", a.KeysFrom)
	}
	var out ring
	for _, k := range strings.Split(raw, ",") {
		if k = strings.TrimSpace(k); k != "" {
			out = append(out, entry{id: envTokenID, hash: sha256.Sum256([]byte(k))})
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s holds no key", a.KeysFrom)
	}
	return out, nil
}

// guard wraps a handler with the bearer check. An empty ring turns away every
// request: whether the gateway is open is decided where it is built, never
// here.
//
// `refused` is called with the request's path when one is turned away. A
// callback and not a *Metrics, because this file knows nothing about
// instruments, and the resolution it would need -- which path is which
// stream -- belongs to the Server that owns the config. `matched` is told the
// id of the token that got a request in.
func guard(keys func() ring, next http.Handler, refused func(path string), matched func(w http.ResponseWriter, id string)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		id, known := match(keys(), strings.TrimSpace(token))
		if !bearer || !known {
			if refused != nil {
				refused(r.URL.Path)
			}
			// No detail. "unknown key" and "no key" are the same answer here:
			// the difference is only useful to somebody guessing.
			w.Header().Set("WWW-Authenticate", `Bearer realm="brevis-gateway"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if matched != nil {
			matched(w, id)
		}
		next.ServeHTTP(w, r)
	})
}

// match finds the token a presented key belongs to. It compares against EVERY
// entry in constant time rather than returning on the first match: an early
// return leaks which prefix was right through timing.
func match(keys ring, token string) (id string, ok bool) {
	sum := sha256.Sum256([]byte(token))
	found := -1
	for i, k := range keys {
		if subtle.ConstantTimeCompare(k.hash[:], sum[:]) == 1 {
			found = i
		}
	}
	if found < 0 {
		return "", false
	}
	return keys[found].id, true
}
