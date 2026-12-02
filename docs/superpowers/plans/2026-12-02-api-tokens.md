# API Tokens Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Console-managed, named, rotatable, revocable API tokens for `brevis-sql-api` and the ingestion gateway, with per-token metrics, alongside today's env-var keys.

**Architecture:** Tokens live in the engine's Postgres (`api_tokens`). The console manages them through session-gated JSON endpoints. sql-api and gateway poll an engine internal endpoint every 30 s with a service bearer, merge the answer with their env keys into an atomically swapped key ring, report which tokens they saw used and which list version they hold, and export per-token Prometheus series that the existing collector stores as a new metrics kind.

**Tech Stack:** Go (engine root module, `sql/`, `gateway/` — separate modules, no imports between them), Postgres + goose, React + TanStack Query SPA, hand-written Prometheus exposition.

**Spec:** `docs/superpowers/specs/2026-12-02-api-tokens-design.md`

## Global Constraints

- All code, identifiers, schema, test names, comments: American English. Catalog text in all 11 `web/i18n/locales/*.json`.
- The server has no language: new failures are `apiCode`s in `internal/api/apierror.go`, mirrored in `web/spa/src/api/errors.tsx` and every catalog.
- Migrations append-only: new file `migrations/00036_api_tokens.sql` with Up and Down (tests migrate down past it).
- Secrets: `brv_` + base62 of 32 random bytes; only `sha256(secret)` is stored; the secret appears in exactly one HTTP response (create/rotate) and never in logs, events, metrics or errors.
- Key comparison: constant time over every entry, no early return (keep `accepted`/`keyring.tenant` semantics).
- Refresh interval 30 s; stale after 2 min without a sync; no expiry on the cached list; a service that starts without a reachable engine accepts env keys only and never runs open.
- Metric labels carry only a token id, `env` or `unknown`; never a tenant, a path or a secret.
- `gateway/` and `sql/` must not import the engine module; the small poll client is written once per module.
- Versions: `VERSION` 0.46.1 → 0.47.0, `sql/VERSION` 0.8.1 → 0.9.0, `gateway/VERSION` 0.33.0 → 0.34.0, with entries in `CHANGELOG-motor.md`, `sql/CHANGELOG.md`, `gateway/CHANGELOG.md`.
- Language gates must pass: `.github/scripts/repo-language-check.sh`, `.github/scripts/ui-language-check.sh`; generated artifacts via `make generate`.

## Review Focus

1. A rotated token inside its grace period: both secrets authenticate, under the same token id, and the old one stops after `previous_until` without a restart. (Task 1, Task 4)
2. Engine unreachable after a good sync: the service keeps the last list and keeps answering; unreachable at start with no env keys: every request refused, `/health` still OK. (Task 4, Task 5)
3. A revoked token on a service that has not synced: the console lists that service as "pending" for the revoke, and as "stale" after 2 min. (Task 2, Task 3, Task 7)
4. A request with an unknown or missing key never creates a per-token series other than `unknown`. (Task 4, Task 5)
5. The console without a login (open console): every `/api/tokens*` route answers `tokens_need_login`, and the menu shows no Tokens item. (Task 2, Task 7)

---

### Task 1: Schema and repository

**Files:**
- Create: `migrations/00036_api_tokens.sql`
- Create: `internal/infrastructure/postgres/api_tokens.go`
- Test: `internal/infrastructure/postgres/api_tokens_test.go` (helper `apiTokensDB(t)` truncating `api_tokens, api_token_syncs`, skipping without `BREVIS_TEST_DATABASE_URL`)

