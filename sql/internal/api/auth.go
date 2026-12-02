package api

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode"
)

// Auth is who may read, and as which tenant.
//
// THE GATEWAY'S RULE, AND ONE MORE. BREVIS_ENV=local leaves the API open and
// outside it the process refuses to start without a key list -- spelled the
// way the gateway and the engine spell it, so an operator learns one word.
// The addition is the TENANT: every key belongs to one, and that tenant is
// bound into every query as `{{ tenant }}`. A caller never says which tenant
// it is, so it can never say a different one.
type Auth struct {
	// Type is `bearer`.
	Type string `yaml:"type"`

	// KeysFrom names the ENVIRONMENT VARIABLE holding the key list -- one
	// `<sha256 of the key, hex>=<tenant>` per line. The file is in git, and
	// the variable holds no key either: a hash is what lets an environment
	// dump, a CI log or a `kubectl describe` show this variable without
	// handing anybody a way in.
	KeysFrom string `yaml:"keys_from"`

	// TokensFrom is the engine's base URL. Set, the API also accepts the
	// tokens managed in the console, fetched from the engine every 30
	// seconds; KeysFrom is then optional. TokenFrom names the ENVIRONMENT
	// VARIABLE holding the service bearer the engine wants for that.
	TokensFrom string `yaml:"tokens_from"`
	TokenFrom  string `yaml:"token_from"`
}

const (
	authBearer = "bearer"

	// EnvLocal is the value that leaves the API open. The engine's word.
	EnvLocal = "local"

	// LocalTenant is the tenant every request is, locally and without auth.
	LocalTenant = "local"

	// minKeyLen is the shortest key `key hash` will hash: 32 characters of
	// whatever `openssl rand -hex 16` gives is 128 bits.
	minKeyLen = 32
)

// tenantShape is what a tenant may look like: an id, a slug or a UUID, never
// something that needs quoting in a log line.
var tenantShape = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)

func (a *Auth) check(name string) error {
	switch a.Type {
	case authBearer:
		if strings.TrimSpace(a.TokensFrom) != "" {
			// The name is the OWNER the engine files this API's tokens under.
			if strings.TrimSpace(name) == "" {
				return fmt.Errorf("`listen.auth.tokens_from` is set and `name` is empty: the " +
					"engine knows this API's tokens by its name")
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
			return fmt.Errorf("`listen.auth.type` is %q and `keys_from` is empty, so nothing "+
				"would be accepted", authBearer)
		}
		return nil
	}
	return fmt.Errorf("`listen.auth.type` is %q (use %s)", a.Type, authBearer)
}

// keyring is the accepted keys' hashes and the tenant each belongs to.
type keyring struct {
	hashes  [][sha256.Size]byte
	tenants []string
	// ids is each key's token id: "env" for a key from the environment, the
	// console's id for the rest. Several hashes may share one (a rotation).
	ids []string
}

// envTokenID labels every key that came from the environment.
const envTokenID = "env"

// loadKeys reads the environment's key list at START, never per request. The
// list that does change under a running process is the console's, and it
// changes only when an operator acts there: every change is an event in the
// engine, so a door never opens without somebody deciding it should.
//
// AN ERROR NAMES THE LINE AND NEVER QUOTES IT. A line is a credential's
// hash, and an error ends up in a log.
func loadKeys(variable string) (*keyring, error) {
	raw := os.Getenv(variable)
	if strings.TrimSpace(raw) == "" {
		return nil, fmt.Errorf("`listen.auth.keys_from` names %s and it is empty, so every "+
			"request would be refused", variable)
	}
	k := &keyring{}
	seen := map[[sha256.Size]byte]bool{}
	for i, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		hash, tenant, found := strings.Cut(line, "=")
		sum, err := hex.DecodeString(hash)
		switch {
		case !found || err != nil || len(sum) != sha256.Size:
			return nil, fmt.Errorf("%s, line %d: not `<sha256 hex>=<tenant>`; "+
				"`brevis-sql-api key hash --tenant <t>` prints one", variable, i+1)
		case !tenantShape.MatchString(tenant):
			return nil, fmt.Errorf("%s, line %d: the tenant is not an id "+
				"(letters, digits and _.:- , at most 128)", variable, i+1)
		}
		var h [sha256.Size]byte
		copy(h[:], sum)
		if seen[h] {
			return nil, fmt.Errorf("%s, line %d: that key is listed twice, and a key "+
				"belongs to one tenant", variable, i+1)
		}
		seen[h] = true
		k.hashes = append(k.hashes, h)
		k.tenants = append(k.tenants, tenant)
		k.ids = append(k.ids, envTokenID)
	}
	return k, nil
}

