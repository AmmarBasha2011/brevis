# TODO

Work decided and not done yet. An item leaves this file in the commit that does it.

## Next release (after engine 0.47.0, targeted for January 2027)

- **Deprecate environment-variable keys** (`listen.auth.keys_from` in `brevis-sql-api` and the gateway): a start-up warning when it is set, refusing the shared `BREVIS_INTERNAL_TOKEN` as a sync bearer (each service has had its own credential since the release after 0.47.0), a changelog entry in `CHANGELOG-motor.md`, `sql/CHANGELOG.md` and `gateway/CHANGELOG.md`, and `docs/ENDPOINTS.md` / `docs/GATEWAY.md` pointing to the console's Tokens page. Removal is a later release. Spec: [`docs/superpowers/specs/2026-12-02-api-tokens-design.md`](docs/superpowers/specs/2026-12-02-api-tokens-design.md).
- **Per-token detail**: refusals, errors and latency per token (the services already export them; the Tokens page only shows the request rate and the last 30 minutes).
