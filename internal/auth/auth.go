// Package auth closes the Brevis interface behind an operator credential.
//
// It exists for a concrete reason: in dev, an anonymous
// `POST /workflows/<slug>/trigger` answered 303 and started the pipeline.
// Anyone on the internet could run a `dbt build` that MERGEs into the
// warehouse. An orchestration interface is a remote control for the warehouse
// -- leaving it open is the same as publishing the terminal.
//
// The scope is deliberately small: ONE operator credential, from the
// configuration. There is no user registry, no roles and no multi-user, because
// none of that exists in the product yet and inventing it here would be
// building the floor before the wall. What does exist has to be right: a slow
// derivation hash, a signed session, constant-time comparison.
//
// All stdlib. `crypto/pbkdf2` landed in the standard library in Go 1.24, which
// removes the need for `x/crypto` for the one piece that was missing.
package auth

import (
	"context"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// PBKDF2 iterations. The number is high on purpose: the cost is paid once per
// human login, and it is exactly what makes a dictionary attack against a
// leaked hash expensive.
const iterations = 600_000

// keySize is SHA-256's -- there is no gain in deriving more bytes than the hash.
const keySize = 32

// SessionLifetime is how long a login lasts. A working shift: short enough
// that a tab forgotten on a laptop does not become permanent access, long
// enough not to ask for a password in the middle of an investigation.
const SessionLifetime = 12 * time.Hour

// CodeSignInRequired is the error code of every 401 the gate answers: a session is missing or has expired.
// The server speaks codes and never sentences; the app says it in the reader's language and goes to its login.
const CodeSignInRequired = "sign_in_required"

// CookieName is the session cookie's name.
const CookieName = "brevis_session"

// LegacyCookieName is what releases before 0.43 called the session cookie ("sessao" is Portuguese for "session").
// It is only READ: a session signed in under it stays valid until its own expiry, so upgrading signs nobody out,
// and every new session is written under CookieName. shortcut: one session lifetime (SessionLifetime) after 0.43
// every such cookie has expired; delete this and the two fallbacks below in the next release.
const LegacyCookieName = "brevis_sessao"

// sessionCookie is the request's session cookie, under its current name or, failing that, its legacy one.
func sessionCookie(r *http.Request) (*http.Cookie, error) {
	if c, err := r.Cookie(CookieName); err == nil {
		return c, nil
	}
	return r.Cookie(LegacyCookieName)
}

// ---------------------------------------------------------------------------
// Password hash
// ---------------------------------------------------------------------------

// GenerateHash produces the text that goes into the configuration, as
// `pbkdf2-sha256$<iterations>$<salt>$<key>`.
//
// The format carries the iteration count with it because that number will
// change: when we double the cost a few years from now, old hashes have to keep
// verifying. A format that stores only the digest forces invalidating everyone.
func GenerateHash(password string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key, err := pbkdf2.Key(sha256.New, password, salt, iterations, keySize)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("pbkdf2-sha256$%d$%s$%s", iterations,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key)), nil
}

// CheckPassword compares the password against the hash in constant time.
//
// Returns false -- and not an error -- for a malformed hash: the caller is on a
// login path, and the only safe answer there is "did not get in". The
// configuration error is caught at boot, by Credential.Validate.
func CheckPassword(hash, password string) bool {
	iter, salt, expected, ok := parseHash(hash)
	if !ok {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, password, salt, iter, len(expected))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(got, expected) == 1
}

// parseHash splits `pbkdf2-sha256$<iterations>$<salt>$<key>`. CheckPassword and
// Validate share it, so a hash that boots is a hash that can verify.
func parseHash(hash string) (iter int, salt, key []byte, ok bool) {
	parts := strings.Split(hash, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2-sha256" {
		return 0, nil, nil, false
	}
	iter, err := strconv.Atoi(parts[1])
	if err != nil || iter <= 0 {
		return 0, nil, nil, false
	}
	salt, err = base64.RawStdEncoding.DecodeString(parts[2])
	if err != nil {
		return 0, nil, nil, false
	}
	key, err = base64.RawStdEncoding.DecodeString(parts[3])
	if err != nil {
		return 0, nil, nil, false
	}
	return iter, salt, key, true
}

