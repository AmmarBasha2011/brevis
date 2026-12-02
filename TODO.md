# TODO

Work decided and not done yet. An item leaves this file in the commit that does it.

## Next release (after engine 0.47.0, targeted for January 2027)

- **Deprecate environment-variable keys** (`listen.auth.keys_from` in `brevis-sql-api` and the gateway): a start-up warning when it is set, a changelog entry in `CHANGELOG-motor.md`, `sql/CHANGELOG.md` and `gateway/CHANGELOG.md`, and `docs/ENDPOINTS.md` / `docs/GATEWAY.md` pointing to the console's Tokens page. Removal is a later release. Spec: [`docs/superpowers/specs/2026-12-02-api-tokens-design.md`](docs/superpowers/specs/2026-12-02-api-tokens-design.md).
- **A credential per service for the token sync.** Today every gateway and SQL API shares `BREVIS_INTERNAL_TOKEN`, so a holder can read every service's token hashes (not secrets) and report syncs for any service, which can make a revoke look done where it is not. Instead, each service gets `HMAC(BREVIS_INTERNAL_TOKEN, kind|owner)`, printed by a CLI command (e.g. `brevis internal-token --kind gateway --owner orders-gw`); `POST /api/internal/tokens` takes `kind` and `owner` from the credential, not from the body, and refuses a body that disagrees. The engine stores nothing new. Ship it together with the deprecation, so operators reconfigure the services once.
- **Per-token detail**: refusals, errors and latency per token (the services already export them; the Tokens page only shows the request rate and the last 30 minutes).
