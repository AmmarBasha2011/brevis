package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	tokensPath     = "/api/internal/tokens"
	tokensKind     = "endpoints"
	TokensEvery    = 30 * time.Second
	tokensTimeout  = 10 * time.Second
	maxTokensReply = 4 << 20

	// What the engine accepts in one sync, or answers 400 for.
	maxSyncUsed = 1000
	maxSyncName = 128
	maxSyncID   = 64
)

// tokenSource keeps the console's tokens: it asks the engine for their hashes
// and publishes the ring (env keys plus the engine's) for the guard to read.
//
// AN ENGINE OUTAGE LOCKS NOBODY OUT. The last good list stays until a newer
// one arrives, with no expiry: revoking needs the engine, so an outage hides
// no revocation. What matters is a service cut off from a live engine, and
// `brevis_tokens_list_age_seconds` is what shows that.
type tokenSource struct {
	url, bearer, kind, owner, instance string
	env                                *keyring
	every                              time.Duration
	now                                func() time.Time
	client                             *http.Client

	// onRing is told each new ring, so the server can swap it in.
	onRing func(*keyring)
	// log is where a state change is said; never a bearer, never the URL.
	log io.Writer

	mu     sync.Mutex
	ring   *keyring
	have   string
	synced bool
	used   map[string]bool
	ok     bool // the last attempt worked
	failed bool // a failure has been logged and no success since
	lastOK time.Time

	// manifest is what publishSelf sends: at start, and again whenever the
	// engine's sync answers that this service is not published (removed
	// while it was silent). nil publishes nothing.
	manifest      []byte
	publishDone   bool
	publishFailed bool
	// started is when this process started: the engine keeps the manifest
	// of the replica started last, so replicas never take turns.
	started time.Time
}