// ---------------------------------------------------------------------------
// Credential
// ---------------------------------------------------------------------------

// Credential is the installation's single operator, coming from the
// configuration.
type Credential struct {
	User string
	Hash string

	// Secret signs the session cookie. Changing it drops every session, which
	// is the emergency lever when a leak is suspected.
	Secret []byte

	// ClientIPHeader names the header a trusted proxy fills with the client
	// address (see ClientKey); empty uses the connection's address.
	ClientIPHeader string
}

// Enabled says whether a credential is configured.
func (c Credential) Enabled() bool {
	return c.User != "" && c.Hash != ""
}

// Validate refuses a half-finished configuration.
//
// Half configured is worse than nothing: whoever filled in the username
// believes they closed the door. Failing at boot is the only way that belief
// does not last until the incident.
func (c Credential) Validate() error {
	if !c.Enabled() {
		if c.User != "" || c.Hash != "" {
			return errors.New("a half-configured credential: BREVIS_AUTH_USER and " +
				"BREVIS_AUTH_PASSWORD_HASH have to come together")
		}
		return nil
	}
	if _, _, _, ok := parseHash(c.Hash); !ok {
		return errors.New("BREVIS_AUTH_PASSWORD_HASH is not in the expected format; " +
			"generate one with `brevis hash`")
	}
	if len(c.Secret) < 32 {
		return errors.New("BREVIS_AUTH_SECRET needs at least 32 bytes " +
			"(generate one with `openssl rand -base64 48`)")
	}
	return nil
}

// ---------------------------------------------------------------------------
// Session
// ---------------------------------------------------------------------------

// issue builds the cookie's signed value: `<user>|<expiry>|<hmac>`.
//
// The signature covers the username AND the expiry. Covering only the username
// would let the client choose its own validity; covering only the expiry would
// let it swap users. It is HMAC, and not a hash of the concatenated secret,
// because the naive construction is vulnerable to length extension.
func (c Credential) issue(now time.Time) string {
	body := c.User + "|" + strconv.FormatInt(now.Add(SessionLifetime).Unix(), 10)
	return body + "|" + base64.RawURLEncoding.EncodeToString(c.sign(body))
}

func (c Credential) sign(body string) []byte {
	m := hmac.New(sha256.New, c.Secret)
	m.Write([]byte(body))
	return m.Sum(nil)
}

// checkSession validates the cookie's signature and deadline.
func (c Credential) checkSession(value string, now time.Time) bool {
	i := strings.LastIndex(value, "|")
	if i < 0 {
		return false
	}
	body, signature := value[:i], value[i+1:]

	decoded, err := base64.RawURLEncoding.DecodeString(signature)
	if err != nil {
		return false
	}
	// The signature is checked BEFORE the deadline, and in constant time:
	// reading a field of an unsigned cookie is already trusting it.
	if !hmac.Equal(decoded, c.sign(body)) {
		return false
	}

	user, deadline, ok := strings.Cut(body, "|")
	if !ok || user != c.User {
		// A different user from the configured one: the credential changed
		// since the login.
		return false
	}
	expires, err := strconv.ParseInt(deadline, 10, 64)
	if err != nil {
		return false
	}
	return now.Unix() < expires
}

// ---------------------------------------------------------------------------
// Middleware
// ---------------------------------------------------------------------------

