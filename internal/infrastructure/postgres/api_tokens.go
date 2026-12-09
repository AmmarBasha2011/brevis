package postgres

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math/big"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"brevis.sh/brevis/internal/domain/events"
)

var (
	ErrTokenNotFound = errors.New("token not found")
	ErrTokenRevoked  = errors.New("token revoked")
)

// APITokenRepo stores the bearer tokens of gateways and SQL APIs. Only the
// sha256 of a secret is kept: Create and Rotate return the secret once.
type APITokenRepo struct{ pool *Pool }

func NewAPITokenRepo(p *Pool) *APITokenRepo { return &APITokenRepo{pool: p} }

// APIToken is a token as the console lists it; never its secret or its hash.
type APIToken struct {
	ID, Name, Kind, Owner, Tenant, Prefix string
	// Scopes are the groups of MCP tools an mcp token may call; empty, never
	// nil, for a gateway's or an API's.
	Scopes                           []string
	CreatedAt                        time.Time
	RotatedAt, RevokedAt, LastUsedAt *time.Time
	PreviousUntil                    *time.Time
}

// TokenHash is what a replica checks a bearer against.
type TokenHash struct {
	ID, Tenant string
	Hash       [32]byte
}

// TokenSync is what a replica reports when it fetches its tokens. ConfirmedAt
// is when it last reported holding the current version; nil is never.
type TokenSync struct {
	Kind, Owner, Instance, Version string
	SeenAt                         time.Time
	ConfirmedAt                    *time.Time
}

// #nosec G101 -- column names, not a credential
const tokenColumns = `id, name, kind, owner, tenant, prefix, scopes, created_at, rotated_at, revoked_at, last_used_at,
	CASE WHEN previous_until > now() THEN previous_until END`

type scanner interface{ Scan(...any) error }

func scanToken(r scanner) (APIToken, error) {
	var t APIToken
	err := r.Scan(&t.ID, &t.Name, &t.Kind, &t.Owner, &t.Tenant, &t.Prefix, &t.Scopes, &t.CreatedAt,
		&t.RotatedAt, &t.RevokedAt, &t.LastUsedAt, &t.PreviousUntil)
	if t.Scopes == nil {
		t.Scopes = []string{}
	}
	return t, err
}

const base62 = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

// randomString draws n base62 characters one at a time: no modulo bias.
func randomString(n int) (string, error) {
	out := make([]byte, n)
	for i := range out {
		v, err := rand.Int(rand.Reader, big.NewInt(int64(len(base62))))
		if err != nil {
			return "", err
		}
		out[i] = base62[v.Int64()]
	}
	return string(out), nil
}

// newSecret is a secret and the hash that is stored in its place.
func newSecret() (string, []byte, error) {
	r, err := randomString(40)
	if err != nil {
		return "", nil, err
	}
	secret := "brv_" + r
	h := sha256.Sum256([]byte(secret))
	return secret, h[:], nil
}

// MCPKind and MCPOwner are an mcp token's kind and owner. It is the engine's
// own, so it names no service: the owner is a constant, and the tenant empty.
const (
	MCPKind  = "mcp"
	MCPOwner = "engine"
)

// Create makes a gateway's or an API's token and returns its secret, which is
// not kept.
func (r *APITokenRepo) Create(ctx context.Context, name, kind, owner, tenant, actor string) (APIToken, string, error) {
	return r.create(ctx, name, kind, owner, tenant, []string{}, actor)
}

// CreateMCP makes a token the engine's MCP endpoint accepts, holding the
// groups of tools it may call, and returns its secret, which is not kept.
// Which scopes exist is the caller's to check; that there is at least one is
// also the table's.
func (r *APITokenRepo) CreateMCP(ctx context.Context, name string, scopes []string, actor string) (APIToken, string, error) {
	return r.create(ctx, name, MCPKind, MCPOwner, "", scopes, actor)
}

