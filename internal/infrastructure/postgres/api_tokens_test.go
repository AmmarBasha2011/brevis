package postgres_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"brevis.sh/brevis/internal/infrastructure/postgres"
	"brevis.sh/brevis/internal/mcp"
)

// apiTokensDB truncates the token tables AND NOTHING ELSE, for the reason
// endpointsDB gives: the test database is shared by every package.
func apiTokensDB(t *testing.T) *postgres.Pool {
	t.Helper()
	url := os.Getenv("BREVIS_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set BREVIS_TEST_DATABASE_URL to run the token repository tests (make up)")
	}
	pool, err := postgres.New(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(context.Background(), `TRUNCATE api_tokens, api_token_syncs`); err != nil {
		t.Fatal(err)
	}
	return pool
}

// A CREATED TOKEN IS ACTIVE, and what is stored is the secret's hash, never
// the secret.
func TestACreatedTokenIsActiveAndItsSecretHashesToIt(t *testing.T) {
	ctx := context.Background()
	repo := postgres.NewAPITokenRepo(apiTokensDB(t))
	tok, secret, err := repo.Create(ctx, "ci", "gateway", "intake", "acme", "costa")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(secret, "brv_") || tok.Prefix != secret[:12] || !strings.HasPrefix(tok.ID, "tok_") || len(tok.ID) != 20 {
		t.Errorf("id %q, prefix %q: not the documented shapes", tok.ID, tok.Prefix)
	}
	_, hashes, err := repo.Active(ctx, "gateway", "intake")
	if err != nil {
		t.Fatal(err)
	}
	if len(hashes) != 1 || hashes[0].ID != tok.ID || hashes[0].Tenant != "acme" || hashes[0].Hash != sha256.Sum256([]byte(secret)) {
		t.Errorf("active = %+v; want the one token with sha256(secret)", hashes)
	}
}

// A ROTATED TOKEN KEEPS ITS ID and accepts the old secret for the grace
// period; no grace drops the old one at once.
func TestARotatedTokenAcceptsBothSecretsUntilTheGraceEnds(t *testing.T) {
	ctx := context.Background()
	repo := postgres.NewAPITokenRepo(apiTokensDB(t))
	tok, old, err := repo.Create(ctx, "ci", "gateway", "intake", "", "costa")
	if err != nil {
		t.Fatal(err)
	}
	rotated, fresh, err := repo.Rotate(ctx, tok.ID, time.Hour, "costa")
	if err != nil {
		t.Fatal(err)
	}
	if rotated.ID != tok.ID || rotated.RotatedAt == nil || rotated.PreviousUntil == nil || fresh == old {
		t.Fatalf("rotated = %+v", rotated)
	}
	_, hashes, _ := repo.Active(ctx, "gateway", "intake")
	if len(hashes) != 2 || hashes[0].ID != tok.ID || hashes[1].ID != tok.ID || hashes[0].Hash == hashes[1].Hash {
		t.Errorf("with a grace: %+v; want both hashes under one id", hashes)
	}
	if _, _, err := repo.Rotate(ctx, tok.ID, 0, "costa"); err != nil {
		t.Fatal(err)
	}
	_, hashes, _ = repo.Active(ctx, "gateway", "intake")
	if len(hashes) != 1 {
		t.Errorf("without a grace: %d hashes; want 1", len(hashes))
	}
	if _, _, err := repo.Rotate(ctx, "tok_missing", 0, "costa"); err != postgres.ErrTokenNotFound {
		t.Errorf("rotating a missing token = %v; want ErrTokenNotFound", err)
	}
}