// Gate wraps a handler, requiring a valid session.
//
// The routes that need no session are few and explicit. Kubernetes probes are
// on that list out of necessity -- a /health that asks for a password kills the
// pod.
type Gate struct {
	Cred     Credential
	Next     http.Handler
	Login    http.Handler // renders the login screen
	Insecure bool         // plain http: sends the cookie without the Secure flag

	// Limit throttles Attempt; nil gets a default on first use.
	Limit *Limiter
	// Check verifies a password against the hash; nil is CheckPassword.
	// Injectable so a test can count the hashes that run.
	Check func(hash, password string) bool

	once sync.Once
}

// free lists what answers without a session.
func free(path string) bool {
	switch path {
	case "/health", "/ready":
		return true
	// THE LOGIN SCREEN, AND NOTHING ELSE OF THE CONSOLE. Each entry is the
	// least the screen needs, and every one carries no operator data:
	//   /login        the shell, so the browser can draw the form (the shell is
	//                 one static HTML file; every other page stays gated and
	//                 redirects here).
	//   /api/login    the credential check itself, behind the Limiter.
	//   /api/logout   so an expired or stale cookie can still be cleared.
	//   /api/config   brand and version: the screen is branded.
	//   /api/messages the catalog: the screen needs words. It is the same text
	//                 every visitor of the public repository can read.
	// /api/session is NOT here: it answers who you are, and an anonymous
	// visitor gets the 401 that sends the app to this screen.
	case "/login", "/api/login", "/api/logout", "/api/config", "/api/messages":
		return true
	// The gateways and SQL APIs fetch their API tokens here. They have no
	// session, and the handler checks its own bearer (BREVIS_INTERNAL_TOKEN)
	// and answers 401 without it, and 404 while none is configured.
	// /api/internal/publish is where they publish their manifests, under the
	// same bearer: the handler is the whole check, as above.
	case "/api/internal/tokens", "/api/internal/publish":
		return true
	// An agent has no session either: /mcp checks its own bearer, a console
	// token of kind mcp, and answers 401 without one and 404 while no mcp.yml
	// is loaded (internal/api, mcp_api.go). The handler is the whole check.
	case "/mcp":
		return true
	}
	// /static/ is the build's hashed JS and CSS: a bundle holds no secret (it
	// is published with the source), and the shell above cannot run without
	// it. /assets/ is the engine's own CSS, fonts and logo. Neither holds
	// data, and protecting them would break the page that asks for the password.
	return strings.HasPrefix(path, "/static/") || strings.HasPrefix(path, "/assets/")
}