**Interfaces:**
- Produces (package `postgres`):
  - `type APIToken struct{ ID, Name, Kind, Owner, Tenant, Prefix string; CreatedAt time.Time; RotatedAt, RevokedAt, LastUsedAt, PreviousUntil *time.Time }`
  - `type TokenHash struct{ ID, Tenant string; Hash [32]byte }`
  - `type TokenSync struct{ Kind, Owner, Instance, Version string; SeenAt time.Time }`
  - `func NewAPITokenRepo(p *Pool) *APITokenRepo`
  - `(r) Create(ctx, name, kind, owner, tenant, actor string) (APIToken, string /*secret*/, error)`
  - `(r) Rotate(ctx, id string, grace time.Duration, actor string) (APIToken, string, error)` — moves `hash` to `previous_hash`, `previous_until = now()+grace` (grace 0 clears the previous hash).
  - `(r) Revoke(ctx, id, actor string) error` — sets `revoked_at`; idempotent.
  - `(r) List(ctx) ([]APIToken, error)` — newest first, revoked included.
  - `(r) Active(ctx, kind, owner string) (version string, hashes []TokenHash, err error)` — non-revoked rows, plus `previous_hash` rows while `previous_until > now()`; `version` = hex sha256 over the sorted `id|hash` lines (changes on create, rotate, revoke and grace expiry).
  - `(r) Sync(ctx, s TokenSync, used []string) error` — upserts `api_token_syncs`, sets `last_used_at = now()` for `used` ids of that kind/owner.
  - `(r) Syncs(ctx) ([]TokenSync, error)`
  - `var ErrTokenNotFound`, `var ErrTokenRevoked`
- Every mutation writes `recordEvent(ctx, tx, kind, subject=id, actor, detail{name,kind,owner})` in its transaction, kinds `token_created`, `token_rotated`, `token_revoked` added to `internal/domain/events/events.go` `Kinds` and `sources` (and their sentences in `web/pages`, per `events_test.go`).

- [ ] **Step 1: Write the migration.** `api_tokens(id TEXT PK, name TEXT NOT NULL, kind TEXT NOT NULL CHECK (kind IN ('gateway','endpoints')), owner TEXT NOT NULL, tenant TEXT NOT NULL DEFAULT '', prefix TEXT NOT NULL, hash BYTEA NOT NULL UNIQUE, previous_hash BYTEA, previous_until TIMESTAMPTZ, created_at, rotated_at, revoked_at, last_used_at)`; `api_token_syncs(kind, owner, instance, version TEXT, seen_at TIMESTAMPTZ, PK(kind, owner, instance))`; `COMMENT ON` each table and on `hash` ("sha256 of the secret; the secret is never stored"). Down drops both.
- [ ] **Step 2: Failing tests** — `TestACreatedTokenIsActiveAndItsSecretHashesToIt` (`sha256(secret)` equals the listed hash, `strings.HasPrefix(secret,"brv_")`, `Prefix == secret[:12]`), `TestARotatedTokenAcceptsBothSecretsUntilTheGraceEnds` (grace 1h → two hashes, same ID; grace 0 → one), `TestARevokedTokenLeavesTheActiveListAndChangesItsVersion`, `TestActiveListsOnlyItsOwnKindAndOwner`, `TestSyncMarksUsedTokensAndRecordsTheVersion`, `TestEveryMutationRecordsAnEventWithoutTheSecret` (event detail does not contain the secret).
- [ ] **Step 3: Run** `BREVIS_TEST_DATABASE_URL=... go test -p 1 ./internal/infrastructure/postgres/ -run Token` → FAIL.
- [ ] **Step 4: Implement** the repo; IDs `tok_` + 16 random base62 chars; secret from `crypto/rand`.
- [ ] **Step 5: Run** the same → PASS; also `go test -p 1 ./internal/infrastructure/postgres/` (down/up migration tests) and `go test ./internal/domain/events/ ./web/pages/`.
- [ ] **Step 6: Commit** `feat: api_tokens table and repository`.

### Task 2: Console token API

**Files:**
- Create: `internal/api/tokens_api.go`, test `internal/api/tokens_api_test.go`
- Modify: `internal/api/ui.go` (`TokensStore` interface, `WithTokens`, `registerTokensAPI` in `Registrar`), `internal/api/apierror.go`, `cmd/brevis/main.go` (wire `postgres.NewAPITokenRepo(pool)`), `web/spa/src/api/errors.tsx`, `web/i18n/locales/*.json`