// A GRACE THAT ENDED changes the version, so a replica still holding the old
// secret is seen to be behind.
func TestAnExpiredGraceChangesTheVersionAndDropsTheOldHash(t *testing.T) {
	ctx := context.Background()
	pool := apiTokensDB(t)
	repo := postgres.NewAPITokenRepo(pool)
	tok, _, _ := repo.Create(ctx, "ci", "gateway", "intake", "", "costa")
	if _, _, err := repo.Rotate(ctx, tok.ID, time.Hour, "costa"); err != nil {
		t.Fatal(err)
	}
	before, _, _ := repo.Active(ctx, "gateway", "intake")
	if _, err := pool.Exec(ctx, `UPDATE api_tokens SET previous_until = now() - interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	after, hashes, _ := repo.Active(ctx, "gateway", "intake")
	if len(hashes) != 1 || after == before {
		t.Errorf("after the grace: %d hashes, version changed %v", len(hashes), after != before)
	}
}

// A REVOKED TOKEN LEAVES THE ACTIVE LIST, stays in the list the console
// shows, and revoking twice is not an error.
func TestARevokedTokenLeavesTheActiveListAndChangesItsVersion(t *testing.T) {
	ctx := context.Background()
	repo := postgres.NewAPITokenRepo(apiTokensDB(t))
	tok, _, _ := repo.Create(ctx, "ci", "endpoints", "sales", "", "costa")
	before, _, _ := repo.Active(ctx, "endpoints", "sales")
	if err := repo.Revoke(ctx, tok.ID, "costa"); err != nil {
		t.Fatal(err)
	}
	if err := repo.Revoke(ctx, tok.ID, "costa"); err != nil {
		t.Errorf("revoking twice = %v; want nil", err)
	}
	after, hashes, _ := repo.Active(ctx, "endpoints", "sales")
	if len(hashes) != 0 || after == before {
		t.Errorf("after revoking: %d hashes, version changed %v", len(hashes), after != before)
	}
	all, err := repo.List(ctx)
	if err != nil || len(all) != 1 || all[0].RevokedAt == nil {
		t.Errorf("list = %+v, %v; want the revoked token still there", all, err)
	}
	if err := repo.Revoke(ctx, "tok_missing", "costa"); err != postgres.ErrTokenNotFound {
		t.Errorf("revoking a missing token = %v; want ErrTokenNotFound", err)
	}
	if _, _, err := repo.Rotate(ctx, tok.ID, 0, "costa"); err != postgres.ErrTokenRevoked {
		t.Errorf("rotating a revoked token = %v; want ErrTokenRevoked", err)
	}
}

func TestActiveListsOnlyItsOwnKindAndOwner(t *testing.T) {
	ctx := context.Background()
	repo := postgres.NewAPITokenRepo(apiTokensDB(t))
	for _, c := range [][2]string{{"gateway", "intake"}, {"gateway", "other"}, {"endpoints", "intake"}} {
		if _, _, err := repo.Create(ctx, "t", c[0], c[1], "", "costa"); err != nil {
			t.Fatal(err)
		}
	}
	_, hashes, err := repo.Active(ctx, "gateway", "intake")
	if err != nil || len(hashes) != 1 {
		t.Errorf("active = %d hashes, %v; want 1", len(hashes), err)
	}
}

// A SYNC RECORDS WHAT A REPLICA HOLDS and which tokens it saw used.
func TestSyncMarksUsedTokensAndRecordsTheVersion(t *testing.T) {
	ctx := context.Background()
	repo := postgres.NewAPITokenRepo(apiTokensDB(t))
	used, _, _ := repo.Create(ctx, "a", "gateway", "intake", "", "costa")
	idle, _, _ := repo.Create(ctx, "b", "gateway", "intake", "", "costa")
	elsewhere, _, _ := repo.Create(ctx, "c", "gateway", "other", "", "costa")
	s := postgres.TokenSync{Kind: "gateway", Owner: "intake", Instance: "10.0.0.1:8080", Version: "v1"}
	if err := repo.Sync(ctx, s, "", []string{used.ID, elsewhere.ID}); err != nil {
		t.Fatal(err)
	}
	s.Version = "v2"
	if err := repo.Sync(ctx, s, "", nil); err != nil {
		t.Fatal(err)
	}
	syncs, err := repo.Syncs(ctx)
	if err != nil || len(syncs) != 1 || syncs[0].Version != "v2" || syncs[0].SeenAt.IsZero() {
		t.Fatalf("syncs = %+v, %v; want one row at v2", syncs, err)
	}
	last := map[string]*time.Time{}
	all, _ := repo.List(ctx)
	for _, a := range all {
		last[a.ID] = a.LastUsedAt
	}
	if last[used.ID] == nil || last[idle.ID] != nil || last[elsewhere.ID] != nil {
		t.Errorf("last used = %v; want only the used token of that owner", last)
	}
}

// A SECOND ROTATION INSIDE THE GRACE KEEPS THE OLDEST SECRET: the callers
// still on it are who the grace is for, and the grace never shrinks.
func TestASecondRotationInsideTheGraceKeepsTheOldestSecret(t *testing.T) {
	ctx := context.Background()
	pool := apiTokensDB(t)
	repo := postgres.NewAPITokenRepo(pool)
	tok, first, _ := repo.Create(ctx, "ci", "gateway", "intake", "", "costa")
	once, second, err := repo.Rotate(ctx, tok.ID, 7*24*time.Hour, "costa")
	if err != nil {
		t.Fatal(err)
	}
	twice, third, err := repo.Rotate(ctx, tok.ID, time.Hour, "costa")
	if err != nil {
		t.Fatal(err)
	}
	_, hashes, _ := repo.Active(ctx, "gateway", "intake")
	got := map[[32]byte]bool{}
	for _, h := range hashes {
		got[h.Hash] = true
	}
	if len(hashes) != 2 || !got[sha256.Sum256([]byte(first))] || !got[sha256.Sum256([]byte(third))] || got[sha256.Sum256([]byte(second))] {
		t.Errorf("after two rotations: %d hashes, first %v, second %v, third %v; want the first and the third",
			len(hashes), got[sha256.Sum256([]byte(first))], got[sha256.Sum256([]byte(second))], got[sha256.Sum256([]byte(third))])
	}
	if twice.PreviousUntil == nil || twice.PreviousUntil.Before(*once.PreviousUntil) {
		t.Errorf("the grace shrank: %v after %v", twice.PreviousUntil, once.PreviousUntil)
	}
	// Once the grace is over, a rotation keeps the secret it replaces again.
	if _, err := pool.Exec(ctx, `UPDATE api_tokens SET previous_until = now() - interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	if _, fourth, err := repo.Rotate(ctx, tok.ID, time.Hour, "costa"); err != nil {
		t.Fatal(err)
	} else {
		_, hashes, _ = repo.Active(ctx, "gateway", "intake")
		if len(hashes) != 2 || (hashes[0].Hash != sha256.Sum256([]byte(third)) && hashes[1].Hash != sha256.Sum256([]byte(third))) ||
			(hashes[0].Hash != sha256.Sum256([]byte(fourth)) && hashes[1].Hash != sha256.Sum256([]byte(fourth))) {
			t.Errorf("after the grace ended: want the third and the fourth secrets, got %d hashes", len(hashes))
		}
	}
}

// CONFIRMED_AT MOVES ONLY ON THE CURRENT VERSION: a replica that reports an
// older one keeps the time it last held a current list.
func TestSyncSetsConfirmedAtOnlyWhenTheReplicaHoldsTheCurrentVersion(t *testing.T) {
	ctx := context.Background()
	repo := postgres.NewAPITokenRepo(apiTokensDB(t))
	s := postgres.TokenSync{Kind: "gateway", Owner: "intake", Instance: "a", Version: "v1"}
	read := func() *time.Time {
		t.Helper()
		syncs, err := repo.Syncs(ctx)
		if err != nil || len(syncs) != 1 {
			t.Fatalf("syncs = %+v, %v", syncs, err)
		}
		return syncs[0].ConfirmedAt
	}
	if err := repo.Sync(ctx, s, "v2", nil); err != nil {
		t.Fatal(err)
	}
	if c := read(); c != nil {
		t.Fatalf("confirmed at %v while behind; want never", c)
	}
	s.Version = "v2"
	if err := repo.Sync(ctx, s, "v2", nil); err != nil {
		t.Fatal(err)
	}
	first := read()
	if first == nil {
		t.Fatal("not confirmed on the current version")
	}
	s.Version = "v2"
	if err := repo.Sync(ctx, s, "v3", nil); err != nil {
		t.Fatal(err)
	}
	if c := read(); c == nil || !c.Equal(*first) {
		t.Errorf("confirmed at %v after a sync behind; want it kept at %v", c, first)
	}
}

// NO EVENT CARRIES A SECRET: each mutation is one event, in its transaction.
func TestEveryMutationRecordsAnEventWithoutTheSecret(t *testing.T) {
	ctx := context.Background()
	pool := apiTokensDB(t)
	if _, err := pool.Exec(ctx, `DELETE FROM events WHERE kind LIKE 'token.%'`); err != nil {
		t.Fatal(err)
	}
	repo := postgres.NewAPITokenRepo(pool)
	tok, s1, _ := repo.Create(ctx, "ci", "gateway", "intake", "", "costa")
	_, s2, _ := repo.Rotate(ctx, tok.ID, 0, "costa")
	if err := repo.Revoke(ctx, tok.ID, "costa"); err != nil {
		t.Fatal(err)
	}
	rows, err := pool.Query(ctx, `SELECT kind, subject, actor, detail::text FROM events WHERE kind LIKE 'token.%' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var kinds []string
	for rows.Next() {
		var kind, subject, actor, detail string
		if err := rows.Scan(&kind, &subject, &actor, &detail); err != nil {
			t.Fatal(err)
		}
		kinds = append(kinds, kind)
		if subject != tok.ID || actor != "costa" || !strings.Contains(detail, `"ci"`) ||
			strings.Contains(detail, s1) || strings.Contains(detail, s2) {
			t.Errorf("%s: subject %q actor %q detail %s", kind, subject, actor, detail)
		}
	}
	if strings.Join(kinds, ",") != "token.created,token.rotated,token.revoked" {
		t.Errorf("events = %v", kinds)
	}
}

// THE FORM'S CHOICES: the services the collector found, plus the owners that
// already have a token (a service that is down must still be listed), and the
// tenants in use. Sorted, no repeats, no empty tenant.
func TestTheTargetsAreTheFoundServicesAndTheOwnersAlreadyUsed(t *testing.T) {
	ctx := context.Background()
	pool := apiTokensDB(t)
	if _, err := pool.Exec(ctx, `DELETE FROM metric_sources WHERE owner LIKE 'tgt-%'`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, `DELETE FROM metric_sources WHERE owner LIKE 'tgt-%'`) })
	for _, s := range [][2]string{{"gateway", "tgt-b"}, {"gateway", "tgt-b"}, {"endpoints", "tgt-api"}} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO metric_sources (kind, owner, instance, started_at, interval_seconds)
			VALUES ($1, $2, gen_random_uuid()::text, now(), 15)`, s[0], s[1]); err != nil {
			t.Fatal(err)
		}
	}
	repo := postgres.NewAPITokenRepo(pool)
	for _, c := range [][4]string{{"gateway", "tgt-a", "", "x"}, {"endpoints", "tgt-api", "zeta", "x"}, {"endpoints", "tgt-old", "acme", "x"}, {"endpoints", "tgt-old", "acme", "y"}} {
		if _, _, err := repo.Create(ctx, "n", c[0], c[1], c[2], "costa"); err != nil {
			t.Fatal(err)
		}
	}
	gw, ep, tn, err := repo.Targets(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pick := func(all []string) []string {
		var out []string
		for _, s := range all {
			if strings.HasPrefix(s, "tgt-") {
				out = append(out, s)
			}
		}
		return out
	}
	if got := strings.Join(pick(gw), ","); got != "tgt-a,tgt-b" {
		t.Errorf("gateways = %q", got)
	}
	if got := strings.Join(pick(ep), ","); got != "tgt-api,tgt-old" {
		t.Errorf("endpoints = %q", got)
	}
	if got := strings.Join(tn, ","); got != "acme,zeta" {
		t.Errorf("tenants = %q", got)
	}
}

// LIVE PODS ARE THE ONES THE COLLECTOR SCRAPED LATELY: two pods of a gateway
// count two, a pod whose last good scrape is old counts nothing, and streams
// are not services that hold tokens.
func TestLivePodsCountsTheRecentlyScrapedReplicasOfEachService(t *testing.T) {
	ctx := context.Background()
	pool := apiTokensDB(t)
	clean := func() { _, _ = pool.Exec(ctx, `DELETE FROM metric_sources WHERE owner LIKE 'live-%'`) }
	clean()
	t.Cleanup(clean)
	for _, s := range []struct {
		kind, owner string
		ago         string
	}{{"gateway", "live-gw", "10 seconds"}, {"gateway", "live-gw", "20 seconds"}, {"endpoints", "live-api", "5 minutes"}, {"streams", "live-gw", "1 second"}} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO metric_sources (kind, owner, instance, started_at, interval_seconds, last_ok)
			VALUES ($1, $2, gen_random_uuid()::text, now(), 15, now() - $3::interval)`, s.kind, s.owner, s.ago); err != nil {
			t.Fatal(err)
		}
	}
	pods, err := postgres.NewAPITokenRepo(pool).LivePods(ctx, 2*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if pods["gateway/live-gw"] != 2 || pods["endpoints/live-api"] != 0 || pods["streams/live-gw"] != 0 {
		t.Errorf("live pods = %v", pods)
	}
}

// AN MCP TOKEN IS THE ENGINE'S OWN: it names no service and no tenant, and
// what it carries instead is the groups of tools it may call.
func TestAnMCPTokenKeepsItsScopes(t *testing.T) {
	ctx := context.Background()
	repo := postgres.NewAPITokenRepo(apiTokensDB(t))
	tok, secret, err := repo.CreateMCP(ctx, "analyst", []string{"runs", "workflows"}, "costa")
	if err != nil {
		t.Fatal(err)
	}
	if tok.Kind != "mcp" || tok.Owner != "engine" || tok.Tenant != "" || strings.Join(tok.Scopes, ",") != "runs,workflows" {
		t.Errorf("created = %+v; want an mcp token of the engine with its two scopes", tok)
	}
	list, err := repo.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || strings.Join(list[0].Scopes, ",") != "runs,workflows" {
		t.Errorf("listed = %+v; want the scopes back", list)
	}
	_, hashes, err := repo.Active(ctx, "mcp", "engine")
	if err != nil {
		t.Fatal(err)
	}
	if len(hashes) != 1 || hashes[0].ID != tok.ID || hashes[0].Hash != sha256.Sum256([]byte(secret)) {
		t.Errorf("active = %+v; want the one token with sha256(secret)", hashes)
	}
}

// A GATEWAY'S TOKEN HAS NO SCOPES, and it lists as an empty set rather than
// a null the console would have to guard against.
func TestATokenOfAServiceListsNoScopes(t *testing.T) {
	ctx := context.Background()
	repo := postgres.NewAPITokenRepo(apiTokensDB(t))
	tok, _, err := repo.Create(ctx, "ci", "gateway", "intake", "", "costa")
	if err != nil {
		t.Fatal(err)
	}
	if tok.Scopes == nil || len(tok.Scopes) != 0 {
		t.Errorf("scopes = %#v; want empty and not nil", tok.Scopes)
	}
}

// THE DATABASE HOLDS THE RULE, not only the handler: scopes are an mcp token's
// and an mcp token is the engine's, whoever writes the row.
func TestTheDatabaseRefusesScopesOnTheWrongToken(t *testing.T) {
	ctx := context.Background()
	pool := apiTokensDB(t)
	for name, c := range map[string]struct {
		kind, owner, tenant, scopes string
	}{
		"an mcp token with no scope":      {"mcp", "engine", "", "{}"},
		"a gateway token with a scope":    {"gateway", "intake", "", "{runs}"},
		"an mcp token of a service":       {"mcp", "intake", "", "{runs}"},
		"an mcp token with a tenant":      {"mcp", "engine", "acme", "{runs}"},
		"a kind the engine does not know": {"other", "engine", "", "{}"},
	} {
		_, err := pool.Exec(ctx, `
			INSERT INTO api_tokens (id, name, kind, owner, tenant, prefix, hash, scopes)
			VALUES (gen_random_uuid()::text, 'n', $1, $2, $3, 'brv_x', sha256(gen_random_uuid()::text::bytea), $4::text[])`,
			c.kind, c.owner, c.tenant, c.scopes)
		if err == nil {
			t.Errorf("%s was stored", name)
		}
	}
}

// THE EVENT SAYS WHAT THE TOKEN MAY DO: an operator reading the log sees that
// a token able to trigger was made, without opening the token.
func TestCreatingAnMCPTokenRecordsItsScopes(t *testing.T) {
	ctx := context.Background()
	pool := apiTokensDB(t)
	if _, err := pool.Exec(ctx, `DELETE FROM events WHERE kind LIKE 'token.%'`); err != nil {
		t.Fatal(err)
	}
	tok, secret, err := postgres.NewAPITokenRepo(pool).CreateMCP(ctx, "operator", []string{"runs", "trigger"}, "costa")
	if err != nil {
		t.Fatal(err)
	}
	var detail string
	if err := pool.QueryRow(ctx, `SELECT detail::text FROM events WHERE kind = 'token.created' AND subject = $1`, tok.ID).Scan(&detail); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(detail, `"trigger"`) || !strings.Contains(detail, `"runs"`) || strings.Contains(detail, secret) {
		t.Errorf("detail = %s; want the scopes and never the secret", detail)
	}
}

// THE ENGINE IS NOT A SERVICE THE FORM OFFERS: an mcp token's owner is in
// neither list, where it would be a gateway or an API nobody deployed.
func TestTheTargetsLeaveTheEngineOut(t *testing.T) {
	ctx := context.Background()
	repo := postgres.NewAPITokenRepo(apiTokensDB(t))
	if _, _, err := repo.CreateMCP(ctx, "analyst", []string{"runs"}, "costa"); err != nil {
		t.Fatal(err)
	}
	gw, ep, _, err := repo.Targets(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range append(gw, ep...) {
		if o == "engine" {
			t.Errorf("gateways %v, endpoints %v; the engine is listed as a service", gw, ep)
		}
	}
}

// WHAT THE ENGINE CHECKS AN MCP BEARER AGAINST carries who the token is and
// what it may do: the name for the audit, the scopes for the tools. A
// gateway's token is never in it, and a revoked one leaves it.
func TestTheActiveMCPListCarriesNamesAndScopes(t *testing.T) {
	ctx := context.Background()
	repo := postgres.NewAPITokenRepo(apiTokensDB(t))
	if _, _, err := repo.Create(ctx, "ci", "gateway", "ingest", "", "costa"); err != nil {
		t.Fatal(err)
	}
	gone, _, err := repo.CreateMCP(ctx, "old-agent", []string{"runs"}, "costa")
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Revoke(ctx, gone.ID, "costa"); err != nil {
		t.Fatal(err)
	}
	tok, secret, err := repo.CreateMCP(ctx, "analyst", []string{"runs", "sql"}, "costa")
	if err != nil {
		t.Fatal(err)
	}
	version, list, err := repo.ActiveMCP(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].ID != tok.ID || list[0].Name != "analyst" ||
		strings.Join(list[0].Scopes, ",") != "runs,sql" || list[0].Hash != sha256.Sum256([]byte(secret)) {
		t.Fatalf("active = %+v; want the one live mcp token with its name, scopes and sha256(secret)", list)
	}
	// One version for the two readers: the sync confirms a replica by it.
	if want, _, err := repo.Active(ctx, postgres.MCPKind, postgres.MCPOwner); err != nil || version != want {
		t.Errorf("version = %q, Active's = %q (%v); want the same", version, want, err)
	}
}

// A rotated mcp token answers to both secrets while the grace lasts, and to
// the new one alone without a grace.
func TestARotatedMCPTokenKeepsItsOldSecretForTheGrace(t *testing.T) {
	ctx := context.Background()
	repo := postgres.NewAPITokenRepo(apiTokensDB(t))
	tok, old, err := repo.CreateMCP(ctx, "analyst", []string{"runs"}, "costa")
	if err != nil {
		t.Fatal(err)
	}
	_, fresh, err := repo.Rotate(ctx, tok.ID, time.Hour, "costa")
	if err != nil {
		t.Fatal(err)
	}
	_, list, err := repo.ActiveMCP(ctx)
	if err != nil {
		t.Fatal(err)
	}
	have := map[[32]byte]bool{}
	for _, m := range list {
		if m.ID != tok.ID || m.Name != "analyst" || strings.Join(m.Scopes, ",") != "runs" {
			t.Errorf("entry = %+v; want the rotated token under both hashes", m)
		}
		have[m.Hash] = true
	}
	if len(list) != 2 || !have[sha256.Sum256([]byte(old))] || !have[sha256.Sum256([]byte(fresh))] {
		t.Fatalf("active = %+v; want the old and the new secret during the grace", list)
	}
	_, last, err := repo.Rotate(ctx, tok.ID, 0, "costa")
	if err != nil {
		t.Fatal(err)
	}
	_, list, err = repo.ActiveMCP(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Hash != sha256.Sum256([]byte(last)) {
		t.Errorf("active = %+v; want the newest secret alone once no grace is given", list)
	}
}

// THE ENGINE'S OWN CHECK, OVER THE REAL TABLE: a token made for an agent
// authenticates with its scopes, the use reaches last_used_at with the next
// refresh, the engine shows as a replica holding the current list, and a
// revoke is in force one refresh later.
func TestTheEngineAuthenticatesAnMCPTokenFromTheTable(t *testing.T) {
	ctx := context.Background()
	repo := postgres.NewAPITokenRepo(apiTokensDB(t))
	tok, secret, err := repo.CreateMCP(ctx, "analyst", []string{"runs", "sql"}, "costa")
	if err != nil {
		t.Fatal(err)
	}
	_, other, err := repo.Create(ctx, "ci", "gateway", "ingest", "", "costa")
	if err != nil {
		t.Fatal(err)
	}
	auth := mcp.NewTokenAuth(repo, "engine-1", slog.New(slog.NewTextHandler(io.Discard, nil)))

	p, err := auth.Authenticate(ctx, secret)
	if err != nil {
		t.Fatal(err)
	}
	if p.TokenID != tok.ID || p.Name != "analyst" || strings.Join(p.Scopes, ",") != "runs,sql" {
		t.Errorf("principal = %+v; want the token with its scopes", p)
	}
	if _, err := auth.Authenticate(ctx, other); !errors.Is(err, mcp.ErrNoToken) {
		t.Errorf("a gateway's token: err = %v; want ErrNoToken", err)
	}
	if err := auth.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	list, err := repo.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range list {
		if used := x.LastUsedAt != nil; used != (x.ID == tok.ID) {
			t.Errorf("%s: used = %v; want only the mcp token marked", x.Name, used)
		}
	}
	syncs, err := repo.Syncs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(syncs) != 1 || syncs[0].Kind != "mcp" || syncs[0].Owner != "engine" || syncs[0].Instance != "engine-1" || syncs[0].ConfirmedAt == nil {
		t.Errorf("syncs = %+v; want the engine as one replica that confirmed the list", syncs)
	}

	if err := repo.Revoke(ctx, tok.ID, "costa"); err != nil {
		t.Fatal(err)
	}
	if err := auth.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := auth.Authenticate(ctx, secret); !errors.Is(err, mcp.ErrNoToken) {
		t.Errorf("after the revoke: err = %v; want ErrNoToken", err)
	}
}