func (p *Gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case !p.Cred.Enabled():
		p.Next.ServeHTTP(w, r)
		return
	case free(r.URL.Path):
		// A public path is served either way, but the handler is told WHO is
		// asking: a visitor with a valid session gets the operator in the
		// context, an anonymous one is marked, so what a public endpoint says
		// can differ (the config hides the engine's version from a stranger).
		ctx := r.Context()
		if cookie, err := sessionCookie(r); err == nil && p.Cred.checkSession(cookie.Value, time.Now()) {
			ctx = IntoContext(ctx, p.Cred.User)
		} else {
			ctx = context.WithValue(ctx, anonymousKey{}, true)
		}
		p.Next.ServeHTTP(w, r.WithContext(ctx))
		return
	}

	cookie, err := sessionCookie(r)
	if err == nil && p.Cred.checkSession(cookie.Value, time.Now()) {
		ctx := IntoContext(r.Context(), p.Cred.User)
		ctx = context.WithValue(ctx, recheckKey{}, func() bool { return p.Cred.checkSession(cookie.Value, time.Now()) })
		if p.Cred.ClientIPHeader != "" {
			ctx = context.WithValue(ctx, clientKeyKey{}, ClientKey(r, p.Cred.ClientIPHeader))
		}
		p.Next.ServeHTTP(w, r.WithContext(ctx))
		return
	}

	// DATA IS NOT A PAGE. The app reads /api/* with fetch, and a redirect
	// would be followed into a 200 HTML login page that looks like a broken
	// response; a 401 with a JSON body is what the client acts on (it goes to
	// its own login screen). Any method: a stale tab's POST gets the same.
	if strings.HasPrefix(r.URL.Path, "/api/") {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"` + CodeSignInRequired + `"}` + "\n"))
		return
	}
	// A POST without a session does not become a redirect to the login: the
	// browser would lose the body and the operator would resend blindly after
	// signing in. A 401 tells the truth about what happened.
	if r.Method != http.MethodGet {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"` + CodeSignInRequired + `"}` + "\n"))
		return
	}
	// `next` is the SAME name the login screen reads, and that is the whole
	// point of the parameter: writing `de` here while ui.go asked for `next`
	// meant an operator who followed a deep link while logged out signed in and
	// landed on `/`, with nothing anywhere saying why.
	target := "/login"
	if uri := r.URL.RequestURI(); uri != "/" {
		target += "?" + NextParam + "=" + url.QueryEscape(escapeTarget(uri))
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// verify reports whether the credential matches.
func (p *Gate) verify(user, password string) bool {
	// Both comparisons ALWAYS run, even with the wrong user: returning early
	// makes an invalid user answer faster than a valid one, and the
	// time difference gives away which names exist.
	userOK := subtle.ConstantTimeCompare([]byte(user), []byte(p.Cred.User)) == 1
	check := p.Check
	if check == nil {
		check = CheckPassword
	}
	passwordOK := check(p.Cred.Hash, password)
	return userOK && passwordOK
}

// Attempt is SignIn behind the Limiter, keyed by source (the client address).
// A Locked or Busy answer did not run the hash.
func (p *Gate) Attempt(ctx context.Context, w http.ResponseWriter, source, user, password string) (Outcome, time.Duration) {
	p.once.Do(func() {
		if p.Limit == nil {
			p.Limit = NewLimiter()
		}
	})
	out, retry := p.Limit.Do(ctx, source, func() bool { return p.verify(user, password) })
	if out == Signed {
		p.setCookie(w)
	}
	return out, retry
}

// SignIn checks the credential and writes the cookie. Returns false if it did not match.
func (p *Gate) SignIn(w http.ResponseWriter, user, password string) bool {
	if !p.verify(user, password) {
		return false
	}
	p.setCookie(w)
	return true
}

func (p *Gate) setCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:  CookieName,
		Value: p.Cred.issue(time.Now()),
		Path:  "/",
		// HttpOnly: an XSS in the interface cannot read the session.
		HttpOnly: true,
		// Lax, not Strict: the post-login redirect is a navigation from an
		// external origin, and Strict would hide the cookie on exactly that
		// one.
		SameSite: http.SameSiteLaxMode,
		Secure:   !p.Insecure,
		Expires:  time.Now().Add(SessionLifetime),
	})
}

// SignOut deletes the cookie, under both names: a session that was signed in under the legacy one must end too.
func (p *Gate) SignOut(w http.ResponseWriter) {
	for _, name := range []string{CookieName, LegacyCookieName} {
		http.SetCookie(w, &http.Cookie{
			Name: name, Value: "", Path: "/",
			HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: !p.Insecure,
			MaxAge: -1,
		})
	}
}

// NextParam is the query parameter carrying where the operator was going.
//
// It is a constant because it has two ends -- the redirect that writes it, in
// this file, and the login screen that reads it, in internal/api -- and they
// were once different words.
const NextParam = "next"