func (r *APITokenRepo) create(ctx context.Context, name, kind, owner, tenant string, scopes []string, actor string) (APIToken, string, error) {
	id, err := randomString(16)
	if err != nil {
		return APIToken{}, "", err
	}
	secret, hash, err := newSecret()
	if err != nil {
		return APIToken{}, "", err
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return APIToken{}, "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tok, err := scanToken(tx.QueryRow(ctx, `
		INSERT INTO api_tokens (id, name, kind, owner, tenant, prefix, hash, scopes)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING `+tokenColumns,
		"tok_"+id, name, kind, owner, tenant, secret[:12], hash, scopes))
	if err != nil {
		return APIToken{}, "", err
	}
	if err := recordEvent(ctx, tx, events.TokenCreated, tok.ID, actor, tokenDetail(tok)); err != nil {
		return APIToken{}, "", err
	}
	return tok, secret, tx.Commit(ctx)
}

// Rotate gives a token a new secret under the same id. The old one is still
// accepted for grace; a grace of zero drops it at once. A second rotation while
// a grace runs keeps the OLDEST secret, not the one just replaced: the callers
// that never moved off it are the ones the grace is for, and the grace only
// grows.
func (r *APITokenRepo) Rotate(ctx context.Context, id string, grace time.Duration, actor string) (APIToken, string, error) {
	secret, hash, err := newSecret()
	if err != nil {
		return APIToken{}, "", err
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return APIToken{}, "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tok, err := scanToken(tx.QueryRow(ctx, `
		UPDATE api_tokens SET
			previous_hash  = CASE WHEN $3 > 0 THEN
				CASE WHEN previous_until > now() THEN previous_hash ELSE hash END END,
			previous_until = CASE WHEN $3 > 0 THEN
				CASE WHEN previous_until > now()
					THEN GREATEST(previous_until, now() + $3 * interval '1 second')
					ELSE now() + $3 * interval '1 second' END END,
			hash = $2, prefix = $4, rotated_at = now()
		WHERE id = $1 AND revoked_at IS NULL RETURNING `+tokenColumns,
		id, hash, grace.Seconds(), secret[:12]))
	if err != nil {
		return APIToken{}, "", r.notFoundOrRevoked(ctx, tx, id, err)
	}
	if err := recordEvent(ctx, tx, events.TokenRotated, tok.ID, actor, tokenDetail(tok)); err != nil {
		return APIToken{}, "", err
	}
	return tok, secret, tx.Commit(ctx)
}

// notFoundOrRevoked tells why an update that touched no row did.
func (r *APITokenRepo) notFoundOrRevoked(ctx context.Context, tx pgx.Tx, id string, err error) error {
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	var revoked bool
	if tx.QueryRow(ctx, `SELECT revoked_at IS NOT NULL FROM api_tokens WHERE id = $1`, id).Scan(&revoked) != nil {
		return ErrTokenNotFound
	}
	return ErrTokenRevoked
}

// Revoke ends a token. Revoking one already revoked changes nothing and
// records nothing.
func (r *APITokenRepo) Revoke(ctx context.Context, id, actor string) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tok, err := scanToken(tx.QueryRow(ctx, `
		UPDATE api_tokens SET revoked_at = now(), previous_hash = NULL, previous_until = NULL
		WHERE id = $1 AND revoked_at IS NULL RETURNING `+tokenColumns, id))
	if err != nil {
		if err := r.notFoundOrRevoked(ctx, tx, id, err); err != ErrTokenRevoked {
			return err
		}
		return nil
	}
	if err := recordEvent(ctx, tx, events.TokenRevoked, tok.ID, actor, tokenDetail(tok)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// tokenDetail is names only: never a secret, a prefix or a hash. An mcp
// token's scopes are part of what it is, so the log says what it may do.
func tokenDetail(t APIToken) map[string]any {
	d := map[string]any{"name": t.Name, "kind": t.Kind, "owner": t.Owner}
	if len(t.Scopes) > 0 {
		d["scopes"] = t.Scopes
	}
	return d
}

// List is every token, the newest first, revoked ones included.
func (r *APITokenRepo) List(ctx context.Context) ([]APIToken, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+tokenColumns+` FROM api_tokens ORDER BY created_at DESC, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []APIToken
	for rows.Next() {
		t, err := scanToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// Active is what one gateway or API accepts: the hash of every token not
// revoked, and the previous one while its grace lasts. version names exactly
// that set, so it changes on create, rotate, revoke and when a grace ends.
func (r *APITokenRepo) Active(ctx context.Context, kind, owner string) (string, []TokenHash, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT id, tenant, hash FROM api_tokens WHERE kind = $1 AND owner = $2 AND revoked_at IS NULL
		UNION ALL
		SELECT id, tenant, previous_hash FROM api_tokens
		WHERE kind = $1 AND owner = $2 AND revoked_at IS NULL AND previous_hash IS NOT NULL AND previous_until > now()`,
		kind, owner)
	if err != nil {
		return "", nil, err
	}
	defer rows.Close()
	var out []TokenHash
	for rows.Next() {
		var h TokenHash
		var raw []byte
		if err := rows.Scan(&h.ID, &h.Tenant, &raw); err != nil {
			return "", nil, err
		}
		copy(h.Hash[:], raw)
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		return "", nil, err
	}
	return tokensVersion(out), out, nil
}

// tokensVersion sorts the hashes and names exactly that set.
func tokensVersion(out []TokenHash) string {
	sort.Slice(out, func(i, j int) bool {
		if out[i].ID != out[j].ID {
			return out[i].ID < out[j].ID
		}
		return hex.EncodeToString(out[i].Hash[:]) < hex.EncodeToString(out[j].Hash[:])
	})
	sum := sha256.New()
	for _, h := range out {
		sum.Write([]byte(h.ID + "|" + hex.EncodeToString(h.Hash[:]) + "\n"))
	}
	return hex.EncodeToString(sum.Sum(nil))
}

// MCPToken is what the engine checks an MCP bearer against: a hash, and who
// the token is. A token inside a rotation's grace is two of these.
type MCPToken struct {
	ID, Name string
	Scopes   []string
	Hash     [32]byte
}

// ActiveMCP is what the engine accepts on /mcp: every mcp token not revoked,
// and its previous secret while the grace lasts. The version is the one
// Active gives for the same set, so Sync confirms the engine as it does a
// service.
func (r *APITokenRepo) ActiveMCP(ctx context.Context) (string, []MCPToken, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT id, name, scopes, hash FROM api_tokens WHERE kind = $1 AND owner = $2 AND revoked_at IS NULL
		UNION ALL
		SELECT id, name, scopes, previous_hash FROM api_tokens
		WHERE kind = $1 AND owner = $2 AND revoked_at IS NULL AND previous_hash IS NOT NULL AND previous_until > now()`,
		MCPKind, MCPOwner)
	if err != nil {
		return "", nil, err
	}
	defer rows.Close()
	var out []MCPToken
	var hashes []TokenHash
	for rows.Next() {
		var m MCPToken
		var raw []byte
		if err := rows.Scan(&m.ID, &m.Name, &m.Scopes, &raw); err != nil {
			return "", nil, err
		}
		copy(m.Hash[:], raw)
		if m.Scopes == nil {
			m.Scopes = []string{}
		}
		out = append(out, m)
		hashes = append(hashes, TokenHash{ID: m.ID, Hash: m.Hash})
	}
	if err := rows.Err(); err != nil {
		return "", nil, err
	}
	return tokensVersion(hashes), out, nil
}

// Sync records the version a replica holds and marks the tokens it saw used.
// confirmed_at moves only when that version is current: it is what says a
// change has reached the replica, so a replica behind keeps its old one.
func (r *APITokenRepo) Sync(ctx context.Context, s TokenSync, current string, used []string) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// shortcut: a change committing between the caller's Active read and this now() can read as
	// confirmed for up to one interval (~30 s): the replica receives that list on its next sync, which
	// makes the claim true. Closing it needs version-based confirmation, if the window ever matters.
	if _, err := tx.Exec(ctx, `
		INSERT INTO api_token_syncs (kind, owner, instance, version, seen_at, confirmed_at)
		VALUES ($1, $2, $3, $4, now(), CASE WHEN $5 THEN now() END)
		ON CONFLICT (kind, owner, instance) DO UPDATE SET version = EXCLUDED.version, seen_at = now(),
			confirmed_at = COALESCE(EXCLUDED.confirmed_at, api_token_syncs.confirmed_at)`,
		s.Kind, s.Owner, s.Instance, s.Version, s.Version == current); err != nil {
		return err
	}
	if len(used) > 0 {
		if _, err := tx.Exec(ctx, `
			UPDATE api_tokens SET last_used_at = now() WHERE kind = $1 AND owner = $2 AND id = ANY($3)`,
			s.Kind, s.Owner, used); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// Syncs is what every replica last reported.
func (r *APITokenRepo) Syncs(ctx context.Context) ([]TokenSync, error) {
	rows, err := r.pool.Query(ctx, `SELECT kind, owner, instance, version, seen_at, confirmed_at FROM api_token_syncs ORDER BY kind, owner, instance`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TokenSync
	for rows.Next() {
		var s TokenSync
		if err := rows.Scan(&s.Kind, &s.Owner, &s.Instance, &s.Version, &s.SeenAt, &s.ConfirmedAt); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// LivePods is how many replicas of each gateway and API the collector scraped
// within the last `within`, keyed "kind/owner". The Tokens page compares it with
// the replicas that synced, so a pod that never fetches its tokens is not
// simply absent from the list.
func (r *APITokenRepo) LivePods(ctx context.Context, within time.Duration) (map[string]int, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT kind, owner, count(*) FROM metric_sources
		WHERE kind IN ('gateway', 'endpoints') AND last_ok > now() - $1 * interval '1 second'
		GROUP BY kind, owner`, within.Seconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var kind, owner string
		var n int
		if err := rows.Scan(&kind, &owner, &n); err != nil {
			return nil, err
		}
		out[kind+"/"+owner] = n
	}
	return out, rows.Err()
}

// Targets are what the form offers: the gateways and APIs the collector found
// plus the owners that already have a token (a service that is down is still a
// service), and the tenants in use. Each is sorted, without repeats.
func (r *APITokenRepo) Targets(ctx context.Context) (gateway, endpoints, tenants []string, err error) {
	rows, err := r.pool.Query(ctx, `
		SELECT kind, owner FROM metric_sources WHERE kind IN ('gateway', 'endpoints')
		UNION SELECT kind, owner FROM api_tokens WHERE kind IN ('gateway', 'endpoints')
		ORDER BY 1, 2`)
	if err != nil {
		return nil, nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var kind, owner string
		if err := rows.Scan(&kind, &owner); err != nil {
			return nil, nil, nil, err
		}
		if kind == "gateway" {
			gateway = append(gateway, owner)
		} else {
			endpoints = append(endpoints, owner)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, nil, err
	}
	trows, err := r.pool.Query(ctx, `SELECT DISTINCT tenant FROM api_tokens WHERE tenant <> '' ORDER BY 1`)
	if err != nil {
		return nil, nil, nil, err
	}
	defer trows.Close()
	for trows.Next() {
		var t string
		if err := trows.Scan(&t); err != nil {
			return nil, nil, nil, err
		}
		tenants = append(tenants, t)
	}
	return gateway, endpoints, tenants, trows.Err()
}