func newTokenSource(base, bearer, kind, owner, instance string, env *keyring, every time.Duration, now func() time.Time) *tokenSource {
	if env == nil {
		env = &keyring{}
	}
	return &tokenSource{
		url: strings.TrimRight(base, "/") + tokensPath, bearer: bearer, kind: kind, owner: owner,
		instance: instance, env: env, every: every, now: now, ring: env, used: map[string]bool{},
		started: now(),
		client: &http.Client{Timeout: tokensTimeout,
			// NO REDIRECT IS FOLLOWED, the endpoint call's reason: Go re-sends
			// Authorization to a redirect on the same host, handing the
			// service bearer to a path nobody chose.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
}

// Ring is the keys accepted now: the environment's and the engine's.
func (s *tokenSource) Ring() *keyring {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ring
}

// Used notes that a token authenticated a request; the next sync says so.
func (s *tokenSource) Used(id string) {
	s.mu.Lock()
	s.used[id] = true
	s.mu.Unlock()
}

// LastOK is when a sync last worked; zero is never.
func (s *tokenSource) LastOK() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastOK
}

// Run syncs now and then every interval, until ctx ends.
func (s *tokenSource) Run(ctx context.Context) {
	t := time.NewTicker(s.every)
	defer t.Stop()
	for {
		_ = s.sync(ctx)
		s.publishSelf(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

type tokensReply struct {
	Version string `json:"version"`
	// Publish is the engine asking for this service's manifest again.
	Publish bool `json:"publish"`
	Tokens  []struct {
		ID     string `json:"id"`
		Hash   string `json:"hash"`
		Tenant string `json:"tenant"`
	} `json:"tokens"`
}

// sync is one round trip. On any failure the list is kept and the ids used
// stay queued; the failure is said once per run of failures.
func (s *tokenSource) sync(ctx context.Context) error {
	err := s.exchange(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ok = err == nil
	switch {
	case err == nil:
		s.lastOK = s.now()
		if s.failed {
			s.say("console token list is being refreshed again")
		}
		s.failed = false
	case !s.failed:
		s.failed = true
		s.say("console token list refresh failing, keeping the last list: " + err.Error())
	}
	return err
}

func (s *tokenSource) say(msg string) {
	if s.log != nil {
		_, _ = fmt.Fprintf(s.log, "brevis-sql-api: %s\n", msg)
	}
}

func (s *tokenSource) exchange(ctx context.Context) error {
	s.mu.Lock()
	used := make([]string, 0, len(s.used))
	for id := range s.used {
		used = append(used, id)
	}
	have := s.have
	s.mu.Unlock()
	sort.Strings(used)
	// THE ENGINE ANSWERS 400 TO MORE THAN IT TAKES, and ids clear only after a
	// 200: an oversized batch would fail forever. The rest waits its turn.
	if len(used) > maxSyncUsed {
		used = used[:maxSyncUsed]
	}

	body, _ := json.Marshal(map[string]any{"kind": s.kind, "owner": s.owner,
		"instance": s.instance, "have": have, "used": used})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url, bytes.NewReader(body))
	if err != nil {
		return errors.New("the request could not be built")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.bearer)
	s.mu.Lock()
	if s.manifest != nil {
		// Headers, not body fields: an older engine refuses an unknown
		// field in this body and ignores an unknown header.
		sum := sha256.Sum256(s.manifest)
		req.Header.Set(headerManifestHash, hex.EncodeToString(sum[:]))
		req.Header.Set(headerStarted, s.started.UTC().Format(time.RFC3339Nano))
	}
	s.mu.Unlock()
	resp, err := s.client.Do(req)
	if err != nil {
		// A *url.Error carries the URL, userinfo included: say the cause only.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("the engine could not be reached: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("the engine answered %d (404 is the endpoint off, 401 a wrong token_from)", resp.StatusCode)
	}
	var reply tokensReply
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxTokensReply)).Decode(&reply); err != nil {
		return errors.New("the engine's answer is not the token list")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if reply.Publish {
		s.publishDone = false
	}
	// Only the ids sent are cleared: others may have been used meanwhile.
	for _, id := range used {
		delete(s.used, id)
	}
	if s.synced && reply.Version == s.have {
		return nil
	}
	ring, skipped := s.merge(reply)
	s.ring, s.synced = ring, true
	// A SKIPPED ENTRY TAKES NO VERSION: have becomes "", which no engine
	// version equals, so the next sync gets and applies the whole list again,
	// and the console keeps this replica pending, which is the truth. Keeping
	// the previous version instead would be a revocation bypass: versions are
	// content hashes, a later list (a token created, then revoked) can hash
	// back to it, the engine would answer "unchanged", and this ring, built
	// from another list, would keep the revoked token.
	s.have = ""
	if len(skipped) == 0 {
		s.have = reply.Version
	} else {
		s.say(fmt.Sprintf("the engine's list has malformed entries (%v), skipped; the rest is in force", skipped))
	}
	if s.onRing != nil {
		s.onRing(ring)
	}
	return nil
}

// merge is env ∪ engine, a hash once. The environment's entry wins a tie. A
// malformed entry is skipped, and its position (from 1) returned: one bad
// entry must not keep a revoke in another one out of force.
func (s *tokenSource) merge(reply tokensReply) (k *keyring, skipped []int) {
	k = &keyring{}
	seen := map[[sha256.Size]byte]bool{}
	add := func(h [sha256.Size]byte, tenant, id string) {
		if seen[h] {
			return
		}
		seen[h] = true
		k.hashes, k.tenants, k.ids = append(k.hashes, h), append(k.tenants, tenant), append(k.ids, id)
	}
	for i, h := range s.env.hashes {
		add(h, s.env.tenants[i], s.env.ids[i])
	}
	for i, t := range reply.Tokens {
		sum, err := hex.DecodeString(t.Hash)
		if err != nil || len(sum) != sha256.Size || t.ID == "" || len(t.ID) > maxSyncID || !tenantShape.MatchString(t.ID) || !tenantShape.MatchString(t.Tenant) {
			skipped = append(skipped, i+1)
			continue
		}
		var h [sha256.Size]byte
		copy(h[:], sum)
		add(h, t.Tenant, t.ID)
	}
	return k, skipped
}