// escapeTarget allows only an internal path in `?next=`.
//
// Without this, `/login?next=https://malicious` would make our own login screen
// hand the authenticated operator away -- the classic open redirect.
//
// IT CHECKED TWO SPELLINGS AND THERE ARE MORE. `//evil.com` was refused and
// `/\evil.com` was not: it looks like a path and a browser does not read it
// as one, because a BACKSLASH IS A SLASH in a URL. Normalized, that is
// `//evil.com`, and the host is evil.com -- measured with `url.Parse`, not
// reasoned about. Found by gosec, which this repository ran against the SDK
// only, so the console it was pointed away from is where it was true.
//
// A target is internal when it begins with a single slash, carries no
// backslash and holds no control character. Each of those three is exercised
// by a vector in the test, and a fourth rule -- `url.Parse` must find no
// scheme and no host -- was written, measured and removed: with these three
// in force it can never fire.
func escapeTarget(target string) string {
	if !strings.HasPrefix(target, "/") || strings.HasPrefix(target, "//") {
		return "/"
	}
	// A BACKSLASH IS A SLASH TO A BROWSER, and a path here never needs one:
	// anything that wants a literal backslash spells it `%5C`, which arrives
	// decoded and is refused here on purpose rather than forwarded.
	if strings.ContainsRune(target, '\\') {
		return "/"
	}
	// CONTROL CHARACTERS, including the two that would split a header. Go's
	// own writer already refuses those, and a target that cannot be parsed
	// is not a target this should carry either way.
	for _, r := range target {
		if r < 0x20 || r == 0x7f {
			return "/"
		}
	}
	// AND NOTHING ELSE. A `url.Parse` sat here, refusing anything with a
	// scheme or a host, and it was removed after being MEASURED: with the
	// three rules above in force it cannot fire, because a string beginning
	// with a single slash and holding no backslash names neither. A guard no
	// test can make fail is the thing this repository keeps finding in its
	// own CI, and it does not get a pass for being defensive.
	return target
}

// Target sanitizes `?next=` when redirecting after the login.
func Target(raw string) string {
	if raw == "" {
		return "/"
	}
	return escapeTarget(raw)
}

// ---------------------------------------------------------------------------
// The session in the context
// ---------------------------------------------------------------------------

type key struct{}

// IntoContext stores the request's operator. The layout uses it to decide
// whether to show the sign-out button -- an installation with no credential
// should not display a button that does nothing.
func IntoContext(ctx context.Context, user string) context.Context {
	return context.WithValue(ctx, key{}, user)
}

type anonymousKey struct{}

type (
	recheckKey   struct{}
	clientKeyKey struct{}
)

// StillSignedIn re-checks the session the request came in with, for a response
// that outlives its deadline (the live stream). True on an open console.
func StillSignedIn(ctx context.Context) bool {
	f, ok := ctx.Value(recheckKey{}).(func() bool)
	return !ok || f()
}

// ClientOf is the throttle's key for the request's client, or empty when it
// cannot tell clients apart (no trusted client-IP header, or no credential).
func ClientOf(ctx context.Context) string {
	k, _ := ctx.Value(clientKeyKey{}).(string)
	return k
}

// Anonymous reports that the console has a credential and this request has no
// valid session, on a path the Gate lets through without one. False on an open
// console (nobody is asked to sign in, so nobody is a stranger) and on every
// request that did sign in.
func Anonymous(ctx context.Context) bool {
	v, _ := ctx.Value(anonymousKey{}).(bool)
	return v
}

// OperatorOf returns the request's operator, or empty when there is no session.
func OperatorOf(ctx context.Context) string {
	u, _ := ctx.Value(key{}).(string)
	return u
}

// ActingAs is the context of a request the engine makes to its own routes for
// a caller that has no session and was authenticated another way (an MCP
// token, checked by its handler): who is the operator the routes and the audit
// trail see. The request is nobody's anonymous visit, whatever the outer one
// was, and it has no session to re-check.
func ActingAs(ctx context.Context, who string) context.Context {
	ctx = context.WithValue(ctx, key{}, who)
	ctx = context.WithValue(ctx, anonymousKey{}, false)
	return context.WithValue(ctx, recheckKey{}, nil)
}

// WithRecheck and WithClient install what the Gate does, for a test that
// serves a handler without it.
func WithRecheck(ctx context.Context, f func() bool) context.Context {
	return context.WithValue(ctx, recheckKey{}, f)
}

func WithClient(ctx context.Context, k string) context.Context {
	return context.WithValue(ctx, clientKeyKey{}, k)
}