**Interfaces:**
- Consumes: Task 1 repo methods.
- Produces (JSON, all under the Gate's session):
  - `GET /api/tokens` → `{tokens: [{id,name,kind,owner,tenant,prefix,createdAt,rotatedAt,revokedAt,lastUsedAt,previousUntil, pending: [instance...]}], syncs: [{kind,owner,instance,version,seenAt,stale}], targets: {gateway:[names], endpoints:[names]}, tenants: [names]}` — `pending` = instances of the token's kind/owner whose `version` differs from the current one (shown for revoke confirmation); `stale` = `seenAt` older than 2 min; `targets` from `metric_sources` owners plus owners already used by tokens; `tenants` = distinct tenants in use.
  - `POST /api/tokens` `{name,kind,owner,tenant}` → `201 {token, secret}`
  - `POST /api/tokens/{id}/rotate` `{graceSeconds}` (0, 3600, 86400, 604800 only) → `{token, secret}`
  - `POST /api/tokens/{id}/revoke` → `{token}`
  - Codes: `tokens_need_login` (403, no operator: open console), `token_not_found` (404), `token_revoked` (409, rotating a revoked token), `token_invalid` (400: empty name > 80 chars, unknown kind, empty owner, tenant on a gateway token, endpoints tenant not matching `^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`).
  - Bodies decoded strictly (`DisallowUnknownFields`, `MaxBytesReader` 8 KiB), mutations behind `guardSession`.

- [ ] **Step 1: Failing tests** with a fake store: `TestTokensNeedALogin`, `TestCreatingATokenAnswersItsSecretOnce` (list after create has no `secret` field anywhere in the body), `TestRotateRefusesAGraceOutsideTheChoices`, `TestRotatingARevokedTokenIsAConflict`, `TestAnInvalidTokenRequestIsRefusedWithACode` (table over the `token_invalid` cases), `TestAServiceSilentForTwoMinutesIsStale`, `TestARevokeListsTheInstancesThatHaveNotSyncedIt`.
- [ ] **Step 2: Run** `go test ./internal/api/ -run Token` → FAIL.
- [ ] **Step 3: Implement**; add the codes, the SPA `KEY` entries and catalog strings (`error.tokens_need_login`, …) in all 11 languages.
- [ ] **Step 4: Run** `go test ./internal/api/ ./web/i18n/` and `(cd web/spa && npm run test -- errors)` → PASS.
- [ ] **Step 5: Commit** `feat: console API for API tokens`.

### Task 3: Engine internal sync endpoint

**Files:**
- Create: `internal/api/tokens_sync.go`, test `internal/api/tokens_sync_test.go`
- Modify: `internal/auth/auth.go` (`free()` gets the exact path `/api/internal/tokens`, with a comment that the handler checks its own bearer), `internal/config/config.go` (`BREVIS_INTERNAL_TOKEN`, ≥ 32 chars when set), `cmd/brevis/main.go`, `deployments/helm/brevis` (secret key `internalToken` → env on the api Deployment; `values.yaml` doc), `.github/scripts/helm-check.sh` only if it asserts the env list.

**Interfaces:**
- Produces: `POST /api/internal/tokens`, `Authorization: Bearer <BREVIS_INTERNAL_TOKEN>`, body `{kind, owner, instance, have, used: [ids]}` → `200 {version, tokens: [{id, hash /*hex*/, tenant}]}`; `304`-style `{version}` with no `tokens` when `have == version`. Unset `BREVIS_INTERNAL_TOKEN` → 404 (endpoint off). Wrong bearer → 401, no detail. Records `Sync`.

- [ ] **Step 1: Failing tests** — `TestTheSyncEndpointIsOffWithoutAnInternalToken`, `TestTheSyncEndpointRefusesAWrongBearer`, `TestTheSyncEndpointIsNotOpenedByAConsoleSession` (cookie, no bearer → 401), `TestASyncAnswersOnlyTheVersionWhenNothingChanged`, `TestASyncRecordsTheInstanceAndTheUsedTokens`.
- [ ] **Step 2: Run** `go test ./internal/api/ ./internal/auth/ -run 'Sync|Free'` → FAIL.
- [ ] **Step 3: Implement**; constant-time bearer compare.
- [ ] **Step 4: Run** → PASS; `.github/scripts/helm-check.sh`.
- [ ] **Step 5: Commit** `feat: internal endpoint that serves tokens to the gateway and the SQL API`.

### Task 4: sql-api consumes console tokens

**Files:**
- Create: `sql/internal/api/tokens.go` (poller), test `sql/internal/api/tokens_test.go`
- Modify: `sql/internal/api/auth.go` (`Auth.TokensFrom string yaml:"tokens_from"`, `TokenFrom string yaml:"token_from"` naming the env var holding the internal token; `keyring` entries gain `id string` — env entries get `id "env"`; `tenant(key) (id, tenant string, ok bool)`), `server.go` (`keys atomic.Pointer[keyring]`; guard reads it per request and puts the token id in the context; `record.Token`), `config.go` (`name` required when `tokens_from` is set), `metrics.go` (families `brevis_token_requests_total{token,outcome}` outcome ∈ ok|refused|error and `brevis_token_request_seconds{token}`; unknown keys count under `token="unknown"`), `sql/api/main.go` banner line.

**Interfaces:**
- Consumes: Task 3 wire format.
- Produces: `func newTokenSource(url, bearer, kind, owner, instance string, env *keyring, every time.Duration, now func() time.Time) *tokenSource` with `Run(ctx)`, `Ring() *keyring`, `Used(id string)`, `LastOK() time.Time`. Ring = env ∪ engine, deduplicated by hash. Instance = `os.Hostname()`.
- Gauges `brevis_tokens_refresh_ok` (0/1) and `brevis_tokens_list_age_seconds`.

- [ ] **Step 1: Failing tests** with an `httptest` engine: `TestConsoleTokensAuthenticateAfterTheFirstSync`, `TestEnvKeysKeepWorkingNextToConsoleTokens`, `TestAnUnreachableEngineKeepsTheLastList`, `TestStartingWithoutTheEngineAcceptsOnlyEnvKeys` (and with no env keys refuses everything, `/health` 200), `TestARotatedTokenAcceptsBothSecretsUnderOneID`, `TestUsedTokensAreReportedOnTheNextSync`, `TestAnUnknownKeyCountsOnlyAsUnknown` (exposition contains no other token label value), `TestTokensFromRequiresAName`.
- [ ] **Step 2: Run** `(cd sql && go test ./internal/api/ -run Token)` → FAIL.
- [ ] **Step 3: Implement.** Rewrite the "loaded once at start" comment: the list changes only by an operator action in the console, every change is an engine event.
- [ ] **Step 4: Run** `(cd sql && go test ./... && go vet ./...)` → PASS.
- [ ] **Step 5: Commit** `feat(sql): accept console-managed tokens and export per-token metrics`.

### Task 5: Gateway consumes console tokens

**Files:**
- Create: `gateway/tokens.go`, test `gateway/tokens_test.go` (package `gateway_test`, reuse `servingAuthed` style)
- Modify: `gateway/auth.go` (`Auth.TokensFrom`, `Auth.TokenFrom`; env keys hashed at load into the same ring shape: `[]entry{id, hash}`; `accepted` → `match(ring, token) (id string, ok bool)`, still constant time over all entries), `gateway/server.go` (`keys atomic.Pointer`; `Handler()` always guards when `tokens_from` is set even with zero env keys; a status/latency wrapper feeding the token metrics), `gateway/metrics.go` (`MetricTokenRequests`, `MetricTokenSeconds` via `newCounters`/`newHistograms`, same names and labels as Task 4).

**Interfaces:**
- Same `tokenSource` shape as Task 4 (own copy in package `gateway`), kind `gateway`, owner `cfg.Name`.

- [ ] **Step 1: Failing tests** mirroring Task 4's list, plus `TestAGatewayWithOnlyConsoleTokensIsNeverOpen` (zero env keys, `tokens_from` set, engine down → 401 on ingest, 200 on `/health`).
- [ ] **Step 2: Run** `(cd gateway && go test ./... -run Token)` → FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `(cd gateway && go test ./... && go vet ./...)` → PASS.
- [ ] **Step 5: Commit** `feat(gateway): accept console-managed tokens and export per-token metrics`.

### Task 6: Collector stores per-token metrics

**Files:**
- Modify: `internal/metrics/targets.go` (`Tokens Kind = "tokens"`, `TokenMeasures = []string{"ok","refused","error"}`, a spec classifying `brevis_token_*` samples by the `token` label), `internal/metrics/collector.go` (a target runs its own spec and, on the same scrape, the tokens spec, persisting `kind=tokens, owner=<pod owner>, entity=<token id>`), `internal/events/topics.go` + `internal/api/metrics_api.go` (`GET /api/metrics/tokens` and its live topic, same window cap).
- Test: `internal/metrics/collector_test.go`, `internal/api/metrics_api_test.go`

- [ ] **Step 1: Failing tests** — `TestOneScrapeFeedsItsKindAndTheTokens`, `TestTokenSeriesDoNotAppearAsStreamsOrEndpoints`, `TestTheTokensMetricsEndpointAnswersPerToken`.
- [ ] **Step 2: Run** `go test ./internal/metrics/ ./internal/api/ -run Token` → FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** → PASS (`-p 1` with the DB for the persist tests).
- [ ] **Step 5: Commit** `feat: collect per-token metrics`.

### Task 7: Tokens page

**Files:**
- Create: `web/spa/src/routes/tokens.tsx`, `web/spa/src/api/tokens.ts`, test `web/spa/src/routes/tokens.test.tsx`, e2e `web/spa/e2e/tokens.spec.ts`
- Modify: `web/spa/src/main.tsx` (route `/tokens`), `web/spa/src/shell/nav.ts` (`routeMeta` only; not a sidebar section), `internal/api/sections.go` (palette entry), `web/spa/src/shell/account-menu.tsx` (Tokens row between the version and Docs, only when `operator`), catalogs.

**Interfaces:**
- Consumes: Task 2 JSON, Task 6 `GET /api/metrics/tokens`.
- UI: table (name, target `kind · owner`, tenant, prefix `brv_xxxxxxxx…`, last used, a `MinuteBars` sparkline from the metrics window, state: active / revoked / rotating until …); a "stale" banner naming services whose list is older than 2 min; Create and Rotate in a native `<dialog>` (pattern of `ui/drawer.tsx`) that, after success, shows the secret once with copy and the sentence that it will not be shown again; Revoke confirm, then the list of instances still pending until empty.

- [ ] **Step 1: Failing tests** — vitest `the secret is shown once and gone after closing`, `revoke shows pending services until they sync`, `a stale service shows a warning`; e2e `tokens: create, rotate, revoke` (skips like the others without the stack).
- [ ] **Step 2: Run** `(cd web/spa && npm run test -- tokens)` → FAIL.
- [ ] **Step 3: Implement**; catalog keys under `tokens.*` in all 11 languages, reviewed as a localizer (one term for "token" per language across the catalog).
- [ ] **Step 4: Run** `(cd web/spa && npm run typecheck && npm run lint && npm run test)`, `go test ./web/i18n/ ./internal/api/`, `make generate` → PASS.
- [ ] **Step 5: Commit** `feat: Tokens page in the console`.

### Task 8: Docs, changelogs, versions

**Files:** `docs/ENDPOINTS.md` ("Who may read": `tokens_from`, `token_from`, `name`), `docs/GATEWAY.md` ("Who may write"), `docs/OBSERVABILITY.md` (the `brevis.sh/metrics-name` annotation must equal `name:`; the token series), `VERSION`, `sql/VERSION`, `gateway/VERSION`, the three changelogs (the env-key deprecation targeted for January 2027 announced, not enacted).

- [ ] **Step 1:** Write the docs and changelog entries; bump the versions.
- [ ] **Step 2: Run** `./.github/scripts/repo-language-check.sh && ./.github/scripts/ui-language-check.sh && ./.github/scripts/cli-docs-check.sh && ./.github/scripts/generated-check.sh` → all ✅.
- [ ] **Step 3: Commit** `docs: console-managed API tokens`.