// tenant finds the tenant a presented key belongs to.
//
// EVERY HASH IS COMPARED, in constant time, with no early return -- the
// gateway's reason: an early return says through timing how far along the
// list the right one was.
func (k *keyring) tenant(key string) (id, tenant string, ok bool) {
	sum := sha256.Sum256([]byte(key))
	found := -1
	for i, h := range k.hashes {
		if subtle.ConstantTimeCompare(h[:], sum[:]) == 1 {
			found = i
		}
	}
	if found < 0 {
		return "", "", false
	}
	return k.ids[found], k.tenants[found], true
}

// count is how many keys and tenants there are, for the start-up banner.
func (k *keyring) count() (keys, tenants int) {
	distinct := map[string]bool{}
	for _, t := range k.tenants {
		distinct[t] = true
	}
	return len(k.hashes), len(distinct)
}

// guard turns away a request with no valid key, and hands the next handler
// the tenant of the one it had.
//
// EVERY PATH BUT /health, unknown ones included: a 404 for a path that is
// not there and a 401 for one that is would draw the API's map in status
// codes for whoever has no key. /health stays outside, because a readiness
// probe that needed a token would report the API down whenever the token
// was wrong -- a different outage from the one it exists to see.
//
// `next` is given the token id too (empty when the API is open), for the
// per-token series and the console's last-used.
//
// `refused` is told about each request turned away, so it is counted and
// audited without this file knowing about either.
func guard(ring func() *keyring, next func(http.ResponseWriter, *http.Request, string, string), refused func(time.Time)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		k := ring()
		if k == nil {
			next(w, r, "", LocalTenant)
			return
		}
		key, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		id, tenant, known := "", "", false
		if bearer {
			id, tenant, known = k.tenant(strings.TrimSpace(key))
		}
		if !known {
			// No detail. "unknown key" and "no key" are the same answer: the
			// difference is only useful to somebody guessing.
			w.Header().Set("WWW-Authenticate", `Bearer realm="brevis-sql-api"`)
			refuse(w, http.StatusUnauthorized, "unauthorized")
			if refused != nil {
				refused(started)
			}
			return
		}
		next(w, r, id, tenant)
	})
}

// KeyLine is the line a key list holds for one key: what `brevis-sql-api key
// hash` prints, so nobody hand-rolls the hash and gets the encoding wrong.
func KeyLine(key, tenant string) (string, error) {
	// NO WHITESPACE ANYWHERE: the guard trims what it is presented, so a
	// key with a space at either end, hashed as written, could never
	// authenticate -- found in review -- and one inside is a paste error.
	if strings.ContainsFunc(key, unicode.IsSpace) {
		return "", fmt.Errorf("the key holds whitespace; a key is one unbroken string")
	}
	if len(key) < minKeyLen {
		return "", fmt.Errorf("the key is %d characters; at least %d (`openssl rand -hex 16` gives 32)",
			len(key), minKeyLen)
	}
	if !tenantShape.MatchString(tenant) {
		return "", fmt.Errorf("the tenant %q is not an id (letters, digits and _.:- , at most 128)", tenant)
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:]) + "=" + tenant, nil
}
