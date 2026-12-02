# API tokens in the console, and a quieter account menu

Status: approved, 2026-12-02.

## Intent

Today the keys that call a published endpoint (`brevis-sql-api`) or write to an
ingestion gateway live in environment variables, read once at start. Issuing,
rotating or revoking one is a redeploy, nobody can give a key a name, and the
console cannot say which key is calling what. The operator wants to manage
those keys from the console: create a named key, rotate it, revoke it, and see
each key's traffic.

The same release reorganizes the account menu, which today mixes preferences
(theme, language, shortcuts) with account actions.

## Decisions taken

- Tokens cover **both** `brevis-sql-api` and the ingestion gateway.
- **Both sources are supported in this release**: keys from environment
  variables keep working, and console keys add to them.
- **Environment-variable keys are deprecated in the next release, targeted
  for January 2027** (a start-up
  warning, a changelog entry, docs). Removal is a later release, not decided
  here.
- Account menu, top to bottom: `Brevis + version` / divider / `Tokens` /
  `Docs` / divider / `Sign out`. Keyboard shortcuts, theme and language move to
  the right of the breadcrumb, as icon buttons with dropdowns.

## Goals

1. A **Tokens** page reached from the account menu: list, create (name, target,
   tenant), rotate, revoke.
2. The secret is shown **once**, at creation or rotation; afterwards only a
   prefix (`brv_xxxxxxxx…`) identifies it.
3. Per-token metrics: requests, refusals, errors, latency and last use, over
   the console's usual time windows.
4. A revoked key stops working within one refresh interval (≈30 s).

## Non-goals

- Per-person keys or roles: the console has one operator (`BREVIS_AUTH_USER`);
  tokens belong to the installation.
- Per-key scopes beyond what exists today (sql-api: a tenant; gateway: all
  streams). Scoping a gateway key to streams is a later change.
- Expiry dates, rate limits per key, usage billing.
- Removing environment keys (only deprecating them next release).
- Listing or adopting environment keys in the console. The engine never sees a
  service's environment, and an adopted key would keep working from the env
  after a revoke. Migration is: create a console key, hand it to the caller,
  remove the env key.

## Anti-goals (a failure even if it works)

- A secret, or anything that recovers it, stored in plaintext, logged, put in
  a metric label, or returned by the API after creation.
- The engine being down locks out every API caller.
- An unauthenticated console (no login) able to mint keys.
- A key list that changes without an operator action that is recorded.

## Constraints from the codebase

- `sql/internal/api/auth.go` and `gateway/auth.go` load keys once at start, on
  purpose ("a list that changes under a running process is a door that opens
  without anybody deciding it should"). This design replaces that rule with:
  *the list changes only by an operator action in the console, and every change
  is logged*. The comments are rewritten to say so.
- sql-api stores `sha256(key)=tenant`; the gateway stores plaintext keys.
  Console keys are hashes on both; env keys keep today's handling.
- Comparison stays constant-time over every entry, no early return.
- Metrics: the scheduler already scrapes both services' Prometheus exposition
  (pods found by annotation) into `metric_minutes (kind, owner, entity,
  minute)`. Labels never carry a tenant or a path. A **token id** (random,
  bounded by the number of tokens) is safe as a label and as `entity`.
- The server has no language: new error codes and message keys go to
  `internal/api/apierror.go`, `web/spa/src/api/errors.tsx` and all 11 catalogs.
- Migrations are append-only: one new migration.
- The engine never imports the SDK; gateway and sql are their own modules and
  must not import the engine either.

## Approaches considered (how services learn console keys)

| | Approach | Trade-off |
|---|---|---|
| **A (chosen)** | sql-api and gateway **poll the engine** (`GET /api/internal/tokens?target=…`) every 30 s with a service credential; keep the last good list when the engine is unreachable | One owner of the schema; engine outage does not lock anyone out; revocation lag ≤ interval |
| B | Both read the engine's Postgres directly | Revocation is immediate, but each service gets a DSN and the schema gets two owners |
| C | Engine pushes the list to the pods it already scrapes | No polling, but the engine must reach every replica and track which ones missed a push |

## Design

### Data (one migration)

```sql
CREATE TABLE api_tokens (
  id          TEXT PRIMARY KEY,          -- tok_<random>, the metric label
  name        TEXT NOT NULL,
  target_kind TEXT NOT NULL,             -- 'endpoints' | 'gateway'
  target      TEXT NOT NULL,             -- the API's or gateway's name
  tenant      TEXT,                      -- endpoints only
  prefix      TEXT NOT NULL,             -- first chars shown in the list
  hash        BYTEA NOT NULL UNIQUE,     -- sha256 of the secret
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  rotated_at  TIMESTAMPTZ,
  revoked_at  TIMESTAMPTZ,
  last_used_at TIMESTAMPTZ               -- reported by the services at each sync
);
```

Secret format: `brv_` + 32 random bytes, base62. Only the hash is stored.

### Rotation

Rotate issues a new secret for the same token id (same name, **metrics history
continues**: metrics are keyed by the id, not the secret). During the grace
period old and new secret count in the same series. Revoke-and-create is a new
id with a fresh history; a revoked token stays listed with its history. The old hash is kept for a **grace period** (default 24 h, chosen
in the dialog: now / 1 h / 24 h / 7 d) so callers can switch without downtime;
a second row or a `previous_hash` + `previous_until` column pair, builder's
call.

### Distribution

- Engine: `GET /api/internal/tokens?kind=endpoints&owner=<name>` returns
  `[{id, hash, tenant}]`, authenticated by a service credential
  (`BREVIS_INTERNAL_TOKEN`, hashed on the engine side like the console
  password). Not reachable through the console session.
- Each service identifies itself by the same `owner` name the metrics
  collector uses (`metric_sources.owner`); if the process does not know it, a
  `listen.auth.tokens_owner` setting is added. One process serving several APIs
  asks once per owner.
- sql-api / gateway: new optional config `listen.auth.tokens_from: <engine
  URL>` (the in-cluster address, not behind the console login). The helm
  charts wire `BREVIS_INTERNAL_TOKEN` and `tokens_from` (`helm-check.sh`). When set, a goroutine refreshes every 30 s; the effective key ring is
  env keys ∪ engine keys. On failure: keep the last good list **indefinitely**
  (an engine outage never locks callers out; a revoke made during it takes
  effect when the engine is back), log once per state change, export
  `brevis_tokens_refresh_ok` and the list's age; after 2 minutes without a
  refresh (4 missed tries) the Tokens page shows that service as "token list
  stale". No expiry on the cached list: revoking needs the engine, so an
  engine outage hides no revocation; the danger is a service cut off from a
  live engine, and the warning is the answer to that.
- Each refresh reports the list version the service holds (`?have=<version>`
  on the poll). Revoke shows which services have not yet confirmed the new
  list; a revoke reads "done" only when every known service has.
- A service that restarts while the engine is down starts with env keys only
  and refuses console keys until its first refresh (never open). The list is
  not persisted to disk. At start, if the
  engine is unreachable and there are no env keys, start anyway and refuse
  every request until the first successful refresh (never open).
- The key ring is swapped atomically (`atomic.Pointer`).

### Metrics per token

- sql-api and gateway export **their own token counters** (requests, refusals,
  errors, latency) labeled only by token id; env keys are one `token="env"`
  series and unknown keys `token="unknown"`, so guesses create no series. No
  token × endpoint/stream breakdown.
- The collector writes them under a new kind, `tokens`, in `metric_minutes`
  (`entity = token id`), so they never show up as streams or endpoints; the
  Tokens page reads them through the existing metrics store.
- `last_used_at` comes from the services: each sync lists the token ids used since the last one.

### Environment keys

Unchanged in this release. Next release: a start-up warning when `keys_from`
is set, a changelog entry in `CHANGELOG-motor.md` and the gateway's and sql's
changelogs, and the docs (`docs/GATEWAY.md`, `docs/ENDPOINTS.md`) point to the
console.

### Console

- Route `/tokens`, only when the console has a login (same rule as "Try it").
- List: name, target, tenant, prefix, last used, the rate now and the last 30 minutes, the same row shape as Streams and Endpoints; actions
  Rotate, Revoke (confirm).
- Create: name, target (from the known gateways and APIs), tenant for an API
  (free text checked against the existing tenant shape, suggesting tenants
  already in use, so a typo does not scope a key to an empty tenant).
- Create / rotate dialog shows the secret once, with copy, and says it will
  not be shown again.
- Detail: the metrics window chart already used for streams/endpoints.
- Every create/rotate/revoke is logged by the engine (`token`, action,
  operator; never the secret).

### Account menu and top bar

```
[≡]  Runs / daily_orders              [⌨] [◐▾] [🌐 pt▾]

Account menu (opens upwards):
  Brevis  v0.46.1   [v0.47 ↑]
  ─────────────
  Tokens            (only with a login and once /tokens exists)
  Docs ↗
  ─────────────
  Sign out          (only with a login)
```

`ThemeChoice` and `LangChoice` move from `shell/account-menu.tsx` to
`shell/topbar.tsx`, opening downwards; the shortcuts button opens the same
dialog (`?` still works). Tests: `version_menu_test.go`,
`lang_switch_test.go`, the e2e menu specs.

## Phases (each shippable)

1. **Menu and top bar** (console only).
2. **Tokens table + console CRUD** (engine): create/rotate/revoke/list, secret
   shown once, error codes and catalog keys.
3. **Distribution**: engine internal endpoint, `tokens_from` in sql-api and
   gateway, atomic key ring, env ∪ console. Release here = console tokens work.
4. **Per-token metrics** in both services, collector, Tokens page charts,
   `last_used_at`.
5. **Next release**: deprecate env keys.

Versions: engine, gateway and sql each get a MINOR bump in the release that
ships phase 3.

## Left to the builder

- Grace-period storage (second row vs. `previous_hash`).
- Exact metric names, following the existing ones in each service.
